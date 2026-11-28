package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseALSASeqClientsIgnoresSystemAndRtMidi(t *testing.T) {
	sample1 := `Client info
  cur  clients : 5
  peak clients : 20
  max  clients : 192

Client   0 : "System" [Kernel Legacy]
  Port   0 : "Timer" (Rwe-) [In/Out]
  Port   1 : "Announce" (R-e-) [In]
Client  14 : "Midi Through" [Kernel Legacy]
  Port   0 : "Midi Through Port-0" (RWe-) [In/Out]
Client  20 : "SINCO SMC-Mixer" [Kernel Legacy]
  Port   0 : "SINCO SMC-Mixer-Master" (RWeX) [In/Out]
  Port   1 : "SINCO SMC-Mixer-Private" (RWeX) [In/Out]
Client 128 : "RtMidi Input Client" [User Legacy]
  Port   0 : "RtMidi Input" (-We-) [Out]
`

	// Adding another RtMidi client must not change the external fingerprint.
	sample2 := sample1 + `Client 129 : "RtMidi Output Client" [User Legacy]
  Port   0 : "RtMidi Output" (R-e-) [In]
`

	fp1 := parseALSASeqClients(strings.NewReader(sample1))
	fp2 := parseALSASeqClients(strings.NewReader(sample2))
	if fp1 != fp2 {
		t.Fatalf("RtMidi clients changed fingerprint:\nfp1:\n%s\nfp2:\n%s", fp1, fp2)
	}
	if strings.Contains(fp1, "System") || strings.Contains(fp1, "RtMidi") {
		t.Fatalf("unexpected ignored client in fingerprint:\n%s", fp1)
	}
	if !strings.Contains(fp1, "P:SINCO SMC-Mixer:SINCO SMC-Mixer-Master") {
		t.Fatalf("expected mixer port in fingerprint:\n%s", fp1)
	}

	// Unplugging the mixer must change the fingerprint.
	unplugged := `Client   0 : "System" [Kernel Legacy]
Client  14 : "Midi Through" [Kernel Legacy]
  Port   0 : "Midi Through Port-0" (RWe-) [In/Out]
`
	fp3 := parseALSASeqClients(strings.NewReader(unplugged))
	if fp3 == fp1 {
		t.Fatalf("unplugging device did not change fingerprint")
	}
}

func TestIsFatalALSAError(t *testing.T) {
	if isFatalALSAError(nil) {
		t.Fatal("nil error must not be fatal")
	}
	if isFatalALSAError(os.ErrPermission) {
		t.Fatal("unrelated error must not be fatal")
	}
	cases := []string{
		"open /dev/snd/seq failed: Cannot allocate memory",
		"MidiInAlsa::initialize: error creating ALSA sequencer client object.",
	}
	for _, c := range cases {
		if !isFatalALSAError(errString(c)) {
			t.Fatalf("expected fatal for %q", c)
		}
	}
}

type errString string

func (e errString) Error() string { return string(e) }

func TestLoadConfigDefaultsAndRetainState(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("mqtt:\n  broker: localhost\n"), 0600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}
	if cfg.MIDI.ReconnectInterval != 5*time.Second {
		t.Fatalf("expected default ReconnectInterval 5s, got %v", cfg.MIDI.ReconnectInterval)
	}
	if !cfg.RetainStateMessages() {
		t.Fatal("expected RetainStateMessages default true")
	}

	if err := os.WriteFile(path, []byte("mqtt:\n  broker: localhost\n  retain_state: false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg2, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}
	if cfg2.RetainStateMessages() {
		t.Fatal("expected RetainStateMessages false when explicitly disabled")
	}
}
