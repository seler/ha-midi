package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"gitlab.com/gomidi/midi/v2/drivers"
)

// pruneSettle is how long the prune command waits without a new retained
// message before it treats the discovery list as complete.
const pruneSettle = 3 * time.Second

// pruneItem is one retained discovery entity to remove.
type pruneItem struct {
	configTopic string   // Retained discovery topic, cleared first
	deviceID    string   // MQTT device identifier, for reporting
	clearTopics []string // Retained state and availability topics to clear
}

// collectRetained subscribes to filter and returns every retained message
// that arrives until none has arrived for settle, or ctx ends.
func (m *MQTTClient) collectRetained(ctx context.Context, filter string, settle time.Duration) (map[string][]byte, error) {
	var mu sync.Mutex
	got := make(map[string][]byte)
	activity := make(chan struct{}, 1)

	token := m.client.Subscribe(filter, 0, func(_ mqtt.Client, msg mqtt.Message) {
		if len(msg.Payload()) > 0 {
			mu.Lock()
			got[msg.Topic()] = append([]byte(nil), msg.Payload()...)
			mu.Unlock()
		}
		select {
		case activity <- struct{}{}:
		default:
		}
	})
	if !token.WaitTimeout(mqttOpTimeout) {
		return nil, fmt.Errorf("timed out subscribing to %s", filter)
	}
	if err := token.Error(); err != nil {
		return nil, fmt.Errorf("subscribing to %s: %v", filter, err)
	}
	defer m.client.Unsubscribe(filter)

	timer := time.NewTimer(settle)
	defer timer.Stop()
	for {
		select {
		case <-activity:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(settle)
		case <-timer.C:
			mu.Lock()
			defer mu.Unlock()
			return got, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// planPrune selects the retained discovery entities that this bridge owns and
// that do not belong to a device in keep. Entities of other bridges and other
// integrations never match. Items are sorted by topic.
func planPrune(entries map[string][]byte, bridgeID string, keep map[string]bool) []pruneItem {
	prefix := bridgeID + "_"
	var items []pruneItem

	for topic, payload := range entries {
		if !strings.HasSuffix(topic, "/config") {
			continue
		}
		var doc struct {
			Device struct {
				Identifiers []string `json:"identifiers"`
			} `json:"device"`
			StateTopic           string `json:"state_topic"`
			BrightnessStateTopic string `json:"brightness_state_topic"`
			AvailabilityTopic    string `json:"availability_topic"`
			Availability         []struct {
				Topic string `json:"topic"`
			} `json:"availability"`
		}
		if err := json.Unmarshal(payload, &doc); err != nil || len(doc.Device.Identifiers) == 0 {
			continue
		}
		deviceID := doc.Device.Identifiers[0]
		if !strings.HasPrefix(deviceID, prefix) || keep[deviceID] {
			continue
		}

		item := pruneItem{configTopic: topic, deviceID: deviceID}
		add := func(t string) {
			// Never clear the shared bridge status topic.
			if t != "" && t != bridgeStatusTopic(bridgeID) {
				item.clearTopics = append(item.clearTopics, t)
			}
		}
		add(doc.StateTopic)
		add(doc.BrightnessStateTopic)
		add(doc.AvailabilityTopic)
		for _, a := range doc.Availability {
			add(a.Topic)
		}
		items = append(items, item)
	}

	sort.Slice(items, func(i, j int) bool { return items[i].configTopic < items[j].configTopic })
	return items
}

// executePrune clears the retained messages of each item. Clearing the
// discovery topic makes Home Assistant remove the entity, and the device once
// it has no entities.
func (m *MQTTClient) executePrune(items []pruneItem) error {
	cleared := make(map[string]bool)
	for _, item := range items {
		for _, topic := range append([]string{item.configTopic}, item.clearTopics...) {
			if cleared[topic] {
				continue
			}
			cleared[topic] = true
			if err := m.Publish(topic, nil, true); err != nil {
				return err
			}
		}
	}
	return nil
}

// currentDeviceIdentifiers returns the MQTT device identifiers of the ports
// that are present now and not ignored.
func (mh *MIDIHandler) currentDeviceIdentifiers(ins []drivers.In) map[string]bool {
	keep := make(map[string]bool, len(ins))
	for i := range ins {
		keep[mh.config.Bridge.ID+"_"+mh.uniqueDeviceID(ins, i)] = true
	}
	return keep
}

// runPrune removes retained discovery of devices that no longer exist, for
// example the entities that earlier versions created under identifiers that
// contained the ALSA client number or the bridge's own ports.
func (app *Application) runPrune(ctx context.Context, dryRun bool) error {
	app.mqttClient.quiet = true
	if err := app.mqttClient.Connect(ctx); err != nil {
		return err
	}
	defer app.mqttClient.Disconnect()

	mh := app.midiHandler
	mh.portMutex.Lock()
	ok := mh.refreshInPorts()
	ins := mh.cachedInPorts
	mh.portMutex.Unlock()
	if !ok {
		return fmt.Errorf("cannot list MIDI ports, so the current devices are unknown; nothing pruned")
	}
	keep := mh.currentDeviceIdentifiers(ins)

	filter := app.config.MQTT.DiscoveryPrefix + "/+/+/config"
	app.logger.WithField("filter", filter).Info("Reading retained discovery messages")
	entries, err := app.mqttClient.collectRetained(ctx, filter, pruneSettle)
	if err != nil {
		return err
	}

	items := planPrune(entries, app.config.Bridge.ID, keep)
	devices := make(map[string]int)
	for _, item := range items {
		devices[item.deviceID]++
	}
	names := make([]string, 0, len(devices))
	for id := range devices {
		names = append(names, id)
	}
	sort.Strings(names)

	fmt.Printf("Keeping %d current device(s):\n", len(keep))
	for id := range keep {
		fmt.Printf("  %s\n", id)
	}
	fmt.Printf("Stale: %d entities on %d device(s)\n", len(items), len(names))
	for _, id := range names {
		fmt.Printf("  %s (%d entities)\n", id, devices[id])
	}

	if dryRun {
		fmt.Println("Dry run: nothing changed. Run again without -dry-run to remove them.")
		return nil
	}
	if err := app.mqttClient.executePrune(items); err != nil {
		return err
	}
	fmt.Println("Removed. Home Assistant drops the entities and empty devices within seconds.")
	return nil
}
