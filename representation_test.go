package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"gitlab.com/gomidi/midi/v2"
	"gitlab.com/gomidi/midi/v2/drivers"
)

func TestPortNameHelpers(t *testing.T) {
	cases := []struct{ in, stable, clean string }{
		{"SINCO:SINCO SMC-Mixer-Master 20:0", "SINCO:SINCO SMC-Mixer-Master", "SINCO SMC-Mixer-Master"},
		{"SINCO:SINCO SMC-Mixer-Master 16:1", "SINCO:SINCO SMC-Mixer-Master", "SINCO SMC-Mixer-Master"},
		{"Keystation 49 20:0", "Keystation 49", "Keystation 49"},
		{"RtMidi Output Client:port-0 130:0", "RtMidi Output Client:port-0", "port-0"},
		{"Plain", "Plain", "Plain"},
	}
	for _, c := range cases {
		if got := stablePortName(c.in); got != c.stable {
			t.Errorf("stablePortName(%q) = %q, want %q", c.in, got, c.stable)
		}
		if got := cleanPortName(c.in); got != c.clean {
			t.Errorf("cleanPortName(%q) = %q, want %q", c.in, got, c.clean)
		}
	}
}

func TestDeviceIDIgnoresALSAClientNumbers(t *testing.T) {
	mh, _ := newTestHandler(t, testConfig())
	a := mh.generateDeviceID("SINCO:SINCO SMC-Mixer-Master 16:1", 0)
	b := mh.generateDeviceID("SINCO:SINCO SMC-Mixer-Master 20:0", 0)
	if a != b || a != "sinco_smc_mixer_master" {
		t.Fatalf("IDs differ across re-enumeration: %q vs %q", a, b)
	}
}

func TestInternalPortsAreIgnored(t *testing.T) {
	cfg := testConfig()
	cfg.MIDI.IgnorePorts = []string{"smc-mixer-private"}

	ignored := []string{
		"RtMidi Output Client:port-0 130:0",
		"RtMidi Input Client:port-0 129:0",
		"Midi Through:Midi Through Port-0 14:0",
		"System:Timer 0:0",
		"SINCO:SINCO SMC-Mixer-Private 20:1", // user pattern, compared without case
	}
	kept := []string{
		"SINCO:SINCO SMC-Mixer-Master 20:0",
		"Keystation 49 24:0",
	}
	for _, n := range ignored {
		if !cfg.portIgnored(n) {
			t.Errorf("%q should be ignored", n)
		}
	}
	for _, n := range kept {
		if cfg.portIgnored(n) {
			t.Errorf("%q should be kept", n)
		}
	}
}

// The bridge's own output client has a readable port, so it shows up in the
// input list. Registering it as a device made the bridge listen to its own
// light commands and create devices named "port-0".
func TestBridgeDoesNotRegisterItsOwnPorts(t *testing.T) {
	cfg := testConfig()
	cfg.MIDI.IgnorePorts = []string{"SMC-Mixer-Private"}
	mh, _ := newTestHandler(t, cfg)

	listInPorts = func() ([]drivers.In, error) {
		return []drivers.In{
			&fakeIn{name: "Midi Through:Midi Through Port-0 14:0"},
			&fakeIn{name: "SINCO:SINCO SMC-Mixer-Master 20:0"},
			&fakeIn{name: "SINCO:SINCO SMC-Mixer-Private 20:1"},
			&fakeIn{name: "RtMidi Output Client:port-0 130:0"},
			&fakeIn{name: "RtMidi Output Client:port-0 131:0"},
		}, nil
	}
	listOutPorts = func() ([]drivers.Out, error) {
		return []drivers.Out{
			&fakeOut{name: "RtMidi Input Client:port-0 129:0"},
			&fakeOut{name: "SINCO:SINCO SMC-Mixer-Master 20:0"},
		}, nil
	}

	mh.scanDevices()
	if len(mh.devices) != 1 {
		t.Fatalf("registered %d devices, want 1: %v", len(mh.devices), keysOf(mh.devices))
	}
	if _, ok := mh.devices["sinco_smc_mixer_master"]; !ok {
		t.Fatalf("expected the Master device, got %v", keysOf(mh.devices))
	}

	// The fallback must never pick an internal port, even when nothing matches.
	other := &MIDIDevice{ID: "x", DeviceName: "Unrelated 99:0"}
	out, err := mh.findOutputPortForDevice(other)
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(out.String(), "RtMidi") {
		t.Fatalf("fallback chose internal port %q", out.String())
	}
}

func keysOf(m map[string]*MIDIDevice) []string {
	var k []string
	for key := range m {
		k = append(k, key)
	}
	return k
}

func TestDeviceConfigMatchesAcrossReenumeration(t *testing.T) {
	cfg := loadConfigString(t, `
midi:
  light_off_method: note_off
  devices:
    - name: "SINCO SMC-Mixer-Master"
      light_off_method: velocity_zero
    - name: "SINCO:SINCO SMC-Mixer-Private"
      light_off_method: velocity_one
`)
	if got := cfg.GetDeviceLightOffMethod("SINCO:SINCO SMC-Mixer-Master 20:0"); got != "velocity_zero" {
		t.Errorf("clean-name match = %q", got)
	}
	if got := cfg.GetDeviceLightOffMethod("SINCO:SINCO SMC-Mixer-Master 16:1"); got != "velocity_zero" {
		t.Errorf("match after client renumbering = %q", got)
	}
	if got := cfg.GetDeviceLightOffMethod("SINCO:SINCO SMC-Mixer-Private 20:1"); got != "velocity_one" {
		t.Errorf("stable-name match = %q", got)
	}
	if got := cfg.GetDeviceLightOffMethod("Other 1:0"); got != "note_off" {
		t.Errorf("fallback = %q", got)
	}
}

func TestChordSensorsAreOptional(t *testing.T) {
	mh, fake := newTestHandler(t, testConfig())
	addTestDevice(mh, "dev", "Dev")
	mh.processMIDIMessage("dev", midi.NoteOn(0, 60, 100))
	for _, m := range fake.messages() {
		if strings.Contains(m.topic, "chord_") {
			t.Fatalf("chord entity published while chord_sensors is off: %s", m.topic)
		}
	}
}

func discoveryDoc(device, state string) string {
	b, _ := json.Marshal(map[string]interface{}{
		"device":       map[string]interface{}{"identifiers": []string{device}},
		"state_topic":  state,
		"availability": []map[string]string{{"topic": "ha-midi/bridge/status"}, {"topic": "ha-midi/bridge/" + strings.TrimPrefix(device, "bridge_") + "/availability"}},
	})
	return string(b)
}

func TestPlanPrune(t *testing.T) {
	entries := map[string][]byte{
		"homeassistant/number/bridge_sinco_smc_mixer_master_161_pb_0/config":       []byte(discoveryDoc("bridge_sinco_smc_mixer_master_161", "ha-midi/bridge/sinco_smc_mixer_master_161/pb_0/state")),
		"homeassistant/sensor/bridge_rtmidi_output_client_port_0_1300_cc_1/config": []byte(discoveryDoc("bridge_rtmidi_output_client_port_0_1300", "ha-midi/bridge/rtmidi_output_client_port_0_1300/cc_1/state")),
		"homeassistant/number/bridge_sinco_smc_mixer_master_pb_0/config":           []byte(discoveryDoc("bridge_sinco_smc_mixer_master", "ha-midi/bridge/sinco_smc_mixer_master/pb_0/state")),
		"homeassistant/sensor/zigbee_abc_temp/config":                              []byte(`{"device":{"identifiers":["zigbee_abc"]},"state_topic":"zigbee/abc"}`),
		"homeassistant/sensor/other_bridge_x/config":                               []byte(`{"device":{"identifiers":["other-bridge_x"]}}`),
		"homeassistant/sensor/bad/config":                                          []byte(`not json`),
		"homeassistant/status":                                                     []byte(`online`),
	}
	keep := map[string]bool{"bridge_sinco_smc_mixer_master": true}

	items := planPrune(entries, "bridge", keep)
	if len(items) != 2 {
		t.Fatalf("planned %d items, want 2: %+v", len(items), items)
	}
	for _, item := range items {
		if strings.Contains(item.configTopic, "zigbee") || item.deviceID == "bridge_sinco_smc_mixer_master" {
			t.Errorf("planned a topic that must be kept: %+v", item)
		}
		for _, topic := range item.clearTopics {
			if topic == "ha-midi/bridge/status" {
				t.Errorf("shared bridge status topic scheduled for clearing: %+v", item)
			}
		}
	}
	first := items[0]
	if first.configTopic != "homeassistant/number/bridge_sinco_smc_mixer_master_161_pb_0/config" {
		t.Errorf("items not sorted by topic: %s", first.configTopic)
	}
	want := map[string]bool{
		"ha-midi/bridge/sinco_smc_mixer_master_161/pb_0/state":   true,
		"ha-midi/bridge/sinco_smc_mixer_master_161/availability": true,
	}
	for _, topic := range first.clearTopics {
		delete(want, topic)
	}
	if len(want) != 0 {
		t.Errorf("state or availability topics not scheduled: %v", want)
	}
}

func TestExecutePruneClearsRetainedOnce(t *testing.T) {
	mq, fake := newTestMQTT(t, testConfig())
	items := []pruneItem{
		{configTopic: "c1", clearTopics: []string{"s1", "a"}},
		{configTopic: "c2", clearTopics: []string{"s2", "a"}},
	}
	if err := mq.executePrune(items); err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, m := range fake.messages() {
		if m.payload != "" || !m.retained {
			t.Errorf("prune must publish empty retained payloads: %+v", m)
		}
		counts[m.topic]++
	}
	for _, topic := range []string{"c1", "c2", "s1", "s2", "a"} {
		if counts[topic] != 1 {
			t.Errorf("%s cleared %d times, want 1", topic, counts[topic])
		}
	}
}

func TestCollectRetainedSettlesAndUnsubscribes(t *testing.T) {
	mq, fake := newTestMQTT(t, testConfig())
	const filter = "homeassistant/+/+/config"

	done := make(chan map[string][]byte, 1)
	go func() {
		got, err := mq.collectRetained(context.Background(), filter, 80*time.Millisecond)
		if err != nil {
			t.Error(err)
		}
		done <- got
	}()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		fake.mu.Lock()
		ready := fake.callbacks[filter] != nil
		fake.mu.Unlock()
		if ready {
			break
		}
		time.Sleep(time.Millisecond)
	}
	fake.deliver(filter, "homeassistant/sensor/a/config", "A")
	fake.deliver(filter, "homeassistant/sensor/b/config", "B")
	fake.deliver(filter, "homeassistant/sensor/gone/config", "") // empty payload: not retained state

	select {
	case got := <-done:
		if len(got) != 2 || string(got["homeassistant/sensor/a/config"]) != "A" {
			t.Fatalf("collected %v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("collection did not settle")
	}
	if len(fake.unsubscribed) != 1 || fake.unsubscribed[0] != filter {
		t.Fatalf("unsubscribed = %v", fake.unsubscribed)
	}
}

func TestCollectRetainedHonoursContext(t *testing.T) {
	mq, _ := newTestMQTT(t, testConfig())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := mq.collectRetained(ctx, "x/+/+/config", time.Hour); err == nil {
		t.Fatal("expected context error")
	}
}

func TestQuietClientUsesSeparateIdentityAndNoWill(t *testing.T) {
	cfg := testConfig()
	cfg.MQTT.Broker = "127.0.0.1"
	cfg.MQTT.Port = 1
	cfg.MQTT.ClientID = "bridge-id"
	mq := NewMQTTClient(cfg, newTestMQTT2Logger(), nil)
	mq.quiet = true

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_ = mq.Connect(ctx)
	opts := mq.client.OptionsReader()
	if opts.ClientID() != "bridge-id-tool" {
		t.Errorf("client ID = %q, want a separate identity", opts.ClientID())
	}
	if opts.WillEnabled() {
		t.Error("quiet client must not set a last will")
	}
	mq.Disconnect()
}
