package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func loadConfigString(t *testing.T, body string) *Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	return cfg
}

func TestLoadConfigDefaults(t *testing.T) {
	cfg := loadConfigString(t, "mqtt:\n  broker: localhost\n")

	checks := []struct {
		name string
		got  interface{}
		want interface{}
	}{
		{"port", cfg.MQTT.Port, 1883},
		{"client id", cfg.MQTT.ClientID, "ha-midi-bridge"},
		{"discovery prefix", cfg.MQTT.DiscoveryPrefix, "homeassistant"},
		{"light off", cfg.MIDI.LightOffMethod, "multi"},
		{"pitch bend max", cfg.MIDI.PitchBendMaxValue, int16(8191)},
		{"reconnect", cfg.MIDI.ReconnectInterval, 5 * time.Second},
		{"port scan", cfg.MIDI.PortScanInterval, 30 * time.Second},
		{"step size", cfg.MIDI.RelativeEncoders.StepSize, 1},
		{"send interval", cfg.MIDI.RelativeEncoders.SendInterval, 100 * time.Millisecond},
		{"increment", cfg.MIDI.RelativeEncoders.IncrementValue, 1},
		{"decrement", cfg.MIDI.RelativeEncoders.DecrementValue, 65},
		{"bridge id", cfg.Bridge.ID, "ha-midi-bridge"},
		{"bridge name", cfg.Bridge.Name, "HA-MIDI Bridge"},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}
}

func TestLoadConfigRejectsNonPositiveIntervals(t *testing.T) {
	cfg := loadConfigString(t, "midi:\n  reconnect_interval: -1s\n  port_scan_interval: 0s\n")
	if cfg.MIDI.ReconnectInterval != 5*time.Second || cfg.MIDI.PortScanInterval != 30*time.Second {
		t.Fatalf("intervals not defaulted: %v %v", cfg.MIDI.ReconnectInterval, cfg.MIDI.PortScanInterval)
	}
}

func TestLoadConfigErrors(t *testing.T) {
	if _, err := LoadConfig(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Error("expected error for missing file")
	}
	path := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(path, []byte("mqtt: [unterminated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err == nil {
		t.Error("expected error for invalid YAML")
	}
}

func TestRetainState(t *testing.T) {
	if !loadConfigString(t, "mqtt:\n  broker: x\n").RetainStateMessages() {
		t.Error("retain_state should default to true")
	}
	if loadConfigString(t, "mqtt:\n  retain_state: false\n").RetainStateMessages() {
		t.Error("retain_state: false must disable retention")
	}
	if !loadConfigString(t, "mqtt:\n  retain_state: true\n").RetainStateMessages() {
		t.Error("retain_state: true must enable retention")
	}
}

func TestDeviceOverrides(t *testing.T) {
	cfg := loadConfigString(t, `
midi:
  light_off_method: note_off
  debug_mode: false
  relative_encoders:
    enabled: false
    step_size: 2
  devices:
    - name: "Mixer 20:0"
      light_off_method: velocity_zero
      debug_mode: true
      relative_encoders:
        enabled: true
        step_size: 5
        send_interval: 250ms
        increment_value: 3
        decrement_value: 67
`)

	const dev, other = "Mixer 20:0", "Other 21:0"

	if got := cfg.GetDeviceLightOffMethod(dev); got != "velocity_zero" {
		t.Errorf("device light off = %q", got)
	}
	if got := cfg.GetDeviceLightOffMethod(other); got != "note_off" {
		t.Errorf("fallback light off = %q", got)
	}
	if !cfg.GetDeviceDebugMode(dev) || cfg.GetDeviceDebugMode(other) {
		t.Error("debug mode override or fallback wrong")
	}
	if !cfg.GetDeviceRelativeEncodersEnabled(dev) || cfg.GetDeviceRelativeEncodersEnabled(other) {
		t.Error("relative encoder enabled override or fallback wrong")
	}
	if cfg.GetDeviceRelativeEncodersStepSize(dev) != 5 || cfg.GetDeviceRelativeEncodersStepSize(other) != 2 {
		t.Error("step size override or fallback wrong")
	}
	if cfg.GetDeviceRelativeEncodersSendInterval(dev) != 250*time.Millisecond ||
		cfg.GetDeviceRelativeEncodersSendInterval(other) != 100*time.Millisecond {
		t.Error("send interval override or fallback wrong")
	}
	if cfg.GetDeviceRelativeEncodersIncrementValue(dev) != 3 || cfg.GetDeviceRelativeEncodersIncrementValue(other) != 1 {
		t.Error("increment override or fallback wrong")
	}
	if cfg.GetDeviceRelativeEncodersDecrementValue(dev) != 67 || cfg.GetDeviceRelativeEncodersDecrementValue(other) != 65 {
		t.Error("decrement override or fallback wrong")
	}
	if cfg.GetDeviceConfig(other) != nil {
		t.Error("GetDeviceConfig should return nil without a match")
	}
}
