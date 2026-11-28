package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitlab.com/gomidi/midi/v2"
	"gitlab.com/gomidi/midi/v2/drivers"
)

const alsaFixtureHeader = "Client info\n  cur  clients : %d\n  peak clients : 20\n  max  clients : 192\n\n"

func writeALSAFixture(t *testing.T, body string) {
	t.Helper()
	if err := os.WriteFile(alsaSeqClientsPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func alsaFixture(cur int, clients ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, alsaFixtureHeader, cur)
	b.WriteString("Client   0 : \"System\" [Kernel]\n  Port   0 : \"Timer\" (Rwe-)\n")
	for i, name := range clients {
		fmt.Fprintf(&b, "Client  %d : \"%s\" [Kernel]\n  Port   0 : \"%s MIDI 1\" (RWe-)\n", 20+i, name, name)
	}
	return b.String()
}

func TestPortCacheKeepsListOnError(t *testing.T) {
	mh, _ := newTestHandler(t, testConfig())
	in := &fakeIn{name: "A"}
	var calls int32
	var fail atomic.Bool
	listInPorts = func() ([]drivers.In, error) {
		atomic.AddInt32(&calls, 1)
		if fail.Load() {
			return nil, errors.New("driver unavailable")
		}
		return []drivers.In{in}, nil
	}

	if got := mh.getCachedInPorts(); len(got) != 1 {
		t.Fatalf("expected 1 port, got %d", len(got))
	}
	// A populated cache is reused until PortScanInterval elapses.
	mh.getCachedInPorts()
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("expected 1 enumeration, got %d", n)
	}

	// Force expiry; enumeration now fails, so the old list must survive.
	mh.config.MIDI.PortScanInterval = time.Nanosecond
	fail.Store(true)
	time.Sleep(time.Millisecond)
	if got := mh.getCachedInPorts(); len(got) != 1 {
		t.Fatalf("list lost after enumeration error: %d ports", len(got))
	}
}

func TestPortEnumerationFatalErrorReportedOnce(t *testing.T) {
	mh, _ := newTestHandler(t, testConfig())
	var fatals int32
	mh.SetOnFatal(func(error) { atomic.AddInt32(&fatals, 1) })

	listInPorts = func() ([]drivers.In, error) {
		return nil, errors.New("open /dev/snd/seq failed: Cannot allocate memory")
	}
	listOutPorts = func() ([]drivers.Out, error) {
		return nil, errors.New("MidiOutAlsa::initialize: error creating ALSA sequencer client object.")
	}

	mh.getCachedInPorts()
	mh.getCachedOutPorts()
	mh.getCachedInPorts()
	if n := atomic.LoadInt32(&fatals); n != 1 {
		t.Fatalf("fatal callback ran %d times, want 1", n)
	}
}

func TestPortEnumerationNonFatalErrorIsNotFatal(t *testing.T) {
	mh, _ := newTestHandler(t, testConfig())
	mh.SetOnFatal(func(error) { t.Error("unexpected fatal") })
	listInPorts = func() ([]drivers.In, error) { return nil, errors.New("transient") }
	mh.getCachedInPorts()
}

func TestPortCacheRefreshesOnlyWhenALSAChanges(t *testing.T) {
	mh, _ := newTestHandler(t, testConfig())
	var calls int32
	listInPorts = func() ([]drivers.In, error) {
		atomic.AddInt32(&calls, 1)
		return []drivers.In{&fakeIn{name: "A"}}, nil
	}

	writeALSAFixture(t, alsaFixture(2, "Mixer"))
	mh.getCachedInPorts()
	mh.getCachedInPorts()
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("enumerated %d times for unchanged ALSA state", n)
	}

	// Our own RtMidi clients must not count as a topology change.
	writeALSAFixture(t, alsaFixture(3, "Mixer", "RtMidi Input Client"))
	mh.getCachedInPorts()
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("RtMidi client triggered re-enumeration (%d calls)", n)
	}

	writeALSAFixture(t, alsaFixture(3, "Mixer", "Keyboard"))
	mh.getCachedInPorts()
	if n := atomic.LoadInt32(&calls); n != 2 {
		t.Fatalf("expected re-enumeration after topology change, got %d calls", n)
	}
}

func TestOutPortRefreshClosesStaleSenders(t *testing.T) {
	mh, _ := newTestHandler(t, testConfig())
	out := &fakeOut{name: "Mixer"}
	listOutPorts = func() ([]drivers.Out, error) { return []drivers.Out{out}, nil }

	writeALSAFixture(t, alsaFixture(2, "Mixer"))
	mh.getCachedOutPorts()
	if _, err := mh.createManagedSender(out, "k"); err != nil {
		t.Fatal(err)
	}
	if !out.IsOpen() {
		t.Fatal("sender did not open the port")
	}

	writeALSAFixture(t, alsaFixture(3, "Mixer", "Keyboard"))
	mh.getCachedOutPorts()
	if out.IsOpen() {
		t.Fatal("stale sender port still open after topology change")
	}
	if len(mh.activeSenders) != 0 {
		t.Fatal("stale sender not discarded")
	}
}

func TestALSAClientWatchdog(t *testing.T) {
	mh, _ := newTestHandler(t, testConfig())
	var fatals int32
	mh.SetOnFatal(func(error) { atomic.AddInt32(&fatals, 1) })

	writeALSAFixture(t, alsaFixture(10, "Mixer"))
	if mh.checkALSAClientUsage() {
		t.Fatal("10 of 192 clients must not trip the watchdog")
	}

	writeALSAFixture(t, alsaFixture(180, "Mixer"))
	if !mh.checkALSAClientUsage() {
		t.Fatal("180 of 192 clients must trip the watchdog")
	}
	if atomic.LoadInt32(&fatals) != 1 {
		t.Fatalf("fatal callback ran %d times", fatals)
	}

	// Without procfs the watchdog stays silent.
	if err := os.Remove(alsaSeqClientsPath); err != nil {
		t.Fatal(err)
	}
	mh2, _ := newTestHandler(t, testConfig())
	if mh2.checkALSAClientUsage() {
		t.Fatal("watchdog must ignore missing procfs")
	}
}

func TestParseALSAClientUsage(t *testing.T) {
	cur, max, ok := parseALSAClientUsage(strings.NewReader(alsaFixture(7, "Mixer")))
	if !ok || cur != 7 || max != 192 {
		t.Fatalf("got cur=%d max=%d ok=%v", cur, max, ok)
	}
	if _, _, ok := parseALSAClientUsage(strings.NewReader("garbage\n")); ok {
		t.Fatal("garbage must not parse")
	}
	if _, _, ok := parseALSAClientUsage(strings.NewReader("  cur  clients : 3\n")); ok {
		t.Fatal("missing max must not parse")
	}
	if _, _, ok := parseALSAClientUsage(strings.NewReader("  cur  clients : x\n  max  clients : 192\n")); ok {
		t.Fatal("non-numeric value must not parse")
	}
}

func TestALSAClientsNearLimit(t *testing.T) {
	cases := []struct {
		cur, max int
		want     bool
	}{
		{0, 192, false},
		{172, 192, false},
		{173, 192, true},
		{192, 192, true},
		{5, 0, false},
	}
	for _, c := range cases {
		if got := alsaClientsNearLimit(c.cur, c.max); got != c.want {
			t.Errorf("alsaClientsNearLimit(%d,%d) = %v, want %v", c.cur, c.max, got, c.want)
		}
	}
}

func TestScanDevicesConnectAndDisconnect(t *testing.T) {
	cfg := testConfig()
	cfg.MIDI.PortScanInterval = time.Nanosecond
	mh, fake := newTestHandler(t, cfg)

	in := &fakeIn{name: "Mixer 20:0"}
	var present atomic.Bool
	present.Store(true)
	listInPorts = func() ([]drivers.In, error) {
		if present.Load() {
			return []drivers.In{in}, nil
		}
		return nil, nil
	}

	mh.scanDevices()
	if len(mh.devices) != 1 || len(mh.stopFuncs) != 1 || len(mh.inPorts) != 1 {
		t.Fatalf("device not connected: %d/%d/%d", len(mh.devices), len(mh.stopFuncs), len(mh.inPorts))
	}

	// A second scan must not reconnect.
	mh.scanDevices()
	if len(mh.devices) != 1 {
		t.Fatal("duplicate device created")
	}

	// Data flows from the port into MQTT.
	in.emit(0x90, 60, 100)
	if _, ok := fake.last("ha-midi/bridge/mixer/button_state_060_00/state"); !ok {
		t.Fatalf("note on not published; messages: %+v", fake.messages())
	}

	// Unplug: the port disappears, the device goes offline and ports close.
	present.Store(false)
	time.Sleep(time.Millisecond)
	mh.scanDevices()
	if len(mh.devices) != 0 || len(mh.stopFuncs) != 0 || len(mh.inPorts) != 0 {
		t.Fatal("device not removed after unplug")
	}
	in.mu.Lock()
	closes, stopped := in.closes, in.stopped
	in.mu.Unlock()
	if closes != 1 || stopped != 1 {
		t.Fatalf("in port closes=%d stops=%d, want 1 and 1", closes, stopped)
	}
	if msg, _ := fake.last("ha-midi/bridge/mixer/availability"); msg.payload != "offline" {
		t.Fatalf("expected offline availability, got %+v", msg)
	}
}

func TestScanDevicesListenFailureLeavesNoState(t *testing.T) {
	mh, _ := newTestHandler(t, testConfig())
	in := &fakeIn{name: "Broken 1:0", listenErr: errors.New("busy")}
	listInPorts = func() ([]drivers.In, error) { return []drivers.In{in}, nil }

	mh.scanDevices()
	if len(mh.devices) != 0 || len(mh.stopFuncs) != 0 || len(mh.inPorts) != 0 {
		t.Fatal("failed connect left state behind")
	}
}

func TestScanDevicesFatalListenError(t *testing.T) {
	mh, _ := newTestHandler(t, testConfig())
	var fatal atomic.Bool
	mh.SetOnFatal(func(error) { fatal.Store(true) })
	in := &fakeIn{name: "Mixer", listenErr: errors.New("open /dev/snd/seq failed: Cannot allocate memory")}
	listInPorts = func() ([]drivers.In, error) { return []drivers.In{in}, nil }

	mh.scanDevices()
	if !fatal.Load() {
		t.Fatal("ALSA exhaustion during connect must be reported as fatal")
	}
}

func TestGenerateDeviceID(t *testing.T) {
	mh, _ := newTestHandler(t, testConfig())
	if got := mh.generateDeviceID("My Device 20:0", 3); got != "my_device" {
		t.Errorf("got %q", got)
	}
	if got := mh.generateDeviceID("!!!", 3); got != "midi_device_3" {
		t.Errorf("got %q", got)
	}
}

func TestProcessMIDIMessages(t *testing.T) {
	cfg := testConfig()
	cfg.MIDI.ChordSensors = true
	mh, fake := newTestHandler(t, cfg)
	addTestDevice(mh, "dev", "Dev 1:0")

	state := func(entity string) string {
		msg, ok := fake.last("ha-midi/bridge/dev/" + entity + "/state")
		if !ok {
			t.Fatalf("no state published for %s", entity)
		}
		return msg.payload
	}

	mh.processMIDIMessage("dev", midi.NoteOn(0, 60, 100))
	if got := state("button_state_060_00"); got != "ON" {
		t.Errorf("note on state = %s", got)
	}
	if got := state("chord_0"); got == "" {
		t.Error("chord state empty")
	}
	mh.processMIDIMessage("dev", midi.NoteOff(0, 60))
	if got := state("button_state_060_00"); got != "OFF" {
		t.Errorf("note off state = %s", got)
	}

	mh.processMIDIMessage("dev", midi.ControlChange(2, 7, 99))
	if got := state("cc_007_02"); got != "99" {
		t.Errorf("cc state = %s", got)
	}

	mh.processMIDIMessage("dev", midi.ProgramChange(1, 12))
	if got := state("pc_1"); got != "12" {
		t.Errorf("program change state = %s", got)
	}

	mh.processMIDIMessage("dev", midi.Pitchbend(0, 0))
	if got := state("pb_0"); got != "50" {
		t.Errorf("pitch bend centre = %s, want 50", got)
	}
	mh.processMIDIMessage("dev", midi.Pitchbend(0, 8191))
	if got := state("pb_0"); got != "100" {
		t.Errorf("pitch bend max = %s, want 100", got)
	}
	mh.processMIDIMessage("dev", midi.Pitchbend(0, -8192))
	if got := state("pb_0"); got != "0" {
		t.Errorf("pitch bend min = %s, want 0", got)
	}

	// Unknown devices are ignored without panicking.
	mh.processMIDIMessage("ghost", midi.NoteOn(0, 1, 1))
}

func TestPitchBendSuppressesDuplicates(t *testing.T) {
	mh, fake := newTestHandler(t, testConfig())
	addTestDevice(mh, "dev", "Dev")

	mh.processMIDIMessage("dev", midi.Pitchbend(0, 100))
	before := len(fake.messages())
	mh.processMIDIMessage("dev", midi.Pitchbend(0, 100))
	if len(fake.messages()) != before {
		t.Fatal("duplicate pitch bend value was republished")
	}
}

func TestRelativeEncoderAccumulates(t *testing.T) {
	cfg := testConfig()
	cfg.MIDI.RelativeEncoders.Enabled = true
	mh, fake := newTestHandler(t, cfg)
	addTestDevice(mh, "dev", "Dev")

	// Three increments and one decrement within the send interval net to +2.
	for _, v := range []uint8{1, 1, 1, 65} {
		mh.processMIDIMessage("dev", midi.ControlChange(0, 10, v))
	}

	topic := "ha-midi/bridge/dev/cc_010_00/state"
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := fake.last(topic); ok {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	msg, ok := fake.last(topic)
	if !ok {
		t.Fatal("accumulated change never published")
	}
	if msg.payload != "2" {
		t.Fatalf("accumulated change = %s, want 2", msg.payload)
	}
	count := 0
	for _, m := range fake.messages() {
		if m.topic == topic {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("published %d times, want one batched message", count)
	}
}

func TestHandleMQTTMessageSendsButtonLight(t *testing.T) {
	mh, fake := newTestHandler(t, testConfig())
	dev := addTestDevice(mh, "dev", "Mixer 20:0")
	out := &fakeOut{name: "Mixer 20:0"}
	listOutPorts = func() ([]drivers.Out, error) { return []drivers.Out{out}, nil }

	mh.HandleMQTTMessage("ha-midi/bridge/dev/button_light_060_00/set", []byte("ON"))
	mh.HandleMQTTMessage("ha-midi/bridge/dev/button_light_060_00/set", []byte("ON"))

	sent := out.sentMessages()
	if len(sent) != 2 {
		t.Fatalf("sent %d messages, want 2", len(sent))
	}
	want := midi.NoteOn(0, 60, 127).Bytes()
	for _, s := range sent {
		if string(s) != string(want) {
			t.Fatalf("sent %v, want %v", s, want)
		}
	}
	if out.opens != 1 {
		t.Fatalf("port opened %d times, want 1 (sender must be reused)", out.opens)
	}
	if msg, ok := fake.last("ha-midi/bridge/dev/button_light_060_00/state"); !ok || msg.payload != "ON" {
		t.Fatalf("state not echoed: %+v ok=%v", msg, ok)
	}
	if _, ok := dev.EntityStates["button_light_060_00"]; !ok {
		t.Fatal("entity state not recorded")
	}

	mh.HandleMQTTMessage("ha-midi/bridge/dev/button_light_060_00/set", []byte("OFF"))
	if len(out.sentMessages()) < 3 {
		t.Fatal("OFF produced no MIDI")
	}
}

func TestHandleMQTTMessageSendFailureReopensPort(t *testing.T) {
	mh, _ := newTestHandler(t, testConfig())
	addTestDevice(mh, "dev", "Mixer 20:0")
	out := &fakeOut{name: "Mixer 20:0"}
	listOutPorts = func() ([]drivers.Out, error) { return []drivers.Out{out}, nil }
	topic := "ha-midi/bridge/dev/button_light_001_00/set"

	mh.HandleMQTTMessage(topic, []byte("ON"))
	out.mu.Lock()
	out.sendErr = errors.New("device gone")
	out.mu.Unlock()
	mh.HandleMQTTMessage(topic, []byte("ON"))
	if out.IsOpen() {
		t.Fatal("failed sender must close its port")
	}

	out.mu.Lock()
	out.sendErr = nil
	out.mu.Unlock()
	mh.HandleMQTTMessage(topic, []byte("ON"))
	if out.opens != 2 {
		t.Fatalf("port opened %d times, want 2 (reopen after failure)", out.opens)
	}
}

func TestHandleMQTTMessageRejectsBadInput(t *testing.T) {
	mh, fake := newTestHandler(t, testConfig())
	addTestDevice(mh, "dev", "Dev")
	out := &fakeOut{name: "Dev"}
	listOutPorts = func() ([]drivers.Out, error) { return []drivers.Out{out}, nil }

	for _, topic := range []string{
		"short/topic",
		"other/bridge/dev/cc_001_00/set",
		"ha-midi/other-bridge/dev/cc_001_00/set",
		"ha-midi/bridge/ghost/cc_001_00/set",
		"ha-midi/bridge/dev/cc_001_00/state",
		"ha-midi/bridge/dev/unknown_entity/set",
		"ha-midi/bridge/dev/button_light_x_y/set",
	} {
		mh.HandleMQTTMessage(topic, []byte("ON"))
	}
	if len(out.sentMessages()) != 0 {
		t.Fatalf("invalid commands produced MIDI: %v", out.sentMessages())
	}
	for _, m := range fake.messages() {
		if strings.HasSuffix(m.topic, "/state") {
			t.Fatalf("invalid command echoed state: %+v", m)
		}
	}
}

func TestHandleMQTTMessageNoOutputPort(t *testing.T) {
	mh, fake := newTestHandler(t, testConfig())
	addTestDevice(mh, "dev", "Dev")
	mh.HandleMQTTMessage("ha-midi/bridge/dev/button_light_001_00/set", []byte("ON"))
	if _, ok := fake.last("ha-midi/bridge/dev/button_light_001_00/state"); ok {
		t.Fatal("state echoed although no MIDI was sent")
	}
}

func TestOnMQTTReconnectResubscribesAndRepublishes(t *testing.T) {
	mh, fake := newTestHandler(t, testConfig())
	registered := addTestDevice(mh, "reg", "Reg")
	registered.Registered = true
	addTestDevice(mh, "unreg", "Unreg")

	mh.OnMQTTReconnect()

	if len(fake.subscribed) != 1 || fake.subscribed[0] != "ha-midi/bridge/reg/+/set" {
		t.Fatalf("subscriptions: %v", fake.subscribed)
	}
	msg, ok := fake.last("ha-midi/bridge/reg/availability")
	if !ok || msg.payload != "online" {
		t.Fatalf("availability not republished: %+v ok=%v", msg, ok)
	}
	if _, ok := fake.last("ha-midi/bridge/unreg/availability"); ok {
		t.Fatal("unregistered device must not be republished")
	}
}

func TestStopReleasesResources(t *testing.T) {
	mh, _ := newTestHandler(t, testConfig())
	out := &fakeOut{name: "Mixer"}
	if _, err := mh.createManagedSender(out, "k"); err != nil {
		t.Fatal(err)
	}
	in := &fakeIn{name: "Mixer"}
	listInPorts = func() ([]drivers.In, error) { return []drivers.In{in}, nil }
	mh.scanDevices()

	mh.Stop()
	mh.Stop() // idempotent

	if out.IsOpen() {
		t.Error("output port left open")
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.closes != 1 || in.stopped != 1 {
		t.Errorf("input closes=%d stops=%d, want 1 and 1", in.closes, in.stopped)
	}
}

func TestReportFatalWithoutCallback(t *testing.T) {
	mh, _ := newTestHandler(t, testConfig())
	mh.reportFatal(errors.New("boom")) // must not panic
}

// TestConcurrentAccess exercises MIDI callbacks, MQTT commands, encoder timers
// and reconnect handling in parallel. Run with -race.
func TestConcurrentAccess(t *testing.T) {
	cfg := testConfig()
	cfg.MIDI.RelativeEncoders.Enabled = true
	cfg.MIDI.RelativeEncoders.SendInterval = time.Millisecond
	mh, _ := newTestHandler(t, cfg)
	dev := addTestDevice(mh, "dev", "Mixer 20:0")
	dev.Registered = true
	out := &fakeOut{name: "Mixer 20:0"}
	listOutPorts = func() ([]drivers.Out, error) { return []drivers.Out{out}, nil }

	var wg sync.WaitGroup
	run := func(n int, fn func(i int)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < n; i++ {
				fn(i)
			}
		}()
	}

	run(300, func(i int) { mh.processMIDIMessage("dev", midi.ControlChange(0, uint8(i%8), uint8(i%128))) })
	run(300, func(i int) { mh.processMIDIMessage("dev", midi.NoteOn(0, uint8(i%32), 100)) })
	run(300, func(i int) { mh.processMIDIMessage("dev", midi.ControlChange(1, 10, 1)) })
	run(300, func(i int) { mh.processMIDIMessage("dev", midi.Pitchbend(0, int16(i))) })
	run(150, func(i int) {
		mh.HandleMQTTMessage(fmt.Sprintf("ha-midi/bridge/dev/button_light_%03d_00/set", i%32), []byte("ON"))
	})
	run(150, func(i int) {
		mh.HandleMQTTMessage(fmt.Sprintf("ha-midi/bridge/dev/cc_%03d_00/set", i%8), []byte("64"))
	})
	run(50, func(int) { mh.OnMQTTReconnect() })
	run(50, func(int) { mh.updateExistingDeviceEntities() })
	wg.Wait()

	mh.Stop()
}
