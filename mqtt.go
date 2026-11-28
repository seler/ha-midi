package main

import (
	"context"
	"fmt"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/sirupsen/logrus"
)

const mqttOpTimeout = 5 * time.Second

// MQTTClient handles MQTT communication with Home Assistant
type MQTTClient struct {
	client    mqtt.Client
	config    *Config
	logger    *logrus.Logger
	onMessage func(topic string, payload []byte)
	onConnect func()
	// quiet makes the client a passive tool: it uses its own client ID, sets
	// no last will and publishes no status. The prune command uses it so it
	// never displaces the running bridge on the broker.
	quiet bool
}

// NewMQTTClient creates a new MQTT client
func NewMQTTClient(config *Config, logger *logrus.Logger, onMessage func(topic string, payload []byte)) *MQTTClient {
	return &MQTTClient{
		config:    config,
		logger:    logger,
		onMessage: onMessage,
	}
}

// SetOnConnect registers a callback invoked after every MQTT connection or
// reconnection, and whenever Home Assistant announces that it has started.
func (m *MQTTClient) SetOnConnect(fn func()) {
	m.onConnect = fn
}

// brokerURL returns the broker address. The ssl scheme verifies the broker
// certificate against the system certificate pool.
func (m *MQTTClient) brokerURL() string {
	scheme := "tcp"
	if m.config.MQTT.TLS {
		scheme = "ssl"
	}
	return fmt.Sprintf("%s://%s:%d", scheme, m.config.MQTT.Broker, m.config.MQTT.Port)
}

// birthTopic is the topic on which Home Assistant publishes "online" after it
// starts. Entities created from retained discovery messages can be lost when
// Home Assistant restarts with an empty registry, so the bridge republishes.
func (m *MQTTClient) birthTopic() string {
	return m.config.MQTT.DiscoveryPrefix + "/status"
}

// Connect establishes the broker connection and blocks until it succeeds or
// ctx is cancelled. The client retries in the background while the broker is
// unreachable, so a broker that starts after the bridge is not an error.
func (m *MQTTClient) Connect(ctx context.Context) error {
	opts := mqtt.NewClientOptions()

	opts.AddBroker(m.brokerURL())
	clientID := m.config.MQTT.ClientID
	if m.quiet {
		clientID += "-tool" // the broker drops an existing session with the same ID
	}
	opts.SetClientID(clientID)

	if m.config.MQTT.Username != "" {
		opts.SetUsername(m.config.MQTT.Username)
	}
	if m.config.MQTT.Password != "" {
		opts.SetPassword(m.config.MQTT.Password)
	}

	opts.SetKeepAlive(60 * time.Second)
	opts.SetPingTimeout(10 * time.Second)
	opts.SetConnectTimeout(10 * time.Second)
	// Without a write timeout a half-open TCP connection blocks writers forever
	// and the keepalive never gets the chance to declare the link dead.
	opts.SetWriteTimeout(10 * time.Second)
	opts.SetAutoReconnect(true)
	opts.SetConnectRetry(true)
	opts.SetConnectRetryInterval(5 * time.Second)
	opts.SetMaxReconnectInterval(30 * time.Second)

	// The broker publishes the will when the bridge vanishes. Entities list the
	// status topic in their availability, so Home Assistant marks them
	// unavailable instead of showing stale values.
	statusTopic := bridgeStatusTopic(m.config.Bridge.ID)
	if !m.quiet {
		opts.SetWill(statusTopic, "offline", 0, true)
	}

	opts.SetOnConnectHandler(func(c mqtt.Client) {
		m.logger.Info("Connected to MQTT broker")
		if !m.quiet {
			go m.afterConnect(c, statusTopic)
		}
	})

	opts.SetConnectionLostHandler(func(c mqtt.Client, err error) {
		m.logger.WithError(err).Error("Lost connection to MQTT broker")
	})

	opts.SetReconnectingHandler(func(c mqtt.Client, opts *mqtt.ClientOptions) {
		m.logger.Info("Reconnecting to MQTT broker...")
	})

	// Set default message handler
	opts.SetDefaultPublishHandler(func(client mqtt.Client, msg mqtt.Message) {
		m.handleMessage(msg.Topic(), msg.Payload())
	})

	m.client = mqtt.NewClient(opts)

	token := m.client.Connect()
	select {
	case <-token.Done():
		if err := token.Error(); err != nil {
			return fmt.Errorf("failed to connect to MQTT broker: %v", err)
		}
	case <-ctx.Done():
		m.client.Disconnect(0) // stops the background connection retries
		return fmt.Errorf("connecting to MQTT broker: %w", ctx.Err())
	}

	return nil
}

// handleMessage routes an incoming message. The Home Assistant birth message
// triggers a republish; everything else goes to the command handler.
func (m *MQTTClient) handleMessage(topic string, payload []byte) {
	if topic == m.birthTopic() {
		if string(payload) == "online" && m.onConnect != nil {
			m.logger.Info("Home Assistant announced it is online, republishing discovery")
			go m.onConnect()
		}
		return
	}
	if m.onMessage != nil {
		m.onMessage(topic, payload)
	}
}

// afterConnect runs on every connection: it announces the bridge as online,
// subscribes to the Home Assistant birth topic, then lets the handler restore
// device subscriptions, availability and discovery.
func (m *MQTTClient) afterConnect(c mqtt.Client, statusTopic string) {
	if err := m.Publish(statusTopic, []byte("online"), true); err != nil {
		m.logger.WithError(err).Error("Failed to publish bridge status")
	}

	token := c.Subscribe(m.birthTopic(), 0, nil)
	if !token.WaitTimeout(mqttOpTimeout) {
		m.logger.Warn("Timed out subscribing to Home Assistant birth topic")
	} else if token.Error() != nil {
		m.logger.WithError(token.Error()).Warn("Failed to subscribe to Home Assistant birth topic")
	}

	if m.onConnect != nil {
		m.onConnect()
	}
}

// Disconnect closes the MQTT connection. A clean disconnect does not trigger
// the last will, so it publishes the offline status first.
func (m *MQTTClient) Disconnect() {
	if m.client == nil {
		return
	}
	if m.client.IsConnected() {
		if m.quiet {
			m.client.Disconnect(250)
			return
		}
		_ = m.Publish(bridgeStatusTopic(m.config.Bridge.ID), []byte("offline"), true)
		m.client.Disconnect(250)
		return
	}
	m.client.Disconnect(0) // cancels pending reconnection attempts
}

// PublishDiscovery publishes device discovery information to Home Assistant.
// It builds all messages while holding the device lock, then publishes without
// it so a slow broker cannot stall MIDI input.
func (m *MQTTClient) PublishDiscovery(device *MIDIDevice) error {
	messages, err := device.discoveryMessages(m.config.MQTT.DiscoveryPrefix, m.config.Bridge.ID)
	if err != nil {
		return err
	}

	for _, msg := range messages {
		if err := m.Publish(msg.topic, msg.payload, true); err != nil {
			return fmt.Errorf("failed to publish discovery for %s: %v", msg.entityID, err)
		}

		m.logger.WithFields(logrus.Fields{
			"entity_id": msg.entityID,
			"topic":     msg.topic,
			"type":      msg.entityType,
		}).Debug("Published entity discovery")
	}

	return nil
}

// Publish publishes a message to the specified topic
func (m *MQTTClient) Publish(topic string, payload []byte, retain bool) error {
	if m.client == nil || !m.client.IsConnected() {
		m.logger.WithField("topic", topic).Warn("MQTT client not connected, cannot publish")
		return fmt.Errorf("MQTT client not connected")
	}

	token := m.client.Publish(topic, 0, retain, payload)
	if !token.WaitTimeout(mqttOpTimeout) {
		m.logger.WithField("topic", topic).Warn("Timed out publishing MQTT message")
		return fmt.Errorf("timed out publishing to %s", topic)
	}
	if token.Error() != nil {
		m.logger.WithFields(logrus.Fields{
			"topic": topic,
			"error": token.Error(),
		}).Error("Failed to publish MQTT message")
		return fmt.Errorf("failed to publish to %s: %v", topic, token.Error())
	}

	m.logger.WithFields(logrus.Fields{
		"topic":        topic,
		"payload_size": len(payload),
		"retain":       retain,
	}).Debug("Successfully published MQTT message")

	return nil
}

// PublishState publishes entity state to Home Assistant
func (m *MQTTClient) PublishState(device *MIDIDevice, entityID string, state interface{}) error {
	entity, exists := device.Entities[entityID]
	if !exists {
		return fmt.Errorf("entity %s not found", entityID)
	}

	var payload string
	switch v := state.(type) {
	case bool:
		if v {
			payload = entity.PayloadOn
			if payload == "" {
				payload = "ON"
			}
		} else {
			payload = entity.PayloadOff
			if payload == "" {
				payload = "OFF"
			}
		}
	case int:
		payload = fmt.Sprintf("%d", v)
	case float64:
		payload = fmt.Sprintf("%.2f", v)
	case string:
		payload = v
	default:
		payload = fmt.Sprintf("%v", v)
	}

	err := m.Publish(entity.StateTopic, []byte(payload), m.config.RetainStateMessages())
	if err != nil {
		return fmt.Errorf("failed to publish state for %s: %v", entityID, err)
	}

	entityType := device.GetEntityType(entityID)
	m.logger.WithFields(logrus.Fields{
		"entity_id":   entityID,
		"entity_type": entityType,
		"state":       payload,
	}).Debug("Published entity state")

	return nil
}

// Subscribe subscribes to entity command topics (only for controllable entities)
func (m *MQTTClient) Subscribe(device *MIDIDevice) error {
	// Subscribe to all command topics for this device using wildcard
	deviceCommandTopic := fmt.Sprintf("ha-midi/%s/%s/+/set", m.config.Bridge.ID, device.ID)

	token := m.client.Subscribe(deviceCommandTopic, 0, nil)
	if !token.WaitTimeout(mqttOpTimeout) {
		return fmt.Errorf("timed out subscribing to device command topic %s", deviceCommandTopic)
	}
	if token.Error() != nil {
		return fmt.Errorf("failed to subscribe to device command topic %s: %v", deviceCommandTopic, token.Error())
	}

	m.logger.WithFields(logrus.Fields{
		"device_id": device.ID,
		"bridge_id": m.config.Bridge.ID,
		"topic":     deviceCommandTopic,
	}).Info("Subscribed to device command topic (all entities)")

	return nil
}

// RemoveDiscovery removes device discovery information from Home Assistant
func (m *MQTTClient) RemoveDiscovery(device *MIDIDevice) error {
	messages, err := device.discoveryMessages(m.config.MQTT.DiscoveryPrefix, m.config.Bridge.ID)
	if err != nil {
		return err
	}

	for _, msg := range messages {
		// Publishing empty payload with retain=true removes the discovery
		if err := m.Publish(msg.topic, []byte(""), true); err != nil {
			return fmt.Errorf("failed to remove discovery for %s: %v", msg.entityID, err)
		}

		m.logger.WithFields(logrus.Fields{
			"entity_id":   msg.entityID,
			"entity_type": msg.entityType,
			"topic":       msg.topic,
		}).Info("Removed entity discovery")
	}

	return nil
}

// IsConnected returns true if the MQTT client is connected
func (m *MQTTClient) IsConnected() bool {
	return m.client != nil && m.client.IsConnected()
}

// PublishAvailability publishes device availability status
func (m *MQTTClient) PublishAvailability(device *MIDIDevice, available bool) error {
	if device.AvailabilityTopic == "" {
		return nil // No availability topic configured
	}

	var payload string
	if available {
		payload = "online"
	} else {
		payload = "offline"
	}

	err := m.Publish(device.AvailabilityTopic, []byte(payload), true)
	if err != nil {
		return fmt.Errorf("failed to publish availability for device %s: %v", device.ID, err)
	}

	status := "offline"
	if available {
		status = "online"
	}

	m.logger.WithFields(logrus.Fields{
		"device_id": device.ID,
		"status":    status,
		"topic":     device.AvailabilityTopic,
	}).Info("Published device availability")

	return nil
}

// SetDeviceOffline publishes offline status for a device (better than removing discovery)
func (m *MQTTClient) SetDeviceOffline(device *MIDIDevice) error {
	return m.PublishAvailability(device, false)
}

// SetDeviceOnline publishes online status for a device
func (m *MQTTClient) SetDeviceOnline(device *MIDIDevice) error {
	return m.PublishAvailability(device, true)
}
