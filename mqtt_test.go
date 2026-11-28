package main

import (
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"
)

func newTestMQTT(t *testing.T, cfg *Config) (*MQTTClient, *fakeMQTTClient) {
	t.Helper()
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	fake := newFakeMQTTClient()
	mq := NewMQTTClient(cfg, logger, nil)
	mq.client = fake
	return mq, fake
}

func TestPublishNotConnected(t *testing.T) {
	cfg := testConfig()
	mq, fake := newTestMQTT(t, cfg)
	fake.setConnected(false)

	if err := mq.Publish("t", []byte("x"), false); err == nil {
		t.Fatal("expected error while disconnected")
	}
	if len(fake.messages()) != 0 {
		t.Fatal("nothing must be published while disconnected")
	}

	nilClient := NewMQTTClient(cfg, logrus.New(), nil)
	if nilClient.IsConnected() {
		t.Fatal("client without a connection must not report connected")
	}
	if err := nilClient.Publish("t", nil, false); err == nil {
		t.Fatal("expected error with nil client")
	}
}

func TestPublishTimeoutAndError(t *testing.T) {
	mq, fake := newTestMQTT(t, testConfig())

	fake.publishHang = true
	err := mq.Publish("t", []byte("x"), false)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout error, got %v", err)
	}

	fake.publishHang = false
	fake.publishErr = errors.New("broker said no")
	err = mq.Publish("t", []byte("x"), false)
	if err == nil || !strings.Contains(err.Error(), "broker said no") {
		t.Fatalf("expected broker error, got %v", err)
	}
}

func TestPublishStateRetainFlag(t *testing.T) {
	for _, tc := range []struct {
		yaml   string
		retain bool
	}{
		{"mqtt:\n  broker: x\n", true},
		{"mqtt:\n  retain_state: false\n", false},
	} {
		cfg := loadConfigString(t, tc.yaml)
		cfg.Bridge.ID = "bridge"
		mq, fake := newTestMQTT(t, cfg)
		dev := CreateMIDIDevice("d", "Dev", cfg)
		dev.AddNumberEntity("cc_001_00", "CC", 0, 127, cfg)

		if err := mq.PublishState(dev, "cc_001_00", 42); err != nil {
			t.Fatal(err)
		}
		msg, ok := fake.last("ha-midi/bridge/d/cc_001_00/state")
		if !ok {
			t.Fatal("state not published")
		}
		if msg.retained != tc.retain || msg.payload != "42" {
			t.Errorf("got retained=%v payload=%q, want retained=%v payload=42", msg.retained, msg.payload, tc.retain)
		}
	}
}

func TestPublishStatePayloadFormats(t *testing.T) {
	cfg := testConfig()
	mq, fake := newTestMQTT(t, cfg)
	dev := CreateMIDIDevice("d", "Dev", cfg)
	dev.AddBinarySensorEntity("bs", "BS", cfg)
	dev.AddNumberEntity("nu", "NU", 0, 127, cfg)

	cases := []struct {
		entity string
		state  interface{}
		want   string
	}{
		{"bs", true, "ON"},
		{"bs", false, "OFF"},
		{"nu", 7, "7"},
		{"nu", 1.5, "1.50"},
		{"nu", "text", "text"},
		{"nu", int64(9), "9"},
	}
	for _, c := range cases {
		if err := mq.PublishState(dev, c.entity, c.state); err != nil {
			t.Fatal(err)
		}
		msg, _ := fake.last(dev.Entities[c.entity].StateTopic)
		if msg.payload != c.want {
			t.Errorf("state %v -> %q, want %q", c.state, msg.payload, c.want)
		}
	}

	if err := mq.PublishState(dev, "missing", 1); err == nil {
		t.Error("expected error for unknown entity")
	}
}

func TestSubscribe(t *testing.T) {
	cfg := testConfig()
	mq, fake := newTestMQTT(t, cfg)
	dev := CreateMIDIDevice("dev", "Dev", cfg)

	if err := mq.Subscribe(dev); err != nil {
		t.Fatal(err)
	}
	if len(fake.subscribed) != 1 || fake.subscribed[0] != "ha-midi/bridge/dev/+/set" {
		t.Fatalf("unexpected subscriptions %v", fake.subscribed)
	}

	fake.subscribeOK = false
	if err := mq.Subscribe(dev); err == nil {
		t.Fatal("expected subscribe error")
	}
}

func TestAvailabilityAndDiscovery(t *testing.T) {
	cfg := testConfig()
	mq, fake := newTestMQTT(t, cfg)
	dev := CreateMIDIDevice("dev", "Dev", cfg)
	dev.AddNumberEntity("cc_001_00", "CC", 0, 127, cfg)

	if err := mq.SetDeviceOnline(dev); err != nil {
		t.Fatal(err)
	}
	msg, _ := fake.last(dev.AvailabilityTopic)
	if msg.payload != "online" || !msg.retained {
		t.Errorf("online message wrong: %+v", msg)
	}
	if err := mq.SetDeviceOffline(dev); err != nil {
		t.Fatal(err)
	}
	if msg, _ = fake.last(dev.AvailabilityTopic); msg.payload != "offline" {
		t.Errorf("offline message wrong: %+v", msg)
	}

	if err := mq.PublishDiscovery(dev); err != nil {
		t.Fatal(err)
	}
	topic := "homeassistant/number/bridge_dev_cc_001_00/config"
	if msg, ok := fake.last(topic); !ok || !msg.retained || msg.payload == "" {
		t.Errorf("discovery not published retained: %+v ok=%v", msg, ok)
	}

	if err := mq.RemoveDiscovery(dev); err != nil {
		t.Fatal(err)
	}
	if msg, _ := fake.last(topic); msg.payload != "" || !msg.retained {
		t.Errorf("discovery removal must publish an empty retained payload: %+v", msg)
	}
}
