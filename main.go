package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/sirupsen/logrus"
)

// Application represents the main application
type Application struct {
	config      *Config
	logger      *logrus.Logger
	mqttClient  *MQTTClient
	midiHandler *MIDIHandler
	ctx         context.Context
	cancel      context.CancelFunc
	fatalChan   chan error
}

// version is set at build time with -ldflags "-X main.version=<tag>".
var version = "dev"

func main() {
	configPath := flag.String("config", "config.yaml", "path to the configuration file")
	showVersion := flag.Bool("version", false, "print the version and exit")
	prune := flag.Bool("prune-stale", false, "remove retained discovery of devices that no longer exist, then exit")
	dryRun := flag.Bool("dry-run", false, "with -prune-stale, list what would be removed without removing it")
	flag.Parse()

	if *showVersion {
		fmt.Println("ha-midi", version)
		return
	}

	configureLowMemoryDefaults()

	app := &Application{
		fatalChan: make(chan error, 1),
	}

	if err := app.initialize(*configPath); err != nil {
		logrus.WithError(err).Fatal("Failed to initialize application")
	}

	if *prune {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		if err := app.runPrune(ctx, *dryRun); err != nil {
			logrus.WithError(err).Fatal("Prune failed")
		}
		return
	}

	if err := app.run(); err != nil {
		logrus.WithError(err).Fatal("Application run failed")
	}
}

// configureLowMemoryDefaults keeps heap usage modest on low-RAM SBCs unless
// overridden explicitly via GOMEMLIMIT or GOGC.
func configureLowMemoryDefaults() {
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(64 << 20) // 64 MiB soft heap limit
	}
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(50)
	}
}

func (app *Application) initialize(configPath string) error {
	// Load configuration
	config, err := LoadConfig(configPath)
	if err != nil {
		return err
	}
	app.config = config

	// Setup logger
	app.logger = logrus.New()
	app.logger.SetLevel(parseLogLevel(config.Logging.Level))
	if config.Logging.Format == "json" {
		app.logger.SetFormatter(&logrus.JSONFormatter{})
	} else {
		app.logger.SetFormatter(&logrus.TextFormatter{
			FullTimestamp: true,
		})
	}

	app.logger.WithField("version", version).Info("Starting HA-MIDI Bridge")
	app.logger.WithFields(logrus.Fields{
		"mqtt_broker":      config.MQTT.Broker,
		"mqtt_port":        config.MQTT.Port,
		"mqtt_client_id":   config.MQTT.ClientID,
		"discovery_prefix": config.MQTT.DiscoveryPrefix,
	}).Info("Loaded configuration")

	// Create context for graceful shutdown
	app.ctx, app.cancel = context.WithCancel(context.Background())

	// Initialize MQTT client
	app.mqttClient = NewMQTTClient(config, app.logger, app.onMQTTMessage)

	// Initialize MIDI handler
	app.midiHandler = NewMIDIHandler(config, app.logger, app.mqttClient)
	app.midiHandler.SetOnFatal(func(err error) {
		select {
		case app.fatalChan <- err:
		default:
		}
	})
	app.mqttClient.SetOnConnect(app.midiHandler.OnMQTTReconnect)

	return nil
}

func (app *Application) run() error {
	// SIGINT or SIGTERM cancels ctx, which also interrupts a connection attempt
	// that is still waiting for the broker.
	ctx, stop := signal.NotifyContext(app.ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Connect to MQTT broker
	app.logger.Info("Connecting to MQTT broker...")
	if err := app.mqttClient.Connect(ctx); err != nil {
		if ctx.Err() != nil {
			app.logger.Info("Shutdown requested while connecting to MQTT broker")
			return nil
		}
		return err
	}
	defer app.mqttClient.Disconnect()

	// Start MIDI handling
	app.logger.Info("Starting MIDI device monitoring...")
	if err := app.midiHandler.Start(); err != nil {
		return err
	}
	defer app.midiHandler.Stop()

	app.logger.Info("HA-MIDI Bridge is running")
	if err := notifySystemd("READY=1"); err != nil {
		app.logger.WithError(err).Warn("Failed to notify systemd of readiness")
	}
	defer func() { _ = notifySystemd("STOPPING=1") }()

	go app.watchdogLoop(ctx)

	select {
	case <-ctx.Done():
		app.logger.Info("Received shutdown signal")
		return nil

	case err := <-app.fatalChan:
		app.logger.WithError(err).Error("Fatal MIDI/ALSA error, exiting for service restart")
		return err
	}
}

// watchdogLoop feeds the systemd watchdog while the MIDI discovery loop makes
// progress. When the loop deadlocks or blocks in a driver call the heartbeat
// stops and systemd restarts the service. It does nothing without WatchdogSec.
func (app *Application) watchdogLoop(ctx context.Context) {
	interval := systemdWatchdogInterval()
	if interval == 0 {
		return
	}

	// Discovery runs every ReconnectInterval; allow generous slack for a
	// slow scan or a 5 second MQTT timeout.
	maxAge := 3*app.config.MIDI.ReconnectInterval + 30*time.Second

	ticker := time.NewTicker(interval / 2)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !app.midiHandler.Healthy(maxAge) {
				app.logger.Error("MIDI discovery loop stalled, withholding watchdog heartbeat")
				continue
			}
			if err := notifySystemd("WATCHDOG=1"); err != nil {
				app.logger.WithError(err).Warn("Failed to send watchdog heartbeat")
			}
		}
	}
}

func (app *Application) onMQTTMessage(topic string, payload []byte) {
	// Hand the command to the worker goroutine so the paho router never blocks
	app.midiHandler.EnqueueMQTTMessage(topic, payload)
}

func parseLogLevel(level string) logrus.Level {
	switch strings.ToLower(level) {
	case "trace":
		return logrus.TraceLevel
	case "debug":
		return logrus.DebugLevel
	case "info":
		return logrus.InfoLevel
	case "warning", "warn":
		return logrus.WarnLevel
	case "error":
		return logrus.ErrorLevel
	case "fatal":
		return logrus.FatalLevel
	case "panic":
		return logrus.PanicLevel
	default:
		return logrus.InfoLevel
	}
}
