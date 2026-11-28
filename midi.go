package main

import (
	"fmt"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sirupsen/logrus"
	"gitlab.com/gomidi/midi/v2"
	"gitlab.com/gomidi/midi/v2/drivers"
	_ "gitlab.com/gomidi/midi/v2/drivers/rtmididrv" // autoregisters driver
)

// managedSender pairs an open MIDI output port with its send function.
type managedSender struct {
	out  drivers.Out
	send func(midi.Message) error
}

// MIDIHandler handles MIDI device connections and events
type MIDIHandler struct {
	config             *Config
	logger             *logrus.Logger
	mqttClient         *MQTTClient
	devices            map[string]*MIDIDevice
	stopFuncs          map[string]func()     // Keep track of stop functions for each device
	inPorts            map[string]drivers.In // Track open input ports for cleanup on disconnect
	mutex              sync.RWMutex
	portMutex          sync.Mutex // Protects port caches, fingerprints, and activeSenders
	timerMutex         sync.Mutex // Protects encoderTimers
	stopChan           chan struct{}
	stopOnce           sync.Once
	wg                 sync.WaitGroup
	encoderTimers      map[string]*time.Timer // Track timers for relative encoders
	lastPortScan       time.Time              // Fallback scan timestamp when ALSA procfs is unavailable
	lastOutScan        time.Time              // Fallback output scan timestamp when ALSA procfs is unavailable
	lastInFingerprint  string                 // Last /proc/asound/seq/clients fingerprint for input ports
	lastOutFingerprint string                 // Last /proc/asound/seq/clients fingerprint for output ports
	cachedInPorts      []drivers.In           // Cache input ports: each enumeration creates an ALSA client
	cachedOutPorts     []drivers.Out          // Cache output ports: each enumeration creates an ALSA client
	activeSenders      map[string]*managedSender
	fallbackWarned     map[string]struct{} // Devices already warned about output port fallback
	onFatal            func(error)
	fatalOnce          sync.Once
	cmdQueue           chan mqttCommand // MQTT commands awaiting the worker goroutine
	lastLoop           atomic.Int64     // Unix nanoseconds of the last device discovery iteration
}

// mqttCommand is a command message received from Home Assistant.
type mqttCommand struct {
	topic   string
	payload []byte
}

// commandQueueSize bounds the number of MQTT commands held while the worker
// is busy. Commands beyond it are dropped so memory stays bounded.
const commandQueueSize = 256

// NewMIDIHandler creates a new MIDI handler
func NewMIDIHandler(config *Config, logger *logrus.Logger, mqttClient *MQTTClient) *MIDIHandler {
	return &MIDIHandler{
		config:         config,
		logger:         logger,
		mqttClient:     mqttClient,
		devices:        make(map[string]*MIDIDevice),
		stopFuncs:      make(map[string]func()),
		inPorts:        make(map[string]drivers.In),
		stopChan:       make(chan struct{}),
		encoderTimers:  make(map[string]*time.Timer),
		activeSenders:  make(map[string]*managedSender),
		fallbackWarned: make(map[string]struct{}),
		cmdQueue:       make(chan mqttCommand, commandQueueSize),
	}
}

// recoverPanic stops a panic in a callback goroutine from killing the process.
// Callbacks run on goroutines owned by RtMidi, paho and timers, where an
// unrecovered panic terminates the whole bridge. Use it as a deferred call.
func (mh *MIDIHandler) recoverPanic(where string) {
	if r := recover(); r != nil {
		mh.logger.WithFields(logrus.Fields{
			"where": where,
			"panic": fmt.Sprint(r),
			"stack": string(debug.Stack()),
		}).Error("Recovered from panic")
	}
}

// EnqueueMQTTMessage queues a command from Home Assistant for the worker
// goroutine. It never blocks, so the paho message router stays free to process
// acknowledgements. It returns false when the queue is full or the handler is
// stopping.
func (mh *MIDIHandler) EnqueueMQTTMessage(topic string, payload []byte) bool {
	select {
	case <-mh.stopChan:
		return false
	default:
	}
	select {
	case mh.cmdQueue <- mqttCommand{topic: topic, payload: payload}:
		return true
	default:
		mh.logger.WithField("topic", topic).Warn("MQTT command queue full, dropping command")
		return false
	}
}

// commandWorker processes queued MQTT commands in arrival order.
func (mh *MIDIHandler) commandWorker() {
	defer mh.wg.Done()
	for {
		select {
		case <-mh.stopChan:
			return
		case cmd := <-mh.cmdQueue:
			mh.HandleMQTTMessage(cmd.topic, cmd.payload)
		}
	}
}

// Healthy reports whether the discovery loop has made progress within maxAge.
// A loop stuck on a lock or a blocked driver call stops updating the timestamp.
func (mh *MIDIHandler) Healthy(maxAge time.Duration) bool {
	last := mh.lastLoop.Load()
	if last == 0 {
		return true // not started yet
	}
	return time.Since(time.Unix(0, last)) < maxAge
}

// SetOnFatal registers a callback invoked on unrecoverable ALSA resource exhaustion.
func (mh *MIDIHandler) SetOnFatal(fn func(error)) {
	mh.onFatal = fn
}

func (mh *MIDIHandler) reportFatal(err error) {
	if mh.onFatal != nil {
		mh.fatalOnce.Do(func() {
			mh.onFatal(err)
		})
	}
}

// OnMQTTReconnect re-subscribes command topics and republishes online status
// for all registered MIDI devices after the MQTT broker reconnects.
func (mh *MIDIHandler) OnMQTTReconnect() {
	defer mh.recoverPanic("OnMQTTReconnect")

	mh.mutex.RLock()
	registered := make([]*MIDIDevice, 0, len(mh.devices))
	for _, dev := range mh.devices {
		dev.mu.Lock()
		isRegistered := dev.Registered
		dev.mu.Unlock()
		if isRegistered {
			registered = append(registered, dev)
		}
	}
	mh.mutex.RUnlock()

	for _, dev := range registered {
		if err := mh.mqttClient.Subscribe(dev); err != nil {
			mh.logger.WithError(err).WithField("device_id", dev.ID).Error("Failed to re-subscribe after MQTT reconnect")
		}
		if err := mh.mqttClient.SetDeviceOnline(dev); err != nil {
			mh.logger.WithError(err).WithField("device_id", dev.ID).Error("Failed to republish online status after MQTT reconnect")
		}
		// Republish discovery so entities reappear when the broker lost its
		// retained messages or Home Assistant announced a restart.
		if err := mh.mqttClient.PublishDiscovery(dev); err != nil {
			mh.logger.WithError(err).WithField("device_id", dev.ID).Error("Failed to republish discovery after MQTT reconnect")
		}
	}
}

// Start begins MIDI device monitoring
func (mh *MIDIHandler) Start() error {
	mh.logger.Info("Starting MIDI handler")

	// Start device discovery
	mh.lastLoop.Store(time.Now().UnixNano())

	mh.wg.Add(2)
	go mh.deviceDiscoveryLoop()
	go mh.commandWorker()

	return nil
}

// Stop stops MIDI device monitoring
func (mh *MIDIHandler) Stop() {
	mh.logger.Info("Stopping MIDI handler")

	mh.stopOnce.Do(func() {
		close(mh.stopChan)
	})
	mh.wg.Wait()

	// Cancel all active encoder timers
	mh.timerMutex.Lock()
	for timerKey, timer := range mh.encoderTimers {
		timer.Stop()
		delete(mh.encoderTimers, timerKey)
	}
	mh.timerMutex.Unlock()

	// Close all active MIDI output senders
	mh.portMutex.Lock()
	for senderKey, sender := range mh.activeSenders {
		mh.logger.WithField("sender", senderKey).Debug("Closing MIDI sender")
		if sender.out != nil {
			_ = sender.out.Close()
		}
		delete(mh.activeSenders, senderKey)
	}
	mh.portMutex.Unlock()

	// Stop all device listeners and set devices offline
	mh.mutex.Lock()
	defer mh.mutex.Unlock()

	for deviceID, stopFunc := range mh.stopFuncs {
		stopFunc()
		delete(mh.stopFuncs, deviceID)
		if in, exists := mh.inPorts[deviceID]; exists {
			_ = in.Close()
			delete(mh.inPorts, deviceID)
		}
		if device, exists := mh.devices[deviceID]; exists {
			if err := mh.mqttClient.SetDeviceOffline(device); err != nil {
				mh.logger.WithError(err).WithField("device_id", deviceID).Error("Failed to set device offline")
			}
		}
	}

	// Close the driver (this will clean up any remaining ALSA resources)
	midi.CloseDriver()
}

// deviceDiscoveryLoop continuously scans for MIDI devices
func (mh *MIDIHandler) deviceDiscoveryLoop() {
	defer mh.wg.Done()

	ticker := time.NewTicker(mh.config.MIDI.ReconnectInterval)
	defer ticker.Stop()

	// Initial scan
	mh.scanDevices()

	// List all discovered devices after initial scan
	mh.listDiscoveredDevices()

	// Update existing entities to be read-only for CC and PB after initial scan
	mh.updateExistingDeviceEntities()

	for {
		select {
		case <-mh.stopChan:
			return
		case <-ticker.C:
			mh.lastLoop.Store(time.Now().UnixNano())
			if mh.checkALSAClientUsage() {
				return
			}
			mh.scanDevices()
			mh.lastLoop.Store(time.Now().UnixNano())
		}
	}
}

// checkALSAClientUsage reports a fatal error when the ALSA sequencer client
// table is nearly full. It returns true if the process should stop scanning.
func (mh *MIDIHandler) checkALSAClientUsage() bool {
	cur, max, ok := readALSAClientUsage()
	if !ok || !alsaClientsNearLimit(cur, max) {
		return false
	}
	err := fmt.Errorf("ALSA sequencer clients near limit (%d of %d)", cur, max)
	mh.logger.WithError(err).Error("ALSA client table nearly exhausted")
	mh.reportFatal(err)
	return true
}

// listDiscoveredDevices lists all currently discovered MIDI devices
func (mh *MIDIHandler) listDiscoveredDevices() {
	// Use cached ports to avoid creating unnecessary ALSA clients
	ins := mh.getCachedInPorts()
	outs := mh.getCachedOutPorts()

	if len(ins) == 0 {
		mh.logger.Info("No MIDI input devices discovered")
	} else {
		mh.logger.WithField("count", len(ins)).Info("MIDI input devices discovered:")
		for i, in := range ins {
			deviceName := in.String()
			deviceID := mh.generateDeviceID(deviceName, i)

			// Check if we have device-specific configuration
			hasDeviceConfig := mh.config.GetDeviceConfig(deviceName) != nil

			mh.logger.WithFields(logrus.Fields{
				"index":             i + 1,
				"device_name":       deviceName,
				"device_id":         deviceID,
				"has_device_config": hasDeviceConfig,
			}).Info("  - MIDI input device")
		}
	}

	if len(outs) == 0 {
		mh.logger.Warn("No MIDI output devices discovered - commands cannot be sent to devices")
	} else {
		mh.logger.WithField("count", len(outs)).Info("MIDI output devices discovered:")
		for i, out := range outs {
			deviceName := out.String()

			mh.logger.WithFields(logrus.Fields{
				"index":       i + 1,
				"device_name": deviceName,
			}).Info("  - MIDI output device")
		}
	}

	// Also list device-specific configurations from config that don't have connected devices
	configuredDevices := make(map[string]bool)
	for _, deviceConfig := range mh.config.MIDI.Devices {
		configuredDevices[deviceConfig.Name] = false
	}

	// Mark configured devices that are connected
	for _, in := range ins {
		deviceName := in.String()
		if _, exists := configuredDevices[deviceName]; exists {
			configuredDevices[deviceName] = true
		}
	}

	// List configured devices that are not connected
	var disconnectedConfigured []string
	for deviceName, isConnected := range configuredDevices {
		if !isConnected {
			disconnectedConfigured = append(disconnectedConfigured, deviceName)
		}
	}

	if len(disconnectedConfigured) > 0 {
		mh.logger.WithField("devices", disconnectedConfigured).Warn("Configured MIDI devices not currently connected")
	}
}

// Port enumeration hooks. Tests replace them; production uses the registered
// driver directly so enumeration errors stay visible (midi.GetInPorts and
// midi.GetOutPorts discard them and return an empty list).
var (
	listInPorts  = func() ([]drivers.In, error) { return drivers.Ins() }
	listOutPorts = func() ([]drivers.Out, error) { return drivers.Outs() }
)

// refreshInPorts enumerates input ports. On error it keeps the previous list,
// reports ALSA exhaustion as fatal and returns false. Caller holds portMutex.
func (mh *MIDIHandler) refreshInPorts() bool {
	ins, err := listInPorts()
	if err != nil {
		mh.logger.WithError(err).Error("Failed to enumerate MIDI input ports; keeping previous list")
		if isFatalALSAError(err) {
			mh.reportFatal(err)
		}
		return false
	}
	mh.cachedInPorts = mh.filterInPorts(ins)
	return true
}

// refreshOutPorts enumerates output ports and closes stale senders first.
// On error it keeps the previous list and senders. Caller holds portMutex.
func (mh *MIDIHandler) refreshOutPorts() bool {
	outs, err := listOutPorts()
	if err != nil {
		mh.logger.WithError(err).Error("Failed to enumerate MIDI output ports; keeping previous list")
		if isFatalALSAError(err) {
			mh.reportFatal(err)
		}
		return false
	}
	for key, sender := range mh.activeSenders {
		if sender.out != nil {
			_ = sender.out.Close()
		}
		delete(mh.activeSenders, key)
	}
	mh.cachedOutPorts = mh.filterOutPorts(outs)
	return true
}

// filterInPorts drops internal and user-ignored ports.
func (mh *MIDIHandler) filterInPorts(ins []drivers.In) []drivers.In {
	kept := make([]drivers.In, 0, len(ins))
	for _, in := range ins {
		if mh.config.portIgnored(in.String()) {
			mh.logger.WithField("port", in.String()).Debug("Ignoring MIDI input port")
			continue
		}
		kept = append(kept, in)
	}
	return kept
}

// filterOutPorts drops internal and user-ignored ports, so commands never go
// to the bridge's own clients or to a port the user excluded.
func (mh *MIDIHandler) filterOutPorts(outs []drivers.Out) []drivers.Out {
	kept := make([]drivers.Out, 0, len(outs))
	for _, out := range outs {
		if mh.config.portIgnored(out.String()) {
			mh.logger.WithField("port", out.String()).Debug("Ignoring MIDI output port")
			continue
		}
		kept = append(kept, out)
	}
	return kept
}

// getCachedInPorts returns cached input ports, refreshing from ALSA only when
// the external ALSA sequencer client list changes (on Linux) or after
// PortScanInterval (on non-Linux platforms). Each enumeration through
// rtmididrv creates an ALSA sequencer client, and frees it only when closing
// the port succeeds, so enumeration must stay rare.
func (mh *MIDIHandler) getCachedInPorts() []drivers.In {
	mh.portMutex.Lock()
	defer mh.portMutex.Unlock()

	if fp, ok := readALSAClientsFingerprint(); ok {
		if mh.lastInFingerprint == "" || fp != mh.lastInFingerprint {
			if mh.refreshInPorts() {
				mh.lastInFingerprint = fp
				mh.lastPortScan = time.Now()
				mh.logger.WithField("count", len(mh.cachedInPorts)).Debug("Refreshed MIDI input port list after ALSA change")
			}
		}
		return mh.cachedInPorts
	}

	now := time.Now()
	if now.Sub(mh.lastPortScan) > mh.config.MIDI.PortScanInterval || len(mh.cachedInPorts) == 0 {
		if mh.refreshInPorts() {
			mh.lastPortScan = now
			mh.logger.Debug("Refreshed MIDI input port list")
		}
	}

	return mh.cachedInPorts
}

// getCachedOutPorts returns cached output ports, refreshing only on ALSA
// topology changes (Linux) or PortScanInterval (non-Linux).
func (mh *MIDIHandler) getCachedOutPorts() []drivers.Out {
	mh.portMutex.Lock()
	defer mh.portMutex.Unlock()

	if fp, ok := readALSAClientsFingerprint(); ok {
		if mh.lastOutFingerprint == "" || fp != mh.lastOutFingerprint {
			if mh.refreshOutPorts() {
				mh.lastOutFingerprint = fp
				mh.lastOutScan = time.Now()
				mh.logger.WithField("count", len(mh.cachedOutPorts)).Debug("Refreshed MIDI output port list after ALSA change")
			}
		}
		return mh.cachedOutPorts
	}

	now := time.Now()
	if now.Sub(mh.lastOutScan) > mh.config.MIDI.PortScanInterval || len(mh.cachedOutPorts) == 0 {
		if mh.refreshOutPorts() {
			mh.lastOutScan = now
			mh.logger.Debug("Refreshed MIDI output port list")
		}
	}

	return mh.cachedOutPorts
}

// createManagedSender reuses an existing open MIDI output sender for the port
// or opens one if none exists, preventing a new ALSA client per message.
func (mh *MIDIHandler) createManagedSender(out drivers.Out, senderKey string) (func(midi.Message) error, error) {
	portKey := out.String()
	if portKey == "" {
		portKey = senderKey
	}

	mh.portMutex.Lock()
	if existing, exists := mh.activeSenders[portKey]; exists && existing.send != nil {
		sendFn := existing.send
		mh.portMutex.Unlock()
		return sendFn, nil
	}
	mh.portMutex.Unlock()

	send, err := midi.SendTo(out)
	if err != nil {
		return nil, err
	}

	wrappedSend := func(msg midi.Message) error {
		err := send(msg)
		if err != nil {
			mh.logger.WithError(err).WithField("sender_key", portKey).Debug("MIDI send failed, closing sender")
			mh.portMutex.Lock()
			if s, exists := mh.activeSenders[portKey]; exists {
				if s.out != nil {
					_ = s.out.Close()
				}
				delete(mh.activeSenders, portKey)
			}
			mh.portMutex.Unlock()
		}
		return err
	}

	mh.portMutex.Lock()
	mh.activeSenders[portKey] = &managedSender{out: out, send: wrappedSend}
	mh.portMutex.Unlock()

	return wrappedSend, nil
}

// scanDevices connects newly present MIDI ports and disconnects removed ones.
// Offline notices are published after the handler lock is released, because a
// stalled broker blocks a publish for up to mqttOpTimeout and MIDI callbacks
// need the lock to look up their device.
func (mh *MIDIHandler) scanDevices() {
	// Use cached input ports (refreshed only on ALSA client changes on Linux)
	ins := mh.getCachedInPorts()

	for _, device := range mh.reconcileDevices(ins) {
		if err := mh.mqttClient.SetDeviceOffline(device); err != nil {
			mh.logger.WithError(err).WithField("device_id", device.ID).Error("Failed to publish device offline status")
		}
	}
}

// reconcileDevices updates connections to match ins and returns the devices it
// removed, which still need an offline notice.
func (mh *MIDIHandler) reconcileDevices(ins []drivers.In) (removed []*MIDIDevice) {
	mh.mutex.Lock()
	defer mh.mutex.Unlock()

	// Track current device IDs
	currentDevices := make(map[string]bool, len(ins))

	for i, in := range ins {
		deviceID := mh.uniqueDeviceID(ins, i)
		currentDevices[deviceID] = true

		// Skip if already connected
		if _, exists := mh.stopFuncs[deviceID]; exists {
			continue
		}

		// Connect to new device
		if err := mh.connectDevice(in, deviceID); err != nil {
			mh.logger.WithError(err).WithField("device_id", deviceID).Error("Failed to connect to MIDI device")
			if isFatalALSAError(err) {
				mh.reportFatal(err)
				return removed
			}
			continue
		}

		mh.logger.WithField("device_id", deviceID).Info("Connected to MIDI device")
	}

	// Remove disconnected devices
	for deviceID := range mh.stopFuncs {
		if !currentDevices[deviceID] {
			if device := mh.disconnectDevice(deviceID); device != nil {
				removed = append(removed, device)
			}
		}
	}
	return removed
}

func isFatalALSAError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "Cannot allocate memory") ||
		strings.Contains(msg, "error creating ALSA sequencer client")
}

// uniqueDeviceID returns the ID for ins[index]. Ports whose names sanitise to
// the same ID get a numeric suffix in port order, so the ID stays the same
// between scans and a scan never mistakes a suffixed device for a removed one.
func (mh *MIDIHandler) uniqueDeviceID(ins []drivers.In, index int) string {
	seen := make(map[string]int, index+1)
	var id string
	for i := 0; i <= index; i++ {
		id = mh.generateDeviceID(ins[i].String(), i)
		n := seen[id]
		seen[id] = n + 1
		if n > 0 {
			id = fmt.Sprintf("%s_%d", id, n)
		}
	}
	return id
}

// generateDeviceID creates a unique device ID from MIDI device info
func (mh *MIDIHandler) generateDeviceID(name string, index int) string {
	// Build the ID from the port name without ALSA client numbers, so the ID
	// and the Home Assistant device survive a USB re-enumeration.
	deviceID := SanitizeEntityID(cleanPortName(name))
	if deviceID == "" {
		deviceID = fmt.Sprintf("midi_device_%d", index)
	}

	return deviceID
}

// connectDevice connects to a MIDI device and sets up event handling.
// Caller must hold mh.mutex.
func (mh *MIDIHandler) connectDevice(in drivers.In, deviceID string) error {
	if _, exists := mh.devices[deviceID]; exists {
		return fmt.Errorf("device %s already registered", deviceID)
	}

	// Create device in Home Assistant
	device := CreateMIDIDevice(deviceID, in.String(), mh.config)

	// Set up MIDI listening before recording device state so failed connects
	// never leave orphaned entries behind.
	stop, err := midi.ListenTo(in, func(msg midi.Message, timestampms int32) {
		mh.processMIDIMessage(deviceID, msg)
	})
	if err != nil {
		_ = in.Close()
		return fmt.Errorf("failed to listen to MIDI device: %v", err)
	}

	mh.devices[deviceID] = device
	mh.stopFuncs[deviceID] = stop
	mh.inPorts[deviceID] = in

	// Update existing entities to be read-only if they exist
	updatedEntities := device.UpdateExistingEntitiesForReadOnly(mh.config)
	if len(updatedEntities) > 0 {
		mh.logger.WithFields(logrus.Fields{
			"device_id": deviceID,
			"entities":  updatedEntities,
		}).Info("Updated existing entities to read-only on device connection")
	}

	return nil
}

// updateExistingDeviceEntities updates existing devices to use read-only CC and PB entities
func (mh *MIDIHandler) updateExistingDeviceEntities() {
	mh.mutex.Lock()
	defer mh.mutex.Unlock()

	for deviceID, device := range mh.devices {
		mh.updateDeviceEntitiesReadOnly(deviceID, device)
	}
}

func (mh *MIDIHandler) updateDeviceEntitiesReadOnly(deviceID string, device *MIDIDevice) {
	device.mu.Lock()
	defer device.mu.Unlock()

	updatedEntities := device.UpdateExistingEntitiesForReadOnly(mh.config)
	if len(updatedEntities) == 0 {
		return
	}

	mh.logger.WithFields(logrus.Fields{
		"device_id": deviceID,
		"entities":  updatedEntities,
	}).Info("Updated existing entities to read-only")

	// Republish discovery for updated entities
	for _, entityID := range updatedEntities {
		mh.publishEntityDiscovery(device, entityID)
	}
}

// disconnectDevice stops listening to a MIDI device and forgets it. It returns
// the removed device, if any, so the caller can publish its offline status
// outside the lock. Caller must hold mh.mutex.
func (mh *MIDIHandler) disconnectDevice(deviceID string) *MIDIDevice {
	mh.logger.WithField("device_id", deviceID).Info("Disconnecting MIDI device")

	// Stop listening
	if stopFunc, exists := mh.stopFuncs[deviceID]; exists {
		stopFunc()
		delete(mh.stopFuncs, deviceID)
	}
	if in, exists := mh.inPorts[deviceID]; exists {
		_ = in.Close()
		delete(mh.inPorts, deviceID)
	}

	device := mh.devices[deviceID]
	delete(mh.devices, deviceID)
	return device
}

// processMIDIMessage processes individual MIDI messages
func (mh *MIDIHandler) processMIDIMessage(deviceID string, msg midi.Message) {
	defer mh.recoverPanic("processMIDIMessage")

	mh.mutex.RLock()
	device, exists := mh.devices[deviceID]
	mh.mutex.RUnlock()

	if !exists {
		return
	}

	device.mu.Lock()
	defer device.mu.Unlock()

	// Debug logging for all MIDI messages when debug mode is enabled
	if mh.config.MIDI.DebugMode {
		mh.logger.WithFields(logrus.Fields{
			"device_id":    deviceID,
			"device_name":  device.Name,
			"raw_message":  fmt.Sprintf("%v", msg),
			"message_type": msg.String(),
		}).Info("DEBUG: Received MIDI message")
	}

	// Parse different MIDI message types
	var channel, key, velocity, controller, value, program uint8
	var pitchBend int16
	var rawPitchBend uint16

	switch {
	case msg.GetNoteStart(&channel, &key, &velocity):
		if mh.config.MIDI.DebugMode {
			mh.logger.WithFields(logrus.Fields{
				"device_id": deviceID,
				"type":      "note_on",
				"channel":   channel,
				"key":       key,
				"velocity":  velocity,
			}).Info("DEBUG: Note On message")
		}
		mh.handleNoteOn(device, channel, key, velocity)
	case msg.GetNoteEnd(&channel, &key):
		if mh.config.MIDI.DebugMode {
			mh.logger.WithFields(logrus.Fields{
				"device_id": deviceID,
				"type":      "note_off",
				"channel":   channel,
				"key":       key,
			}).Info("DEBUG: Note Off message")
		}
		mh.handleNoteOff(device, channel, key)
	case msg.GetControlChange(&channel, &controller, &value):
		if mh.config.MIDI.DebugMode {
			mh.logger.WithFields(logrus.Fields{
				"device_id":  deviceID,
				"type":       "control_change",
				"channel":    channel,
				"controller": controller,
				"value":      value,
			}).Info("DEBUG: Control Change message")
		}
		mh.handleControlChange(device, channel, controller, value)
	case msg.GetProgramChange(&channel, &program):
		if mh.config.MIDI.DebugMode {
			mh.logger.WithFields(logrus.Fields{
				"device_id": deviceID,
				"type":      "program_change",
				"channel":   channel,
				"program":   program,
			}).Info("DEBUG: Program Change message")
		}
		mh.handleProgramChange(device, channel, program)
	case msg.GetPitchBend(&channel, &pitchBend, &rawPitchBend):
		if mh.config.MIDI.DebugMode {
			mh.logger.WithFields(logrus.Fields{
				"device_id":      deviceID,
				"type":           "pitch_bend",
				"channel":        channel,
				"pitch_bend":     pitchBend,
				"raw_pitch_bend": rawPitchBend,
			}).Info("DEBUG: Pitch Bend message")
		}
		mh.handlePitchBend(device, channel, pitchBend)
	default:
		if mh.config.MIDI.DebugMode {
			mh.logger.WithFields(logrus.Fields{
				"device_id":    deviceID,
				"type":         "unknown",
				"raw_message":  fmt.Sprintf("%v", msg),
				"message_type": msg.String(),
			}).Info("DEBUG: Unknown MIDI message type")
		}
	}
}

// handleNoteOn processes note on events
func (mh *MIDIHandler) handleNoteOn(device *MIDIDevice, channel, key, velocity uint8) {
	// Create entity IDs for both binary sensor and light using numeric format
	binarySensorID := fmt.Sprintf("button_state_%03d_%02d", key, channel)
	lightID := fmt.Sprintf("button_light_%03d_%02d", key, channel)

	baseName := fmt.Sprintf("Note %03d Channel %02d", key, channel)
	binarySensorName := fmt.Sprintf("%s State", baseName)
	lightName := fmt.Sprintf("%s Light", baseName)

	// Create binary sensor entity if it doesn't exist
	if _, exists := device.Entities[binarySensorID]; !exists {
		device.AddBinarySensorEntity(binarySensorID, binarySensorName, mh.config)
		mh.publishEntityDiscovery(device, binarySensorID)
	}

	// Create light entity if it doesn't exist
	if _, exists := device.Entities[lightID]; !exists {
		device.AddLightEntity(lightID, lightName, mh.config)
		mh.publishEntityDiscovery(device, lightID)
	}

	// Update binary sensor state (velocity > 0 means note on)
	state := velocity > 0
	if err := mh.mqttClient.PublishState(device, binarySensorID, state); err != nil {
		mh.logger.WithError(err).WithField("entity_id", binarySensorID).Error("Failed to publish button state")
	}

	// Update chord tracking
	if velocity > 0 {
		device.AddNoteToChord(channel, key)
	} else {
		// velocity 0 means note off
		device.RemoveNoteFromChord(channel, key)
	}
	mh.updateChordEntity(device, channel)
}

// handleNoteOff processes note off events
func (mh *MIDIHandler) handleNoteOff(device *MIDIDevice, channel, key uint8) {
	// Create entity IDs for both binary sensor and light using numeric format
	binarySensorID := fmt.Sprintf("button_state_%03d_%02d", key, channel)
	lightID := fmt.Sprintf("button_light_%03d_%02d", key, channel)

	baseName := fmt.Sprintf("Note %03d Channel %02d", key, channel)
	binarySensorName := fmt.Sprintf("%s State", baseName)
	lightName := fmt.Sprintf("%s Light", baseName)

	// Create binary sensor entity if it doesn't exist
	if _, exists := device.Entities[binarySensorID]; !exists {
		device.AddBinarySensorEntity(binarySensorID, binarySensorName, mh.config)
		mh.publishEntityDiscovery(device, binarySensorID)
	}

	// Create light entity if it doesn't exist
	if _, exists := device.Entities[lightID]; !exists {
		device.AddLightEntity(lightID, lightName, mh.config)
		mh.publishEntityDiscovery(device, lightID)
	}

	// Update binary sensor state (note off)
	if err := mh.mqttClient.PublishState(device, binarySensorID, false); err != nil {
		mh.logger.WithError(err).WithField("entity_id", binarySensorID).Error("Failed to publish button state")
	}

	// Update chord tracking
	device.RemoveNoteFromChord(channel, key)
	mh.updateChordEntity(device, channel)
}

// handleControlChange processes control change events (knobs, faders, etc.)
func (mh *MIDIHandler) handleControlChange(device *MIDIDevice, channel, controller, value uint8) {
	entityID := fmt.Sprintf("cc_%03d_%02d", controller, channel)
	entityName := fmt.Sprintf("Control Change %03d Channel %02d", controller, channel)

	// Check if relative encoders are enabled and if this looks like a relative encoder
	if mh.config.GetDeviceRelativeEncodersEnabled(device.DeviceName) && mh.isRelativeEncoder(device, int(value)) {
		// Handle as relative encoder
		mh.handleRelativeEncoder(device, entityID, entityName, int(value))
		return
	}

	// Handle as regular absolute CC
	// Create entity if it doesn't exist
	if _, exists := device.Entities[entityID]; !exists {
		mh.logger.WithFields(logrus.Fields{
			"entity_id":   entityID,
			"entity_name": entityName,
			"controller":  controller,
			"channel":     channel,
		}).Info("Creating new editable CC entity")

		device.AddNumberEntity(entityID, entityName, 0, 127, mh.config)
		mh.publishEntityDiscovery(device, entityID)
	}

	// Publish state
	if err := mh.mqttClient.PublishState(device, entityID, int(value)); err != nil {
		mh.logger.WithError(err).WithField("entity_id", entityID).Error("Failed to publish CC state")
	}
}

// isRelativeEncoder checks if a value represents a relative encoder movement
func (mh *MIDIHandler) isRelativeEncoder(device *MIDIDevice, value int) bool {
	return value == mh.config.GetDeviceRelativeEncodersIncrementValue(device.DeviceName) ||
		value == mh.config.GetDeviceRelativeEncodersDecrementValue(device.DeviceName)
}

// handleRelativeEncoder processes relative encoder events
func (mh *MIDIHandler) handleRelativeEncoder(device *MIDIDevice, entityID, entityName string, value int) {
	// Create entity if it doesn't exist
	if _, exists := device.Entities[entityID]; !exists {
		mh.logger.WithFields(logrus.Fields{
			"entity_id":   entityID,
			"entity_name": entityName,
			"device":      device.DeviceName,
		}).Info("Creating new relative encoder entity")

		device.AddRelativeEncoderEntity(entityID, entityName, mh.config)
		mh.publishEntityDiscovery(device, entityID)
	}

	// Get current accumulated change
	accumulatedChange := device.RelativeEncoders[entityID]

	// Update accumulated change based on increment/decrement
	incrementValue := mh.config.GetDeviceRelativeEncodersIncrementValue(device.DeviceName)
	decrementValue := mh.config.GetDeviceRelativeEncodersDecrementValue(device.DeviceName)
	stepSize := mh.config.GetDeviceRelativeEncodersStepSize(device.DeviceName)

	if value == incrementValue {
		accumulatedChange += stepSize
	} else if value == decrementValue {
		accumulatedChange -= stepSize
	}

	// Create unique timer key
	timerKey := fmt.Sprintf("%s_%s", device.ID, entityID)

	mh.timerMutex.Lock()
	device.RelativeEncoders[entityID] = accumulatedChange

	// Cancel existing timer if it exists
	if timer, exists := mh.encoderTimers[timerKey]; exists {
		timer.Stop()
	}

	// Create new timer to send accumulated change after interval
	sendInterval := mh.config.GetDeviceRelativeEncodersSendInterval(device.DeviceName)
	mh.encoderTimers[timerKey] = time.AfterFunc(sendInterval, func() {
		mh.sendAccumulatedChange(device, entityID, timerKey)
	})
	mh.timerMutex.Unlock()

	debugMode := mh.config.GetDeviceDebugMode(device.DeviceName)
	if debugMode {
		mh.logger.WithFields(logrus.Fields{
			"entity_id":          entityID,
			"raw_value":          value,
			"accumulated_change": accumulatedChange,
			"device":             device.DeviceName,
			"direction": map[int]string{
				incrementValue: "increment",
				decrementValue: "decrement",
			}[value],
		}).Info("DEBUG: Relative encoder change accumulated")
	}
}

// sendAccumulatedChange sends the accumulated change amount for a relative encoder
func (mh *MIDIHandler) sendAccumulatedChange(device *MIDIDevice, entityID, timerKey string) {
	defer mh.recoverPanic("sendAccumulatedChange")

	device.mu.Lock()
	defer device.mu.Unlock()

	mh.timerMutex.Lock()
	accumulatedChange := device.RelativeEncoders[entityID]
	device.RelativeEncoders[entityID] = 0
	delete(mh.encoderTimers, timerKey)
	mh.timerMutex.Unlock()

	// Only send if there's a change
	if accumulatedChange != 0 {
		// Publish the accumulated change amount
		if err := mh.mqttClient.PublishState(device, entityID, accumulatedChange); err != nil {
			mh.logger.WithError(err).WithFields(logrus.Fields{
				"entity_id": entityID,
				"device":    device.DeviceName,
			}).Error("Failed to publish relative encoder change")
		}

		debugMode := mh.config.GetDeviceDebugMode(device.DeviceName)
		if debugMode {
			mh.logger.WithFields(logrus.Fields{
				"entity_id":          entityID,
				"accumulated_change": accumulatedChange,
				"device":             device.DeviceName,
			}).Info("DEBUG: Sent relative encoder change and reset accumulator")
		}
	}
}

// updateChordEntity updates the chord entity for a given channel
func (mh *MIDIHandler) updateChordEntity(device *MIDIDevice, channel uint8) {
	if !mh.config.MIDI.ChordSensors {
		return
	}
	chordEntityID := fmt.Sprintf("chord_%d", channel)
	chordEntityName := fmt.Sprintf("Chord Channel %d", channel)

	// Create chord entity if it doesn't exist
	if _, exists := device.Entities[chordEntityID]; !exists {
		device.AddChordEntity(chordEntityID, chordEntityName, mh.config)
		mh.publishEntityDiscovery(device, chordEntityID)
	}

	// Get current chord and publish state
	currentChord := device.GetCurrentChord(channel)
	if err := mh.mqttClient.PublishState(device, chordEntityID, currentChord); err != nil {
		mh.logger.WithError(err).WithField("entity_id", chordEntityID).Error("Failed to publish chord state")
	}

	if mh.config.MIDI.DebugMode {
		mh.logger.WithFields(logrus.Fields{
			"entity_id": chordEntityID,
			"channel":   channel,
			"chord":     currentChord,
		}).Info("DEBUG: Updated chord entity")
	}
}

// handleProgramChange processes program change events
func (mh *MIDIHandler) handleProgramChange(device *MIDIDevice, channel, program uint8) {
	entityID := fmt.Sprintf("pc_%d", channel)
	entityName := fmt.Sprintf("Program Channel %d", channel)

	// Create entity if it doesn't exist
	if _, exists := device.Entities[entityID]; !exists {
		device.AddNumberEntity(entityID, entityName, 0, 127, mh.config)
		mh.publishEntityDiscovery(device, entityID)
	}

	// Publish state
	if err := mh.mqttClient.PublishState(device, entityID, int(program)); err != nil {
		mh.logger.WithError(err).WithField("entity_id", entityID).Error("Failed to publish program state")
	}
}

// handlePitchBend processes pitch bend events
func (mh *MIDIHandler) handlePitchBend(device *MIDIDevice, channel uint8, pitchBend int16) {
	entityID := fmt.Sprintf("pb_%d", channel)
	entityName := fmt.Sprintf("Pitch Bend Channel %d", channel)

	// Create entity if it doesn't exist (0-100% range with % symbol)
	if _, exists := device.Entities[entityID]; !exists {
		mh.logger.WithFields(logrus.Fields{
			"entity_id":   entityID,
			"entity_name": entityName,
			"channel":     channel,
		}).Info("Creating new editable PB entity")

		device.AddPercentageEntity(entityID, entityName, mh.config)
		mh.publishEntityDiscovery(device, entityID)
	}

	// Convert MIDI pitch bend range (-8192 to +configured_max) to percentage (0-100)
	// MIDI center (0) = 50%, min (-8192) = 0%, max (configured_max) = 100%
	maxValue := mh.config.MIDI.PitchBendMaxValue
	var percentage float64
	if pitchBend >= maxValue {
		// Ensure maximum pitch bend always maps to 100%
		percentage = 100.0
	} else {
		// Use the configured maximum for scaling
		totalRange := float64(maxValue + 8192) // Total range from -8192 to +maxValue
		percentage = float64(pitchBend+8192) / totalRange * 100.0
	}

	// Round to nearest integer
	percentageInt := int(percentage + 0.5)

	// Clamp to 0-100 range
	if percentageInt < 0 {
		percentageInt = 0
	}
	if percentageInt > 100 {
		percentageInt = 100
	}

	// Check if the value has changed to prevent duplicate messages
	if lastValue, exists := device.EntityStates[entityID]; exists {
		if lastPercentage, ok := lastValue.(int); ok && lastPercentage == percentageInt {
			// Value hasn't changed, skip publishing
			debugMode := mh.config.GetDeviceDebugMode(device.DeviceName)
			if debugMode {
				mh.logger.WithFields(logrus.Fields{
					"entity_id":      entityID,
					"raw_pitch_bend": pitchBend,
					"percentage":     percentageInt,
					"device":         device.DeviceName,
				}).Info("DEBUG: Pitch bend value unchanged, skipping duplicate message")
			}
			return
		}
	}

	// Update the stored state
	device.EntityStates[entityID] = percentageInt

	// Publish state as percentage
	if err := mh.mqttClient.PublishState(device, entityID, percentageInt); err != nil {
		mh.logger.WithError(err).WithField("entity_id", entityID).Error("Failed to publish pitch bend state")
	}

	debugMode := mh.config.GetDeviceDebugMode(device.DeviceName)
	if debugMode {
		mh.logger.WithFields(logrus.Fields{
			"entity_id":      entityID,
			"raw_pitch_bend": pitchBend,
			"percentage":     percentageInt,
			"device":         device.DeviceName,
		}).Info("DEBUG: Converted pitch bend to percentage")
	}
}

// publishEntityDiscovery publishes discovery for a single entity
func (mh *MIDIHandler) publishEntityDiscovery(device *MIDIDevice, entityID string) {
	// If this is the first time we're publishing discovery for this device, perform registration now
	if !device.Registered {
		if err := mh.mqttClient.SetDeviceOnline(device); err != nil {
			mh.logger.WithError(err).WithField("device_id", device.ID).Error("Failed to publish device online status")
			// continue anyway
		}
		if err := mh.mqttClient.Subscribe(device); err != nil {
			mh.logger.WithError(err).WithField("device_id", device.ID).Error("Failed to subscribe to command topics")
			// continue anyway
		}
		device.Registered = true
		mh.logger.WithField("device_id", device.ID).Info("Device registered on first entity discovery")
	}
	entityType := device.GetEntityType(entityID)
	topic := device.GetDiscoveryTopic(entityID, entityType, mh.config.MQTT.DiscoveryPrefix, mh.config.Bridge.ID)

	payload, err := device.GetDiscoveryPayload(entityID)
	if err != nil {
		mh.logger.WithError(err).WithField("entity_id", entityID).Error("Failed to get discovery payload")
		return
	}

	mh.logger.WithFields(logrus.Fields{
		"entity_id":    entityID,
		"entity_type":  entityType,
		"topic":        topic,
		"payload_size": len(payload),
	}).Info("Publishing entity discovery")

	if err := mh.mqttClient.Publish(topic, payload, true); err != nil {
		mh.logger.WithError(err).WithField("entity_id", entityID).Error("Failed to publish discovery")
		return
	}
}

// onDemandEntityPatterns lists the entity IDs that may be created from an MQTT
// command topic. Each pattern matches the canonical ID the bridge generates for
// MIDI input, so a command cannot create a second entity for the same control.
var onDemandEntityPatterns = []struct {
	re       *regexp.Regexp
	maxFirst int // Upper bound for the first number (MIDI key or controller), -1 if absent
	maxChan  int // Upper bound for the channel
}{
	{regexp.MustCompile(`^button_light_(\d{3})_(\d{2})$`), 127, 15},
	{regexp.MustCompile(`^cc_(\d{3})_(\d{2})$`), 127, 15},
	{regexp.MustCompile(`^pc_(\d{1,2})$`), -1, 15},
	{regexp.MustCompile(`^pb_(\d{1,2})$`), -1, 15},
}

// validOnDemandEntityID reports whether entityID is a canonical ID within MIDI
// ranges. MQTT topics are untrusted input: without this check any client on
// the broker could create an unbounded number of entities and discovery
// messages.
func validOnDemandEntityID(entityID string) bool {
	for _, p := range onDemandEntityPatterns {
		match := p.re.FindStringSubmatch(entityID)
		if match == nil {
			continue
		}
		nums := make([]int, 0, 2)
		for _, s := range match[1:] {
			n, err := strconv.Atoi(s)
			if err != nil {
				return false
			}
			nums = append(nums, n)
		}
		if p.maxFirst >= 0 {
			return nums[0] <= p.maxFirst && nums[1] <= p.maxChan
		}
		return nums[0] <= p.maxChan
	}
	return false
}

// createEntityOnDemand creates an entity based on its ID pattern if it doesn't exist
func (mh *MIDIHandler) createEntityOnDemand(device *MIDIDevice, entityID string) bool {
	if !validOnDemandEntityID(entityID) {
		mh.logger.WithField("entity_id", entityID).Warn("Rejected entity ID outside canonical MIDI form or range")
		return false
	}

	// Parse entity ID to determine what type of entity to create
	parts := strings.Split(entityID, "_")
	if len(parts) < 2 {
		mh.logger.WithField("entity_id", entityID).Error("Invalid entity ID format for on-demand creation")
		return false
	}

	switch parts[0] {
	case "button":
		if parts[1] == "light" && len(parts) >= 4 {
			// button_light_{key}_{channel}
			key, err1 := strconv.Atoi(parts[2])
			channel, err2 := strconv.Atoi(parts[3])
			if err1 != nil || err2 != nil {
				mh.logger.WithFields(logrus.Fields{
					"entity_id":    entityID,
					"key_part":     parts[2],
					"channel_part": parts[3],
				}).Error("Failed to parse button light entity ID")
				return false
			}

			// Create both binary sensor and light entities for this button
			binarySensorID := fmt.Sprintf("button_state_%03d_%02d", key, channel)
			baseName := fmt.Sprintf("Note %03d Channel %02d", key, channel)
			binarySensorName := fmt.Sprintf("%s State", baseName)
			lightName := fmt.Sprintf("%s Light", baseName)

			// Create binary sensor if it doesn't exist
			if _, exists := device.Entities[binarySensorID]; !exists {
				device.AddBinarySensorEntity(binarySensorID, binarySensorName, mh.config)
				mh.publishEntityDiscovery(device, binarySensorID)
			}

			// Create light entity if it doesn't exist
			if _, exists := device.Entities[entityID]; !exists {
				device.AddLightEntity(entityID, lightName, mh.config)
				mh.publishEntityDiscovery(device, entityID)
			}

			mh.logger.WithFields(logrus.Fields{
				"entity_id": entityID,
				"key":       key,
				"channel":   channel,
			}).Info("Created button light entity on-demand")
			return true
		}

	case "cc":
		if len(parts) >= 3 {
			// cc_{controller}_{channel}
			controller, err1 := strconv.Atoi(parts[1])
			channel, err2 := strconv.Atoi(parts[2])
			if err1 != nil || err2 != nil {
				mh.logger.WithFields(logrus.Fields{
					"entity_id":       entityID,
					"controller_part": parts[1],
					"channel_part":    parts[2],
				}).Error("Failed to parse CC entity ID")
				return false
			}

			entityName := fmt.Sprintf("Control Change %d Channel %d", controller, channel)
			device.AddNumberEntity(entityID, entityName, 0, 127, mh.config)
			mh.publishEntityDiscovery(device, entityID)

			mh.logger.WithFields(logrus.Fields{
				"entity_id":  entityID,
				"controller": controller,
				"channel":    channel,
			}).Info("Created editable CC entity on-demand")
			return true
		}

	case "pc":
		if len(parts) >= 2 {
			// pc_{channel}
			channel, err := strconv.Atoi(parts[1])
			if err != nil {
				mh.logger.WithFields(logrus.Fields{
					"entity_id":    entityID,
					"channel_part": parts[1],
				}).Error("Failed to parse PC entity ID")
				return false
			}

			entityName := fmt.Sprintf("Program Channel %d", channel)
			device.AddNumberEntity(entityID, entityName, 0, 127, mh.config)
			mh.publishEntityDiscovery(device, entityID)

			mh.logger.WithFields(logrus.Fields{
				"entity_id": entityID,
				"channel":   channel,
			}).Info("Created PC entity on-demand")
			return true
		}

	case "pb":
		if len(parts) >= 2 {
			// pb_{channel}
			channel, err := strconv.Atoi(parts[1])
			if err != nil {
				mh.logger.WithFields(logrus.Fields{
					"entity_id":    entityID,
					"channel_part": parts[1],
				}).Error("Failed to parse PB entity ID")
				return false
			}

			entityName := fmt.Sprintf("Pitch Bend Channel %d", channel)
			device.AddReadOnlyPercentageEntity(entityID, entityName, mh.config)
			mh.publishEntityDiscovery(device, entityID)

			mh.logger.WithFields(logrus.Fields{
				"entity_id": entityID,
				"channel":   channel,
			}).Info("Created PB entity on-demand")
			return true
		}
	}

	mh.logger.WithFields(logrus.Fields{
		"entity_id": entityID,
		"parts":     parts,
	}).Warn("Unknown entity type for on-demand creation")
	return false
}

// HandleMQTTMessage processes MQTT messages from Home Assistant
func (mh *MIDIHandler) HandleMQTTMessage(topic string, payload []byte) {
	defer mh.recoverPanic("HandleMQTTMessage")

	mh.logger.WithFields(logrus.Fields{
		"topic":   topic,
		"payload": string(payload),
	}).Debug("Received MQTT command")

	// Parse topic to extract bridge, device and entity information
	// Format: ha-midi/{bridge_id}/{device_id}/{entity_id}/set
	parts := strings.Split(topic, "/")
	if len(parts) < 5 || parts[0] != "ha-midi" || parts[len(parts)-1] != "set" {
		mh.logger.WithField("topic", topic).Warn("Invalid MQTT topic format")
		return
	}

	bridgeID := parts[1]
	deviceID := parts[2]
	entityID := parts[3]
	command := string(payload)

	// Verify this is for our bridge
	if bridgeID != mh.config.Bridge.ID {
		mh.logger.WithFields(logrus.Fields{
			"topic":     topic,
			"bridge_id": bridgeID,
			"expected":  mh.config.Bridge.ID,
		}).Debug("Ignoring MQTT command for different bridge")
		return
	}

	mh.logger.WithFields(logrus.Fields{
		"device_id": deviceID,
		"entity_id": entityID,
		"command":   command,
	}).Debug("Parsed MQTT command")

	mh.mutex.RLock()
	device, exists := mh.devices[deviceID]
	mh.mutex.RUnlock()

	if !exists {
		mh.logger.WithField("device_id", deviceID).Warn("Received command for unknown device")
		return
	}

	device.mu.Lock()
	defer device.mu.Unlock()

	// Check if entity exists, create on demand if not
	entity, exists := device.Entities[entityID]
	if !exists {
		// Try to create entity on demand
		if !mh.createEntityOnDemand(device, entityID) {
			mh.logger.WithField("entity_id", entityID).Warn("Entity not found and could not be created on demand")
			return
		}
		// Get the entity again after creation
		entity, exists = device.Entities[entityID]
		if !exists {
			mh.logger.WithField("entity_id", entityID).Error("Entity creation failed")
			return
		}
	}

	// Only process commands for controllable entities (not binary sensors)
	if device.IsReadOnlyEntity(entityID) {
		mh.logger.WithField("entity_id", entityID).Debug("Ignoring command for read-only entity")
		return
	}

	// Send MIDI message based on entity type and command
	success := mh.sendMIDICommand(device, deviceID, entityID, entity, command)

	// Only update entity state if the MIDI command was sent successfully
	if success {
		commandValue := parseCommandValue(command)

		// Update the stored state to maintain consistency
		device.EntityStates[entityID] = commandValue

		if err := mh.mqttClient.PublishState(device, entityID, commandValue); err != nil {
			mh.logger.WithError(err).WithField("entity_id", entityID).Error("Failed to publish command state")
		}
	}
}

// sendMIDICommand sends a MIDI command to the device
func (mh *MIDIHandler) sendMIDICommand(device *MIDIDevice, deviceID, entityID string, entity *HAEntity, command string) bool {
	// Parse entity ID to determine MIDI message type
	parts := strings.Split(entityID, "_")
	if len(parts) < 2 {
		mh.logger.WithFields(logrus.Fields{
			"entity_id": entityID,
			"device":    device.DeviceName,
		}).Error("Invalid entity ID format")
		return false
	}

	mh.logger.WithFields(logrus.Fields{
		"entity_id": entityID,
		"parts":     parts,
		"command":   command,
		"device":    device.DeviceName,
	}).Debug("Processing MIDI command")

	// Handle different entity types
	switch parts[0] {
	case "button":
		if parts[1] == "light" {
			return mh.sendButtonLightCommand(device, parts, command)
		} else {
			mh.logger.WithFields(logrus.Fields{
				"entity_id": entityID,
				"device":    device.DeviceName,
			}).Warn("Unknown button entity type")
			return false
		}
	case "cc":
		return mh.sendControlChangeCommand(device, parts, command)
	case "pc":
		return mh.sendProgramChangeCommand(device, parts, command)
	case "pb":
		return mh.sendPitchBendCommand(device, parts, command)
	default:
		// Legacy support for old entity IDs
		return mh.sendLegacyCommand(device, parts, command)
	}
}

// parseCommandValue converts command string to appropriate value type
func parseCommandValue(command string) interface{} {
	if command == "ON" {
		return true
	}
	if command == "OFF" {
		return false
	}
	if val, err := strconv.Atoi(command); err == nil {
		return val
	}
	return command
}

// sendButtonLightCommand sends a command to control button light
func (mh *MIDIHandler) sendButtonLightCommand(device *MIDIDevice, parts []string, command string) bool {
	if len(parts) < 4 {
		mh.logger.WithFields(logrus.Fields{
			"parts":        parts,
			"expected_len": 4,
			"actual_len":   len(parts),
			"device":       device.DeviceName,
		}).Error("Invalid button light entity ID format")
		return false
	}

	key, err := strconv.Atoi(parts[2])
	if err != nil {
		mh.logger.WithError(err).WithFields(logrus.Fields{
			"key_part": parts[2],
			"device":   device.DeviceName,
		}).Error("Failed to parse key from entity ID")
		return false
	}

	channel, err := strconv.Atoi(parts[3])
	if err != nil {
		mh.logger.WithError(err).WithFields(logrus.Fields{
			"channel_part": parts[3],
			"device":       device.DeviceName,
		}).Error("Failed to parse channel from entity ID")
		return false
	}

	// Try to find the appropriate output port for this device
	out, err := mh.findOutputPortForDevice(device)
	if err != nil {
		mh.logger.WithError(err).WithField("device", device.DeviceName).Warn("No MIDI output ports available for sending light commands")
		return false
	}

	senderKey := fmt.Sprintf("light_%s_%s", device.ID, out.String())
	send, err := mh.createManagedSender(out, senderKey)
	if err != nil {
		mh.logger.WithError(err).WithFields(logrus.Fields{
			"device":      device.DeviceName,
			"output_port": out.String(),
		}).Error("Failed to create MIDI sender for light command")
		return false
	}

	// Send note on/off to control button light
	if command == "ON" {
		msg := midi.NoteOn(uint8(channel), uint8(key), 127) // Full velocity for light
		mh.logger.WithFields(logrus.Fields{
			"channel":  channel,
			"key":      key,
			"command":  command,
			"type":     "note_on",
			"velocity": 127,
			"device":   device.DeviceName,
		}).Debug("Sending button light ON command")

		err = send(msg)
		if err != nil {
			mh.logger.WithError(err).WithFields(logrus.Fields{
				"channel":     channel,
				"key":         key,
				"command":     command,
				"device":      device.DeviceName,
				"output_port": out.String(),
			}).Error("Failed to send button light MIDI command")
			return false
		}
	} else if command == "OFF" {
		return mh.sendLightOffCommand(device, send, uint8(channel), uint8(key))
	} else {
		mh.logger.WithFields(logrus.Fields{
			"command": command,
			"channel": channel,
			"key":     key,
			"device":  device.DeviceName,
		}).Warn("Unknown light command, ignoring")
		return false
	}

	mh.logger.WithFields(logrus.Fields{
		"channel":     channel,
		"key":         key,
		"command":     command,
		"device":      device.DeviceName,
		"output_port": out.String(),
	}).Debug("Successfully sent button light command")

	return true
}

// sendLightOffCommand sends the appropriate light off command based on configuration
func (mh *MIDIHandler) sendLightOffCommand(device *MIDIDevice, send func(midi.Message) error, channel, key uint8) bool {
	method := mh.config.GetDeviceLightOffMethod(device.DeviceName)

	mh.logger.WithFields(logrus.Fields{
		"channel": channel,
		"key":     key,
		"method":  method,
		"device":  device.DeviceName,
	}).Debug("Sending button light OFF command")

	switch method {
	case "note_off":
		msg := midi.NoteOff(channel, key)
		err := send(msg)
		if err != nil {
			mh.logger.WithError(err).WithFields(logrus.Fields{
				"channel": channel,
				"key":     key,
				"method":  method,
				"device":  device.DeviceName,
			}).Error("Failed to send NoteOff command")
			return false
		}
		mh.logger.WithFields(logrus.Fields{
			"channel": channel,
			"key":     key,
			"type":    "note_off",
			"device":  device.DeviceName,
		}).Debug("Sent NoteOff command")

	case "velocity_zero":
		msg := midi.NoteOn(channel, key, 0)
		err := send(msg)
		if err != nil {
			mh.logger.WithError(err).WithFields(logrus.Fields{
				"channel": channel,
				"key":     key,
				"method":  method,
				"device":  device.DeviceName,
			}).Error("Failed to send NoteOn velocity 0 command")
			return false
		}
		mh.logger.WithFields(logrus.Fields{
			"channel": channel,
			"key":     key,
			"type":    "note_on_vel0",
			"device":  device.DeviceName,
		}).Debug("Sent NoteOn velocity 0 command")

	case "velocity_one":
		msg := midi.NoteOn(channel, key, 1)
		err := send(msg)
		if err != nil {
			mh.logger.WithError(err).WithFields(logrus.Fields{
				"channel": channel,
				"key":     key,
				"method":  method,
				"device":  device.DeviceName,
			}).Error("Failed to send NoteOn velocity 1 command")
			return false
		}
		mh.logger.WithFields(logrus.Fields{
			"channel": channel,
			"key":     key,
			"type":    "note_on_vel1",
			"device":  device.DeviceName,
		}).Debug("Sent NoteOn velocity 1 command")

	case "multi":
		// Try multiple methods as different devices handle this differently
		var errors []error

		// Method 1: NoteOff (standard MIDI)
		msg1 := midi.NoteOff(channel, key)
		err1 := send(msg1)
		if err1 != nil {
			errors = append(errors, err1)
		}

		// Method 2: NoteOn with velocity 0 (alternative method many devices use)
		msg2 := midi.NoteOn(channel, key, 0)
		err2 := send(msg2)
		if err2 != nil {
			errors = append(errors, err2)
		}

		// Method 3: NoteOn with low velocity (some devices need this)
		msg3 := midi.NoteOn(channel, key, 1)
		err3 := send(msg3)
		if err3 != nil {
			errors = append(errors, err3)
		}

		// Method 4: Another NoteOff for devices that need it repeated
		msg4 := midi.NoteOff(channel, key)
		err4 := send(msg4)
		if err4 != nil {
			errors = append(errors, err4)
		}

		mh.logger.WithFields(logrus.Fields{
			"channel":            channel,
			"key":                key,
			"type":               "multi_method_off",
			"device":             device.DeviceName,
			"note_off_1_error":   err1,
			"note_on_vel0_error": err2,
			"note_on_vel1_error": err3,
			"note_off_2_error":   err4,
		}).Debug("Sent multiple light OFF methods")

		// Consider it successful if any method worked
		if len(errors) == 4 {
			mh.logger.WithFields(logrus.Fields{
				"channel": channel,
				"key":     key,
				"device":  device.DeviceName,
				"errors":  errors,
			}).Error("All light OFF methods failed")
			return false
		}

	default:
		mh.logger.WithFields(logrus.Fields{
			"method":  method,
			"channel": channel,
			"key":     key,
			"device":  device.DeviceName,
		}).Error("Unknown light off method configured")
		return false
	}

	return true
}

// sendControlChangeCommand sends a control change command
func (mh *MIDIHandler) sendControlChangeCommand(device *MIDIDevice, parts []string, command string) bool {
	if len(parts) < 3 {
		mh.logger.WithFields(logrus.Fields{
			"parts":  parts,
			"device": device.DeviceName,
		}).Error("Invalid control change entity ID format")
		return false
	}

	controller, err := strconv.Atoi(parts[1])
	if err != nil {
		mh.logger.WithError(err).WithFields(logrus.Fields{
			"controller_part": parts[1],
			"device":          device.DeviceName,
		}).Error("Failed to parse controller from entity ID")
		return false
	}

	channel, err := strconv.Atoi(parts[2])
	if err != nil {
		mh.logger.WithError(err).WithFields(logrus.Fields{
			"channel_part": parts[2],
			"device":       device.DeviceName,
		}).Error("Failed to parse channel from entity ID")
		return false
	}

	value, err := strconv.Atoi(command)
	if err != nil {
		mh.logger.WithError(err).WithFields(logrus.Fields{
			"command": command,
			"device":  device.DeviceName,
		}).Error("Failed to parse value from command")
		return false
	}

	// Clamp value to MIDI range
	if value < 0 {
		value = 0
	}
	if value > 127 {
		value = 127
	}

	// Try to find the appropriate output port for this device
	out, err := mh.findOutputPortForDevice(device)
	if err != nil {
		mh.logger.WithError(err).WithField("device", device.DeviceName).Warn("No MIDI output ports available for sending control change commands")
		return false
	}

	senderKey := fmt.Sprintf("cc_%s_%s", device.ID, out.String())
	send, err := mh.createManagedSender(out, senderKey)
	if err != nil {
		mh.logger.WithError(err).WithFields(logrus.Fields{
			"device":      device.DeviceName,
			"output_port": out.String(),
		}).Error("Failed to create MIDI sender for control change command")
		return false
	}

	msg := midi.ControlChange(uint8(channel), uint8(controller), uint8(value))
	err = send(msg)
	if err != nil {
		mh.logger.WithError(err).WithFields(logrus.Fields{
			"channel":     channel,
			"controller":  controller,
			"value":       value,
			"device":      device.DeviceName,
			"output_port": out.String(),
		}).Error("Failed to send control change MIDI command")
		return false
	}

	mh.logger.WithFields(logrus.Fields{
		"channel":     channel,
		"controller":  controller,
		"value":       value,
		"device":      device.DeviceName,
		"output_port": out.String(),
	}).Debug("Successfully sent control change command")

	return true
}

// sendProgramChangeCommand sends a program change command
func (mh *MIDIHandler) sendProgramChangeCommand(device *MIDIDevice, parts []string, command string) bool {
	if len(parts) < 2 {
		mh.logger.WithFields(logrus.Fields{
			"parts":  parts,
			"device": device.DeviceName,
		}).Error("Invalid program change entity ID format")
		return false
	}

	channel, err := strconv.Atoi(parts[1])
	if err != nil {
		mh.logger.WithError(err).WithFields(logrus.Fields{
			"channel_part": parts[1],
			"device":       device.DeviceName,
		}).Error("Failed to parse channel from entity ID")
		return false
	}

	program, err := strconv.Atoi(command)
	if err != nil {
		mh.logger.WithError(err).WithFields(logrus.Fields{
			"command": command,
			"device":  device.DeviceName,
		}).Error("Failed to parse value from command")
		return false
	}

	// Clamp program to MIDI range
	if program < 0 {
		program = 0
	}
	if program > 127 {
		program = 127
	}

	// Try to find the appropriate output port for this device
	out, err := mh.findOutputPortForDevice(device)
	if err != nil {
		mh.logger.WithError(err).WithField("device", device.DeviceName).Warn("No MIDI output ports available for sending program change commands")
		return false
	}

	senderKey := fmt.Sprintf("pc_%s_%s", device.ID, out.String())
	send, err := mh.createManagedSender(out, senderKey)
	if err != nil {
		mh.logger.WithError(err).WithFields(logrus.Fields{
			"device":      device.DeviceName,
			"output_port": out.String(),
		}).Error("Failed to create MIDI sender for program change command")
		return false
	}

	msg := midi.ProgramChange(uint8(channel), uint8(program))
	err = send(msg)
	if err != nil {
		mh.logger.WithError(err).WithFields(logrus.Fields{
			"channel":     channel,
			"program":     program,
			"device":      device.DeviceName,
			"output_port": out.String(),
		}).Error("Failed to send program change MIDI command")
		return false
	}

	mh.logger.WithFields(logrus.Fields{
		"channel":     channel,
		"program":     program,
		"device":      device.DeviceName,
		"output_port": out.String(),
	}).Debug("Successfully sent program change command")

	return true
}

// sendPitchBendCommand sends a pitch bend command
func (mh *MIDIHandler) sendPitchBendCommand(device *MIDIDevice, parts []string, command string) bool {
	if len(parts) < 3 {
		mh.logger.WithFields(logrus.Fields{
			"parts":  parts,
			"device": device.DeviceName,
		}).Error("Invalid pitch bend entity ID format")
		return false
	}

	channel, err := strconv.Atoi(parts[1])
	if err != nil {
		mh.logger.WithError(err).WithFields(logrus.Fields{
			"channel_part": parts[1],
			"device":       device.DeviceName,
		}).Error("Failed to parse channel from entity ID")
		return false
	}

	percentage, err := strconv.Atoi(command)
	if err != nil {
		mh.logger.WithError(err).WithFields(logrus.Fields{
			"command": command,
			"device":  device.DeviceName,
		}).Error("Failed to parse percentage from command")
		return false
	}

	// Clamp percentage to 0-100 range
	if percentage < 0 {
		percentage = 0
	}
	if percentage > 100 {
		percentage = 100
	}

	// Convert percentage (0-100) to MIDI pitch bend range (-8192 to +configured_max)
	// 0% = -8192 (min), 50% = 0 (center), 100% = configured_max (max)
	maxValue := mh.config.MIDI.PitchBendMaxValue
	var pitchBend int
	if percentage >= 100 {
		// Ensure 100% always maps to maximum pitch bend
		pitchBend = int(maxValue)
	} else {
		totalRange := float64(maxValue + 8192) // Total range from -8192 to +maxValue
		pitchBend = int(float64(percentage)/100.0*totalRange) - 8192
	}

	// Clamp to MIDI range (safety check)
	if pitchBend < -8192 {
		pitchBend = -8192
	}
	if pitchBend > 8191 {
		pitchBend = 8191
	}

	// Try to find the appropriate output port for this device
	out, err := mh.findOutputPortForDevice(device)
	if err != nil {
		mh.logger.WithError(err).WithField("device", device.DeviceName).Warn("No MIDI output ports available for sending pitch bend commands")
		return false
	}

	senderKey := fmt.Sprintf("pb_%s_%s", device.ID, out.String())
	send, err := mh.createManagedSender(out, senderKey)
	if err != nil {
		mh.logger.WithError(err).WithFields(logrus.Fields{
			"device":      device.DeviceName,
			"output_port": out.String(),
		}).Error("Failed to create MIDI sender for pitch bend command")
		return false
	}

	msg := midi.Pitchbend(uint8(channel), int16(pitchBend))
	err = send(msg)
	if err != nil {
		mh.logger.WithError(err).WithFields(logrus.Fields{
			"channel":     channel,
			"percentage":  percentage,
			"pitch_bend":  pitchBend,
			"device":      device.DeviceName,
			"output_port": out.String(),
		}).Error("Failed to send pitch bend MIDI command")
		return false
	}

	mh.logger.WithFields(logrus.Fields{
		"channel":     channel,
		"percentage":  percentage,
		"pitch_bend":  pitchBend,
		"device":      device.DeviceName,
		"output_port": out.String(),
	}).Debug("Successfully sent pitch bend command")

	return true
}

// sendLegacyCommand handles legacy entity IDs for backwards compatibility
func (mh *MIDIHandler) sendLegacyCommand(device *MIDIDevice, parts []string, command string) bool {
	if len(parts) < 2 {
		mh.logger.WithFields(logrus.Fields{
			"parts":  parts,
			"device": device.DeviceName,
		}).Error("Invalid legacy entity ID format")
		return false
	}

	msgType := parts[0]

	switch msgType {
	case "note":
		return mh.sendNoteCommand(parts, command)
	case "cc":
		return mh.sendControlChangeCommand(device, parts, command)
	case "pc":
		return mh.sendProgramChangeCommand(device, parts, command)
	default:
		mh.logger.WithFields(logrus.Fields{
			"msg_type": msgType,
			"device":   device.DeviceName,
		}).Warn("Unknown legacy message type, ignoring")
		return false
	}
}

// sendNoteCommand sends a note on/off command (legacy support)
func (mh *MIDIHandler) sendNoteCommand(parts []string, command string) bool {
	if len(parts) < 3 {
		mh.logger.WithField("parts", parts).Error("Invalid note entity ID format")
		return false
	}

	key, err := strconv.Atoi(parts[1])
	if err != nil {
		mh.logger.WithError(err).WithField("key_part", parts[1]).Error("Failed to parse key from entity ID")
		return false
	}

	channel, err := strconv.Atoi(parts[2])
	if err != nil {
		mh.logger.WithError(err).WithField("channel_part", parts[2]).Error("Failed to parse channel from entity ID")
		return false
	}

	// Try to find an output port for sending commands
	outPorts := mh.getCachedOutPorts()
	if len(outPorts) == 0 {
		mh.logger.Warn("No MIDI output ports available for sending note commands")
		return false
	}

	// Use the first available output port
	out := outPorts[0]
	senderKey := fmt.Sprintf("note_%s_%s", "global", out.String())
	send, err := mh.createManagedSender(out, senderKey)
	if err != nil {
		mh.logger.WithError(err).Error("Failed to create MIDI sender for note command")
		return false
	}

	var msg midi.Message
	if command == "ON" {
		msg = midi.NoteOn(uint8(channel), uint8(key), 100) // velocity 100
		mh.logger.WithFields(logrus.Fields{
			"channel": channel,
			"key":     key,
			"command": command,
			"type":    "note_on",
		}).Debug("Sending note ON command")
	} else if command == "OFF" {
		msg = midi.NoteOff(uint8(channel), uint8(key))
		mh.logger.WithFields(logrus.Fields{
			"channel": channel,
			"key":     key,
			"command": command,
			"type":    "note_off",
		}).Debug("Sending note OFF command")
	} else {
		mh.logger.WithFields(logrus.Fields{
			"command": command,
			"channel": channel,
			"key":     key,
		}).Warn("Unknown note command, ignoring")
		return false
	}

	err = send(msg)
	if err != nil {
		mh.logger.WithError(err).WithFields(logrus.Fields{
			"channel": channel,
			"key":     key,
			"command": command,
		}).Error("Failed to send note MIDI command")
		return false
	}

	mh.logger.WithFields(logrus.Fields{
		"channel": channel,
		"key":     key,
		"command": command,
	}).Debug("Successfully sent note command")

	return true
}

// findOutputPortForDevice tries to find the best output port for a given device
func (mh *MIDIHandler) findOutputPortForDevice(device *MIDIDevice) (drivers.Out, error) {
	// Use cached output ports to reduce ALSA resource creation
	outPorts := mh.getCachedOutPorts()
	if len(outPorts) == 0 {
		return nil, fmt.Errorf("no MIDI output ports available")
	}

	// First, try to find an exact match by device name
	for _, out := range outPorts {
		if out.String() == device.DeviceName ||
			stablePortName(out.String()) == stablePortName(device.DeviceName) {
			mh.logger.WithFields(logrus.Fields{
				"device":      device.DeviceName,
				"output_port": out.String(),
			}).Debug("Found matching output port for device")
			return out, nil
		}
	}

	// If no exact match, try to find a partial match (contains device name or vice versa)
	for _, out := range outPorts {
		outName := out.String()
		// Check if device name contains output port name or vice versa
		if strings.Contains(strings.ToLower(device.DeviceName), strings.ToLower(outName)) ||
			strings.Contains(strings.ToLower(outName), strings.ToLower(device.DeviceName)) {
			mh.logger.WithFields(logrus.Fields{
				"device":      device.DeviceName,
				"output_port": outName,
			}).Debug("Found partial matching output port for device")
			return out, nil
		}
	}

	// Fall back to first available port. Warn once per device so a busy
	// control surface cannot flood the journal.
	mh.portMutex.Lock()
	_, warned := mh.fallbackWarned[device.DeviceName]
	mh.fallbackWarned[device.DeviceName] = struct{}{}
	mh.portMutex.Unlock()
	if !warned {
		mh.logger.WithFields(logrus.Fields{
			"device":      device.DeviceName,
			"output_port": outPorts[0].String(),
			"reason":      "no matching port found, using first available",
		}).Warn("Using first available output port for device")
	}

	return outPorts[0], nil
}
