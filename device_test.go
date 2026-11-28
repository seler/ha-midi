package main

import (
	"encoding/json"
	"testing"
)

func TestSanitizeEntityID(t *testing.T) {
	cases := map[string]string{
		"M-VAVE SMC-Mixer 20:0": "m_vave_smc_mixer_200",
		"Hello World":           "hello_world",
		"  A--B  ":              "__a__b__",
		"!!!":                   "",
		"":                      "",
		"already_ok_123":        "already_ok_123",
	}
	for in, want := range cases {
		if got := SanitizeEntityID(in); got != want {
			t.Errorf("SanitizeEntityID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCreateMIDIDeviceCleansName(t *testing.T) {
	cfg := testConfig()
	cases := map[string]string{
		"Keystation 49 20:0":            "Bridge Keystation 49",
		"MIDI Mix:MIDI Mix MIDI 1 24:0": "Bridge MIDI Mix MIDI 1",
		"Plain":                         "Bridge Plain",
	}
	for in, want := range cases {
		dev := CreateMIDIDevice("id", in, cfg)
		if dev.HADevice.Name != want {
			t.Errorf("name for %q = %q, want %q", in, dev.HADevice.Name, want)
		}
		if dev.DeviceName != in {
			t.Errorf("DeviceName = %q, want raw %q", dev.DeviceName, in)
		}
	}

	dev := CreateMIDIDevice("dev1", "X", cfg)
	if dev.AvailabilityTopic != "ha-midi/bridge/dev1/availability" {
		t.Errorf("unexpected availability topic %q", dev.AvailabilityTopic)
	}
	if len(dev.HADevice.Identifiers) != 1 || dev.HADevice.Identifiers[0] != "bridge_dev1" {
		t.Errorf("unexpected identifiers %v", dev.HADevice.Identifiers)
	}
}

func TestEntityTypes(t *testing.T) {
	cfg := testConfig()
	dev := CreateMIDIDevice("d", "Dev", cfg)

	dev.AddBinarySensorEntity("bs", "BS", cfg)
	dev.AddLightEntity("li", "LI", cfg)
	dev.AddSwitchEntity("sw", "SW", cfg)
	dev.AddNumberEntity("nu", "NU", 0, 127, cfg)
	dev.AddPercentageEntity("pe", "PE", cfg)
	dev.AddReadOnlyNumberEntity("ron", "RON", 0, 127, cfg)
	dev.AddReadOnlyPercentageEntity("rop", "ROP", cfg)
	dev.AddRelativeEncoderEntity("re", "RE", cfg)
	dev.AddChordEntity("ch", "CH", cfg)

	want := map[string]string{
		"bs":  "binary_sensor",
		"li":  "light",
		"sw":  "switch",
		"nu":  "number",
		"pe":  "number",
		"ron": "sensor",
		"rop": "sensor",
		"re":  "sensor",
		"ch":  "sensor",
	}
	for id, typ := range want {
		if got := dev.GetEntityType(id); got != typ {
			t.Errorf("GetEntityType(%s) = %q, want %q", id, got, typ)
		}
	}
	if got := dev.GetEntityType("missing"); got != "" {
		t.Errorf("GetEntityType(missing) = %q, want empty", got)
	}

	readOnly := map[string]bool{"bs": true, "li": false, "nu": false, "ron": true, "re": true, "ch": true}
	for id, ro := range readOnly {
		if got := dev.IsReadOnlyEntity(id); got != ro {
			t.Errorf("IsReadOnlyEntity(%s) = %v, want %v", id, got, ro)
		}
	}
	if !dev.IsWriteOnlyEntity("li") || dev.IsWriteOnlyEntity("nu") {
		t.Error("only the light entity should be write-only")
	}
}

func TestDiscoveryTopicAndPayload(t *testing.T) {
	cfg := testConfig()
	dev := CreateMIDIDevice("dev", "Dev", cfg)
	dev.AddNumberEntity("cc_001_00", "CC", 0, 127, cfg)

	topic := dev.GetDiscoveryTopic("cc_001_00", "number", "homeassistant", "bridge")
	if topic != "homeassistant/number/bridge_dev_cc_001_00/config" {
		t.Errorf("unexpected topic %q", topic)
	}

	payload, err := dev.GetDiscoveryPayload("cc_001_00")
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]interface{}
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatalf("payload is not JSON: %v", err)
	}
	if decoded["unique_id"] != "bridge_dev_cc_001_00" {
		t.Errorf("unique_id = %v", decoded["unique_id"])
	}
	if decoded["state_topic"] != "ha-midi/bridge/dev/cc_001_00/state" {
		t.Errorf("state_topic = %v", decoded["state_topic"])
	}
	if decoded["command_topic"] != "ha-midi/bridge/dev/cc_001_00/set" {
		t.Errorf("command_topic = %v", decoded["command_topic"])
	}

	if _, err := dev.GetDiscoveryPayload("nope"); err == nil {
		t.Error("expected error for unknown entity")
	}
}

func TestChordTracking(t *testing.T) {
	cfg := testConfig()
	dev := CreateMIDIDevice("d", "Dev", cfg)

	empty := dev.GetCurrentChord(0)

	dev.AddNoteToChord(0, 60)
	dev.AddNoteToChord(0, 64)
	dev.AddNoteToChord(0, 67)
	full := dev.GetCurrentChord(0)
	if full == empty {
		t.Fatal("chord did not change after adding notes")
	}

	dev.RemoveNoteFromChord(0, 60)
	dev.RemoveNoteFromChord(0, 64)
	dev.RemoveNoteFromChord(0, 67)
	if got := dev.GetCurrentChord(0); got != empty {
		t.Fatalf("chord after removal = %q, want %q", got, empty)
	}
}
