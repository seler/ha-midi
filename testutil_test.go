package main

import (
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/sirupsen/logrus"
	"gitlab.com/gomidi/midi/v2/drivers"
)

// fakeToken is an immediately completed (or never completing) paho token.
type fakeToken struct {
	err     error
	timeout bool // WaitTimeout reports false
}

func (t *fakeToken) Wait() bool                     { return true }
func (t *fakeToken) WaitTimeout(time.Duration) bool { return !t.timeout }
func (t *fakeToken) Done() <-chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}
func (t *fakeToken) Error() error { return t.err }

type publishedMessage struct {
	topic    string
	retained bool
	payload  string
}

// fakeMQTTClient records publishes and subscriptions. Unimplemented
// mqtt.Client methods panic through the embedded nil interface.
type fakeMQTTClient struct {
	mqtt.Client

	mu           sync.Mutex
	connected    bool
	published    []publishedMessage
	subscribed   []string
	callbacks    map[string]mqtt.MessageHandler
	unsubscribed []string
	publishErr   error
	publishHang  bool
	subscribeOK  bool
}

func newFakeMQTTClient() *fakeMQTTClient {
	return &fakeMQTTClient{connected: true, subscribeOK: true}
}

func (f *fakeMQTTClient) IsConnected() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connected
}

func (f *fakeMQTTClient) setConnected(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.connected = v
}

func (f *fakeMQTTClient) Publish(topic string, qos byte, retained bool, payload interface{}) mqtt.Token {
	f.mu.Lock()
	defer f.mu.Unlock()
	var body string
	switch v := payload.(type) {
	case []byte:
		body = string(v)
	case string:
		body = v
	}
	f.published = append(f.published, publishedMessage{topic: topic, retained: retained, payload: body})
	return &fakeToken{err: f.publishErr, timeout: f.publishHang}
}

func (f *fakeMQTTClient) Subscribe(topic string, qos byte, cb mqtt.MessageHandler) mqtt.Token {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.subscribed = append(f.subscribed, topic)
	if cb != nil {
		if f.callbacks == nil {
			f.callbacks = make(map[string]mqtt.MessageHandler)
		}
		f.callbacks[topic] = cb
	}
	if !f.subscribeOK {
		return &fakeToken{err: errors.New("subscribe refused")}
	}
	return &fakeToken{}
}

func (f *fakeMQTTClient) Disconnect(uint) {}

func (f *fakeMQTTClient) Unsubscribe(topics ...string) mqtt.Token {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unsubscribed = append(f.unsubscribed, topics...)
	return &fakeToken{}
}

// deliver invokes the callback registered for filter, as the broker would for
// a retained message.
func (f *fakeMQTTClient) deliver(filter, topic, payload string) {
	f.mu.Lock()
	cb := f.callbacks[filter]
	f.mu.Unlock()
	if cb != nil {
		cb(f, fakeMessage{topic: topic, payload: []byte(payload)})
	}
}

type fakeMessage struct {
	mqtt.Message
	topic   string
	payload []byte
}

func (m fakeMessage) Topic() string   { return m.topic }
func (m fakeMessage) Payload() []byte { return m.payload }

func (f *fakeMQTTClient) messages() []publishedMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]publishedMessage(nil), f.published...)
}

func (f *fakeMQTTClient) last(topic string) (publishedMessage, bool) {
	msgs := f.messages()
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].topic == topic {
			return msgs[i], true
		}
	}
	return publishedMessage{}, false
}

// fakeOut is a MIDI output port that records sent messages.
type fakeOut struct {
	name    string
	mu      sync.Mutex
	open    bool
	opens   int
	closes  int
	sent    [][]byte
	sendErr error
}

func (o *fakeOut) Open() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.open = true
	o.opens++
	return nil
}
func (o *fakeOut) Close() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.open = false
	o.closes++
	return nil
}
func (o *fakeOut) IsOpen() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.open
}
func (o *fakeOut) Number() int             { return 0 }
func (o *fakeOut) String() string          { return o.name }
func (o *fakeOut) Underlying() interface{} { return nil }
func (o *fakeOut) Send(data []byte) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.sendErr != nil {
		return o.sendErr
	}
	o.sent = append(o.sent, append([]byte(nil), data...))
	return nil
}

func (o *fakeOut) sentMessages() [][]byte {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([][]byte(nil), o.sent...)
}

// fakeIn is a MIDI input port whose Listen callback the test drives.
type fakeIn struct {
	name      string
	mu        sync.Mutex
	open      bool
	closes    int
	listenErr error
	onMsg     func([]byte, int32)
	stopped   int
}

func (i *fakeIn) Open() error {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.open = true
	return nil
}
func (i *fakeIn) Close() error {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.open = false
	i.closes++
	return nil
}
func (i *fakeIn) IsOpen() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.open
}
func (i *fakeIn) Number() int             { return 0 }
func (i *fakeIn) String() string          { return i.name }
func (i *fakeIn) Underlying() interface{} { return nil }
func (i *fakeIn) Listen(onMsg func([]byte, int32), _ drivers.ListenConfig) (func(), error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.listenErr != nil {
		return nil, i.listenErr
	}
	i.onMsg = onMsg
	return func() {
		i.mu.Lock()
		defer i.mu.Unlock()
		i.stopped++
	}, nil
}

func (i *fakeIn) emit(data ...byte) {
	i.mu.Lock()
	fn := i.onMsg
	i.mu.Unlock()
	if fn != nil {
		fn(data, 0)
	}
}

// testConfig returns a Config with the defaults LoadConfig would apply.
func testConfig() *Config {
	cfg := &Config{}
	cfg.MQTT.DiscoveryPrefix = "homeassistant"
	cfg.MIDI.LightOffMethod = "multi"
	cfg.MIDI.PitchBendMaxValue = 8191
	cfg.MIDI.ReconnectInterval = 5 * time.Second
	cfg.MIDI.PortScanInterval = 30 * time.Second
	cfg.MIDI.RelativeEncoders.StepSize = 1
	cfg.MIDI.RelativeEncoders.SendInterval = 20 * time.Millisecond
	cfg.MIDI.RelativeEncoders.IncrementValue = 1
	cfg.MIDI.RelativeEncoders.DecrementValue = 65
	cfg.Bridge.ID = "bridge"
	cfg.Bridge.Name = "Bridge"
	return cfg
}

// newTestHandler builds a MIDIHandler wired to a fake MQTT client, with no
// ALSA procfs, and with port enumeration replaced by the given functions.
func newTestHandler(t *testing.T, cfg *Config) (*MIDIHandler, *fakeMQTTClient) {
	t.Helper()

	logger := logrus.New()
	logger.SetOutput(io.Discard)

	missing := t.TempDir() + "/absent"
	oldPath := alsaSeqClientsPath
	oldIns, oldOuts := listInPorts, listOutPorts
	alsaSeqClientsPath = missing
	t.Cleanup(func() {
		alsaSeqClientsPath = oldPath
		listInPorts, listOutPorts = oldIns, oldOuts
	})
	listInPorts = func() ([]drivers.In, error) { return nil, nil }
	listOutPorts = func() ([]drivers.Out, error) { return nil, nil }

	fake := newFakeMQTTClient()
	mq := NewMQTTClient(cfg, logger, nil)
	mq.client = fake

	return NewMIDIHandler(cfg, logger, mq), fake
}

// addTestDevice registers a device with the handler without opening ports.
func addTestDevice(mh *MIDIHandler, id, name string) *MIDIDevice {
	dev := CreateMIDIDevice(id, name, mh.config)
	mh.mutex.Lock()
	mh.devices[id] = dev
	mh.mutex.Unlock()
	return dev
}

func newTestMQTT2Logger() *logrus.Logger {
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	return logger
}
