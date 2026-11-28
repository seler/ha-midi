package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gitlab.com/gomidi/midi/v2"
	"gitlab.com/gomidi/midi/v2/drivers"
)

func TestDiscoveryPayloadAvailabilityList(t *testing.T) {
	cfg := testConfig()
	dev := CreateMIDIDevice("dev", "Dev", cfg)
	dev.AddNumberEntity("cc_001_00", "CC", 0, 127, cfg)

	payload, err := dev.GetDiscoveryPayload("cc_001_00")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]interface{}
	if err := json.Unmarshal(payload, &doc); err != nil {
		t.Fatal(err)
	}

	// Home Assistant rejects a document carrying both forms.
	for _, key := range []string{"availability_topic", "payload_available", "payload_not_available"} {
		if _, ok := doc[key]; ok {
			t.Errorf("payload must not contain %s alongside availability", key)
		}
	}
	if doc["availability_mode"] != "all" {
		t.Errorf("availability_mode = %v, want all", doc["availability_mode"])
	}
	list, _ := doc["availability"].([]interface{})
	if len(list) != 2 {
		t.Fatalf("availability has %d entries, want 2", len(list))
	}
	topics := []string{}
	for _, item := range list {
		topics = append(topics, item.(map[string]interface{})["topic"].(string))
	}
	if topics[0] != "ha-midi/bridge/status" || topics[1] != "ha-midi/bridge/dev/availability" {
		t.Errorf("availability topics = %v", topics)
	}
}

func TestOnDemandEntityIDValidation(t *testing.T) {
	valid := []string{
		"button_light_060_00", "button_light_127_15", "cc_007_02", "cc_127_15", "pc_0", "pc_15", "pb_3",
	}
	invalid := []string{
		"button_light_128_00", "button_light_060_16", "button_light_60_0", "cc_999_99", "cc_7_2",
		"cc_007_02_extra", "pc_16", "pc_", "pb_99", "pb_-1", "chord_0", "", "cc_00a_00",
	}
	for _, id := range valid {
		if !validOnDemandEntityID(id) {
			t.Errorf("%q should be accepted", id)
		}
	}
	for _, id := range invalid {
		if validOnDemandEntityID(id) {
			t.Errorf("%q should be rejected", id)
		}
	}
}

func TestMQTTCommandsCannotCreateUnboundedEntities(t *testing.T) {
	mh, _ := newTestHandler(t, testConfig())
	dev := addTestDevice(mh, "dev", "Dev")

	for i := 0; i < 500; i++ {
		mh.HandleMQTTMessage(fmt.Sprintf("ha-midi/bridge/dev/cc_%03d_99/set", i), []byte("1"))
		mh.HandleMQTTMessage(fmt.Sprintf("ha-midi/bridge/dev/cc_7_%d/set", i), []byte("1"))
	}
	if len(dev.Entities) != 0 {
		t.Fatalf("out-of-range or non-canonical commands created %d entities", len(dev.Entities))
	}
}

func TestUniqueDeviceIDStableForDuplicateNames(t *testing.T) {
	mh, _ := newTestHandler(t, testConfig())
	ins := []drivers.In{&fakeIn{name: "Pad"}, &fakeIn{name: "Pad"}, &fakeIn{name: "Other"}}

	want := []string{"pad", "pad_1", "other"}
	for i, w := range want {
		if got := mh.uniqueDeviceID(ins, i); got != w {
			t.Errorf("uniqueDeviceID(%d) = %q, want %q", i, got, w)
		}
	}
}

func TestDuplicateNamedDevicesStayConnected(t *testing.T) {
	mh, _ := newTestHandler(t, testConfig())
	a, b := &fakeIn{name: "Pad"}, &fakeIn{name: "Pad"}
	listInPorts = func() ([]drivers.In, error) { return []drivers.In{a, b}, nil }

	// Before the fix the suffixed device was disconnected on the next scan.
	for i := 0; i < 3; i++ {
		mh.scanDevices()
		if len(mh.devices) != 2 || len(mh.stopFuncs) != 2 {
			t.Fatalf("scan %d: %d devices, %d listeners, want 2 and 2", i, len(mh.devices), len(mh.stopFuncs))
		}
	}
	a.mu.Lock()
	b.mu.Lock()
	defer a.mu.Unlock()
	defer b.mu.Unlock()
	if a.closes != 0 || b.closes != 0 || a.stopped != 0 || b.stopped != 0 {
		t.Fatal("devices were disconnected during rescans")
	}
}

func TestCommandWorkerProcessesQueuedCommandsInOrder(t *testing.T) {
	mh, _ := newTestHandler(t, testConfig())
	addTestDevice(mh, "dev", "Mixer 20:0")
	out := &fakeOut{name: "Mixer 20:0"}
	listOutPorts = func() ([]drivers.Out, error) { return []drivers.Out{out}, nil }

	if err := mh.Start(); err != nil {
		t.Fatal(err)
	}
	defer mh.Stop()

	for v := 1; v <= 5; v++ {
		if !mh.EnqueueMQTTMessage("ha-midi/bridge/dev/cc_001_00/set", []byte(strconv.Itoa(v))) {
			t.Fatal("enqueue refused")
		}
	}

	deadline := time.Now().Add(2 * time.Second)
	for len(out.sentMessages()) < 5 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	sent := out.sentMessages()
	if len(sent) != 5 {
		t.Fatalf("sent %d messages, want 5", len(sent))
	}
	for i, s := range sent {
		if want := midi.ControlChange(0, 1, uint8(i+1)).Bytes(); string(s) != string(want) {
			t.Fatalf("message %d = %v, want %v (order lost)", i, s, want)
		}
	}
}

func TestEnqueueDropsWhenFullAndRefusesAfterStop(t *testing.T) {
	mh, _ := newTestHandler(t, testConfig())

	// No worker is running, so the queue fills.
	accepted := 0
	for i := 0; i < commandQueueSize+50; i++ {
		if mh.EnqueueMQTTMessage("t", nil) {
			accepted++
		}
	}
	if accepted != commandQueueSize {
		t.Fatalf("accepted %d commands, want %d", accepted, commandQueueSize)
	}

	mh.Stop()
	if mh.EnqueueMQTTMessage("t", nil) {
		t.Fatal("enqueue must be refused after Stop")
	}
}

func TestHealthyTracksDiscoveryLoop(t *testing.T) {
	mh, _ := newTestHandler(t, testConfig())
	if !mh.Healthy(time.Second) {
		t.Fatal("handler that has not started must report healthy")
	}
	mh.lastLoop.Store(time.Now().Add(-time.Minute).UnixNano())
	if mh.Healthy(30 * time.Second) {
		t.Fatal("stale heartbeat must report unhealthy")
	}
	mh.lastLoop.Store(time.Now().UnixNano())
	if !mh.Healthy(30 * time.Second) {
		t.Fatal("fresh heartbeat must report healthy")
	}
}

func TestPanicInCallbackIsRecovered(t *testing.T) {
	mh, _ := newTestHandler(t, testConfig())
	// A device without entity maps makes the handlers write to a nil map.
	broken := &MIDIDevice{ID: "broken", DeviceName: "broken"}
	mh.mutex.Lock()
	mh.devices["broken"] = broken
	mh.mutex.Unlock()

	mh.processMIDIMessage("broken", midi.NoteOn(0, 60, 100)) // must not panic

	if !broken.mu.TryLock() {
		t.Fatal("device lock still held after a recovered panic")
	}
	broken.mu.Unlock()
}

func TestSchedulerRecoversAfterPanicOnNextMessage(t *testing.T) {
	mh, fake := newTestHandler(t, testConfig())
	mh.mutex.Lock()
	mh.devices["broken"] = &MIDIDevice{ID: "broken", DeviceName: "broken"}
	mh.mutex.Unlock()
	addTestDevice(mh, "dev", "Dev")

	mh.processMIDIMessage("broken", midi.NoteOn(0, 60, 100))
	mh.processMIDIMessage("dev", midi.ControlChange(0, 1, 5))
	if _, ok := fake.last("ha-midi/bridge/dev/cc_001_00/state"); !ok {
		t.Fatal("handler stopped working after a recovered panic")
	}
}

func TestReconnectRepublishesDiscovery(t *testing.T) {
	mh, fake := newTestHandler(t, testConfig())
	dev := addTestDevice(mh, "dev", "Dev")
	dev.AddNumberEntity("cc_001_00", "CC", 0, 127, mh.config)
	dev.Registered = true

	mh.OnMQTTReconnect()

	msg, ok := fake.last("homeassistant/number/bridge_dev_cc_001_00/config")
	if !ok || !msg.retained || !strings.Contains(msg.payload, `"availability_mode":"all"`) {
		t.Fatalf("discovery not republished: ok=%v %+v", ok, msg)
	}
}

func TestBrokerURL(t *testing.T) {
	cfg := testConfig()
	cfg.MQTT.Broker = "broker.example"
	cfg.MQTT.Port = 1883
	mq, _ := newTestMQTT(t, cfg)
	if got := mq.brokerURL(); got != "tcp://broker.example:1883" {
		t.Errorf("plain URL = %q", got)
	}
	cfg.MQTT.TLS = true
	cfg.MQTT.Port = 8883
	if got := mq.brokerURL(); got != "ssl://broker.example:8883" {
		t.Errorf("TLS URL = %q", got)
	}
}

func TestConnectHonoursContextCancellation(t *testing.T) {
	cfg := testConfig()
	cfg.MQTT.Broker = "127.0.0.1"
	cfg.MQTT.Port = 1 // nothing listens here
	cfg.MQTT.ClientID = "test"
	mq := NewMQTTClient(cfg, newTestMQTT2Logger(), nil)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- mq.Connect(ctx) }()

	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Connect error = %v, want context deadline", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Connect ignored context cancellation")
	}
	mq.Disconnect()
}

func TestAfterConnectAnnouncesAndSubscribes(t *testing.T) {
	mq, fake := newTestMQTT(t, testConfig())
	var called atomic.Int32
	mq.SetOnConnect(func() { called.Add(1) })

	mq.afterConnect(fake, bridgeStatusTopic("bridge"))

	if msg, ok := fake.last("ha-midi/bridge/status"); !ok || msg.payload != "online" || !msg.retained {
		t.Fatalf("bridge status not announced: %+v ok=%v", msg, ok)
	}
	if len(fake.subscribed) != 1 || fake.subscribed[0] != "homeassistant/status" {
		t.Fatalf("birth topic not subscribed: %v", fake.subscribed)
	}
	if called.Load() != 1 {
		t.Fatalf("onConnect called %d times", called.Load())
	}
}

func TestBirthMessageTriggersRepublish(t *testing.T) {
	mq, _ := newTestMQTT(t, testConfig())
	republished := make(chan struct{}, 4)
	var commands atomic.Int32
	mq.SetOnConnect(func() { republished <- struct{}{} })
	mq.onMessage = func(string, []byte) { commands.Add(1) }

	mq.handleMessage("homeassistant/status", []byte("offline"))
	mq.handleMessage("ha-midi/bridge/dev/x/set", []byte("1"))
	select {
	case <-republished:
		t.Fatal("offline birth message must not republish")
	case <-time.After(50 * time.Millisecond):
	}
	if commands.Load() != 1 {
		t.Fatalf("command handler called %d times, want 1", commands.Load())
	}

	mq.handleMessage("homeassistant/status", []byte("online"))
	select {
	case <-republished:
	case <-time.After(time.Second):
		t.Fatal("online birth message did not republish")
	}
	if commands.Load() != 1 {
		t.Fatal("birth message must not reach the command handler")
	}
}

func TestDisconnectPublishesOfflineStatus(t *testing.T) {
	mq, fake := newTestMQTT(t, testConfig())
	mq.Disconnect()
	if msg, ok := fake.last("ha-midi/bridge/status"); !ok || msg.payload != "offline" || !msg.retained {
		t.Fatalf("offline status not published: %+v ok=%v", msg, ok)
	}

	// Disconnecting a client that never connected must not panic.
	NewMQTTClient(testConfig(), newTestMQTT2Logger(), nil).Disconnect()
}

func TestNotifySystemd(t *testing.T) {
	t.Setenv("NOTIFY_SOCKET", "")
	if err := notifySystemd("READY=1"); err != nil {
		t.Fatalf("no socket must be a no-op, got %v", err)
	}

	path := filepath.Join(t.TempDir(), "notify.sock")
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	t.Setenv("NOTIFY_SOCKET", path)
	if err := notifySystemd("WATCHDOG=1"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	n, _, err := conn.ReadFromUnix(buf)
	if err != nil || string(buf[:n]) != "WATCHDOG=1" {
		t.Fatalf("received %q err=%v", buf[:n], err)
	}

	t.Setenv("NOTIFY_SOCKET", filepath.Join(t.TempDir(), "missing.sock"))
	if err := notifySystemd("READY=1"); err == nil {
		t.Fatal("expected an error for an unreachable socket")
	}
}

func TestSystemdWatchdogInterval(t *testing.T) {
	cases := map[string]time.Duration{
		"":         0,
		"garbage":  0,
		"-5":       0,
		"0":        0,
		"60000000": 60 * time.Second,
	}
	for env, want := range cases {
		t.Setenv("WATCHDOG_USEC", env)
		if got := systemdWatchdogInterval(); got != want {
			t.Errorf("WATCHDOG_USEC=%q -> %v, want %v", env, got, want)
		}
	}
}
