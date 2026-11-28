# HA-MIDI Bridge

Bridge MIDI devices to Home Assistant over MQTT. Hardened for long uptime on
small Linux boards such as the Raspberry Pi and NanoPi.

## Screenshots

### MIDI Pitch Bend Controls

![MIDI Pitch Bend Controls](images/ha-midi-pitch-bend-controls.png)

### MIDI Note Detection

![MIDI Note Detection](images/ha-midi-note-detection.png)

## Features

- Detects USB MIDI devices and registers each as a Home Assistant device through MQTT Discovery.
- Creates entities on first use. Control changes and pitch bend become `number` entities, notes become `binary_sensor` and `light` entities.
- Sends commands from Home Assistant back to the device, for example button lights and control positions.
- Converts pitch bend to a 0-100% value.
- Supports relative encoders and per-device overrides.
- Reconnects to the MQTT broker and re-registers devices after a broker restart.

## Supported MIDI messages

| MIDI type | Home Assistant entity | Range |
|-----------|----------------------|--------|
| Note On/Off | Binary sensor and light | On/Off |
| Control Change | Number | 0-127 |
| Program Change | Number | 0-127 |
| Pitch Bend | Number | 0-100% |

## Prerequisites

- Home Assistant with an MQTT broker and the MQTT integration.
- One or more USB MIDI devices.
- Linux with ALSA (`libasound2`), or macOS or Windows.

## Installation

### Release binaries

Each [release](https://github.com/seler/ha-midi/releases) carries Linux, macOS and Windows binaries and a `checksums.txt`.

| Architecture | File | Typical hardware |
|---|---|---|
| amd64 | `ha-midi_linux_amd64` | PCs, servers |
| arm64 | `ha-midi_linux_arm64` | Raspberry Pi 3/4/5 (64-bit OS), NanoPi NEO/R series |
| armv7 | `ha-midi_linux_armv7` | Raspberry Pi 2/3 (32-bit OS), NanoPi Duo2, other Armbian boards |
| macOS Intel | `ha-midi_darwin_amd64` | Intel Macs |
| macOS Apple Silicon | `ha-midi_darwin_arm64` | M1 and later Macs |
| Windows | `ha-midi_windows_amd64.exe` | 64-bit Windows |

The Linux amd64 binary is built on Ubuntu 22.04 and needs glibc 2.35 or later. The arm64 and armv7 binaries are built on Debian 11 and need glibc 2.31 or later. The Linux binaries link dynamically against `libasound2`.

The installer script picks the binary for the machine, verifies its SHA-256 checksum and installs it to `/usr/local/bin/ha-midi`. It replaces the existing binary only after the checksum matches:

```bash
curl -fL -o install.sh https://raw.githubusercontent.com/seler/ha-midi/master/raspberry-pi-install.sh
bash install.sh
```

### systemd service

1. Create the service user and directories:

   ```bash
   sudo apt-get install -y libasound2
   sudo useradd -r -s /bin/false -G audio midi
   sudo mkdir -p /etc/ha-midi
   ```

2. Download the configuration and the unit file:

   ```bash
   sudo curl -fL -o /etc/ha-midi/config.yaml \
     https://raw.githubusercontent.com/seler/ha-midi/master/config.example.yaml
   sudo curl -fL -o /etc/systemd/system/ha-midi.service \
     https://raw.githubusercontent.com/seler/ha-midi/master/ha-midi.service
   ```

3. Set the MQTT broker, user and password in `/etc/ha-midi/config.yaml`, then restrict the file. The unit runs the service as user `midi` with group `audio`. A file owned by another group is unreadable to the service and it exits with `open config.yaml: permission denied`.

   ```bash
   sudo chgrp audio /etc/ha-midi/config.yaml
   sudo chmod 640 /etc/ha-midi/config.yaml
   ```

4. Start the service:

   ```bash
   sudo systemctl daemon-reload
   sudo systemctl enable --now ha-midi
   ```

The service reads `config.yaml` from its working directory, `/etc/ha-midi`. Pass `-config <path>` to read another file, and `-version` to print the version.

The unit uses `Type=notify` and `WatchdogSec=60`. The bridge reports readiness after the MQTT connection succeeds and feeds the watchdog only while device discovery makes progress. Replace an older `ha-midi.service` with the one in this repository to enable this.

## Upgrading from seler/ha-midi 1.x

This version changes the Home Assistant entities and the service unit. Read this before you replace the binary.

1. Device identifiers no longer contain the ALSA client and port numbers. A mixer on port `16:1` keeps the identifier `sinco_smc_mixer_master` after the USB device re-enumerates. Earlier versions created a new device each time.
2. The bridge creates one device per physical port. It no longer lists its own `RtMidi` ports, so the `port-0` devices from earlier versions are obsolete.
3. Add `midi.ignore_ports` for any port that duplicates a control, such as the Private port of the M-VAVE SMC-Mixer.
4. Replace the binary and `ha-midi.service` together. The new unit uses `Type=notify` and `TimeoutStartSec=infinity`. It waits for `READY=1`, which only this version sends, so the old binary leaves the service in the starting state.
5. Run `ha-midi -prune-stale -dry-run`, check the list, then run `ha-midi -prune-stale` to remove the retained discovery messages of the old devices. Restart the service afterwards.

The `midi.light_off_method` example value is now `velocity_zero`, which the M-VAVE SMC-Mixer requires.

### Windows

```powershell
# 1. Create directory
New-Item -ItemType Directory -Path "C:\ha-midi" -Force

# 2. Download the Windows executable directly
Invoke-WebRequest -Uri "https://github.com/seler/ha-midi/releases/latest/download/ha-midi_windows_amd64.exe" `
  -OutFile "C:\ha-midi\ha-midi.exe"

# 3. Download config example
Invoke-WebRequest -Uri "https://raw.githubusercontent.com/seler/ha-midi/master/config.example.yaml" `
  -OutFile "C:\ha-midi\config.yaml"

# 4. Edit config.yaml with your MQTT settings

# 5. Run as administrator (for MIDI device access)
C:\ha-midi\ha-midi.exe -config C:\ha-midi\config.yaml

# Optional: Create Windows service using NSSM (https://nssm.cc/)
nssm install ha-midi "C:\ha-midi\ha-midi.exe" -config C:\ha-midi\config.yaml
nssm start ha-midi
```

### macOS

```bash
# 1. Download binary directly
# Intel Mac:
sudo curl -L https://github.com/seler/ha-midi/releases/latest/download/ha-midi_darwin_amd64 \
  -o /usr/local/bin/ha-midi
# Apple Silicon (M1 and later):
# sudo curl -L https://github.com/seler/ha-midi/releases/latest/download/ha-midi_darwin_arm64 \
#   -o /usr/local/bin/ha-midi

sudo chmod +x /usr/local/bin/ha-midi

# 2. Create config directory
mkdir -p ~/.ha-midi

# 3. Download config
curl -o ~/.ha-midi/config.yaml \
  https://raw.githubusercontent.com/seler/ha-midi/master/config.example.yaml

# 4. Edit config
nano ~/.ha-midi/config.yaml

# 5. Run
ha-midi -config ~/.ha-midi/config.yaml

# Optional: Create LaunchAgent for auto-start.
# launchd does not expand "~", so replace YOUR_USER with your user name.
cat > ~/Library/LaunchAgents/com.ha-midi.plist <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>com.ha-midi</string>
    <key>ProgramArguments</key>
    <array>
        <string>/usr/local/bin/ha-midi</string>
        <string>-config</string>
        <string>/Users/YOUR_USER/.ha-midi/config.yaml</string>
    </array>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <true/>
</dict>
</plist>
EOF

launchctl load ~/Library/LaunchAgents/com.ha-midi.plist
```

## Configuration

`config.example.yaml` documents every key. The keys that affect reliability:

| Key | Default | Effect |
|---|---|---|
| `mqtt.tls` | `false` | Connects with TLS (`ssl://`) and verifies the broker certificate against the system certificate pool. Use port 8883. |
| `mqtt.retain_state` | `true` | Publishes control state topics with the retain flag. Set `false` to stop Home Assistant replaying old control positions to automations that subscribe after the bridge. |
| `midi.reconnect_interval` | `5s` | Interval between checks for added or removed MIDI devices. On Linux each check reads `/proc/asound/seq/clients`. |
| `midi.port_scan_interval` | `30s` | Interval between full port enumerations where `/proc/asound/seq/clients` is unavailable. |
| `midi.ignore_ports` | none | Skips ports whose name contains any listed string, without regard to case. |
| `midi.chord_sensors` | `false` | Publishes a chord sensor per channel. |
| `midi.light_off_method` | `multi` | How button lights switch off. Per-device override under `midi.devices`. |

## Long-running behaviour

### ALSA sequencer clients

Every port enumeration and every opened port creates an ALSA sequencer client. The RtMidi driver frees a client only when closing its port succeeds, and keeps a reference to every port it opens. The kernel allows 192 clients, after which opening `/dev/snd/seq` fails with `Cannot allocate memory`. The original bridge enumerated ports on every poll and opened an output port for each command, and the service crashed with that error.

This version reduces client creation and recovers from exhaustion:

1. The bridge lists ports only when `/proc/asound/seq/clients` shows a change in external clients or ports. Its own `RtMidi` clients and the `System` client are ignored.
2. Output senders are opened once per port and reused for every command. A failed send closes the sender, and the next command reopens it.
3. A failed enumeration keeps the previous port list. Devices stay connected.
4. The bridge exits with an error when enumeration reports ALSA exhaustion, or when `/proc/asound/seq/clients` shows 90% of the client limit in use. The service restarts after `RestartSec=5` and starts with an empty client table.

### Memory

`main.go` sets a 64 MiB soft memory limit and `GOGC=50` unless `GOMEMLIMIT` or `GOGC` is set. `ha-midi.service` sets `GOMEMLIMIT=64MiB` and `MemoryMax=128M`.

### MQTT and Home Assistant recovery

| Failure | Behaviour |
|---|---|
| Broker unreachable at start | The client retries every 5 seconds. `SIGTERM` cancels the wait. |
| Broker connection lost | The client reconnects with a 5 second retry and a 30 second maximum back-off. A 10 second write timeout stops a half-open connection blocking writers. |
| Reconnection | The bridge publishes `ha-midi/<bridge id>/status` as `online`, subscribes to command topics again, and republishes device availability and discovery. |
| Bridge crashes or loses power | The broker publishes the MQTT last will, `offline` on `ha-midi/<bridge id>/status`. Every entity lists this topic and its device topic in `availability` with `availability_mode: all`, so Home Assistant marks the entities unavailable. |
| Home Assistant restarts | The bridge subscribes to `<discovery prefix>/status` and republishes discovery on `online`. |
| Stalled broker | Every publish and subscribe has a 5 second timeout. |

Commands from Home Assistant go into a queue of 256 entries that one worker goroutine drains in arrival order. The paho message router never blocks on a publish. A full queue drops new commands and logs a warning.

Command topics create entities on demand only for canonical IDs within MIDI ranges (`button_light_<key>_<channel>`, `cc_<controller>_<channel>`, `pc_<channel>`, `pb_<channel>`). Other topics are rejected, so a client on the broker cannot make the bridge create unbounded entities.

### Process supervision

- `systemd` restarts the service when the discovery loop stalls for longer than three scan intervals plus 30 seconds.
- A panic in a MIDI callback, MQTT handler, reconnect handler or encoder timer is recovered and logged with a stack trace. The bridge keeps running.
- Hot-path messages (commands, MIDI sends, port matching) log at debug level. The fallback to the first output port logs a warning once per device.

### Concurrency

MIDI callbacks, MQTT command handlers, relative-encoder timers and reconnect handlers run on separate goroutines. Each `MIDIDevice` holds a mutex that serialises access to its entities and state. The test suite runs under the race detector.

## Devices and entities

The bridge creates one Home Assistant device for each MIDI input port it listens to. It creates entities for a control on its first event, so a device lists only the controls that have been used.

| Control | Entity | State topic |
|---|---|---|
| Fader (pitch bend) | `number`, 0-100% | `ha-midi/<bridge>/<device>/pb_<channel>/state` |
| Knob (control change) | `number`, 0-127 | `.../cc_<controller>_<channel>/state` |
| Relative dial | `sensor`, steps since the last report | `.../cc_<controller>_<channel>/state` |
| Key | `binary_sensor`, ON or OFF | `.../button_state_<key>_<channel>/state` |
| Key light | `light` | `.../button_light_<key>_<channel>/state`, commands on `.../set` |
| Program change | `number` | `.../pc_<channel>/state` |

Key and light entities are disabled by default in Home Assistant. The topics carry the data whether or not an entity is enabled, so an automation can trigger on the topic directly.

### One device per physical port

Three rules keep the device list short and stable:

1. **Stable identifiers.** The device identifier comes from the port name without the ALSA client and port numbers. `SINCO:SINCO SMC-Mixer-Master 16:1` and `... 20:0` give the same device, `sinco_smc_mixer_master`. Earlier versions kept the numbers, so every USB re-enumeration created a new device.
2. **No internal ports.** The bridge skips its own `RtMidi` clients, `Midi Through` and `System`. Each output the bridge opens has a readable port named `port-0`. It appears in the input list, so earlier versions registered it as a device named `port-0` and listened to the bridge's own light commands. Each re-enumeration added more.
3. **Ports the user excludes.** `midi.ignore_ports` skips ports by name. A device that exposes two ports with the same controls, such as the SMC-Mixer Master and Private ports, needs one of them excluded, or it reports every control twice.

The optional `midi.chord_sensors` setting adds a `chord` sensor per channel. It repeats the held notes of the key entities, so it is off by default.

### Removing devices left by earlier versions

Retained discovery messages keep stale devices in Home Assistant. The service can keep running while the command works: it uses its own MQTT client ID and sets no last will.

```bash
ha-midi -prune-stale -dry-run   # list stale devices
ha-midi -prune-stale            # remove them
```

It keeps the devices of the ports that are present now and removes every other device whose identifier starts with the bridge ID followed by `_`, together with their retained state and availability topics. Entities from other integrations and other bridge IDs are untouched. A second bridge whose ID begins with this bridge's ID and an underscore, for example `ha-midi-bridge_2`, would match. Give bridges IDs that do not share that form.

Run the command from the directory that holds `config.yaml`, or pass `-config`. Restart the service afterwards so it republishes the devices that remain.

## Home Assistant automation

Entity identifiers include the device name and the note, controller or channel. Open the device page in Home Assistant to find them. Example:

```yaml
automation:
  - alias: "MIDI button toggles light"
    trigger:
      - platform: state
        entity_id: binary_sensor.your_device_note_060_channel_00_state
        to: "on"
    action:
      - service: light.toggle
        target:
          entity_id: light.living_room
```

## Troubleshooting

```bash
sudo journalctl -u ha-midi -f
ha-midi --version
cat /proc/asound/seq/clients
```

On macOS, show the log with `log show --predicate 'process == "ha-midi"' --last 1h`. On Windows, run `ha-midi.exe -config C:\ha-midi\config.yaml` from a console window to see the log output.

The first lines of `/proc/asound/seq/clients` show `cur`, `peak` and `max` client counts. A `cur` count that climbs while the bridge idles indicates leaked clients.

To log every MIDI message, set `midi.debug_mode: true` in `config.yaml`, or `debug_mode: true` for one device under `midi.devices`.

## Development

Build and test require Go 1.27 or later and a C compiler. On Linux, the ALSA headers are also required (`libasound2-dev` on Debian and Ubuntu):

```bash
go vet ./...
go test -race -count=1 ./...
go build -ldflags="-s -w -X main.version=dev" -o ha-midi .
```

The tests replace MIDI port enumeration, the MQTT client and `/proc/asound/seq/clients` with fakes. They need no hardware, broker or ALSA device.

## Continuous integration

| Workflow | Trigger | Action |
|---|---|---|
| `.github/workflows/ci.yml` | Push to `master`, pull requests, manual | Checks `gofmt` and `go.mod`, runs `go vet`, `staticcheck` and `go test -race`, builds on Linux, macOS and Windows, lints the workflows with actionlint and the installer with shellcheck. `govulncheck` is informational. |
| `.github/workflows/release.yml` | Tag `v*`, manual | Builds the Linux, macOS and Windows binaries and, for a tag, attaches them with `checksums.txt` to a GitHub release. A manual run builds the binaries and uploads them as workflow artifacts. |

## Licence

See `LICENSE`. Original work by [seler](https://github.com/seler/ha-midi).
