package main

import (
	"regexp"
	"strings"
)

// alsaPortSuffixRegex matches the "client:port" numbers RtMidi appends to an
// ALSA port name, for example " 20:1". The numbers change when a USB device
// re-enumerates, so they must not enter a device identifier.
var alsaPortSuffixRegex = regexp.MustCompile(`\s+\d+(:\d+)?$`)

// internalPortPrefixes names ALSA clients that are never control surfaces:
//   - "RtMidi ..." clients are the bridge's own ports. A port that RtMidi
//     opens with an empty name is called "port-0", and the output client's
//     port is readable, so it appears in the input list. Listening to it feeds
//     the bridge its own light commands.
//   - "Midi Through" is the kernel loopback.
//   - "System" holds the timer and announce ports.
var internalPortPrefixes = []string{"RtMidi ", "Midi Through", "System:"}

// stablePortName removes the trailing "client:port" numbers from an ALSA port
// name. "SINCO:SINCO SMC-Mixer-Master 20:0" becomes "SINCO:SINCO SMC-Mixer-Master".
func stablePortName(name string) string {
	return strings.TrimSpace(alsaPortSuffixRegex.ReplaceAllString(name, ""))
}

// cleanPortName returns the human-readable part of an ALSA port name, without
// the client numbers and without the "CLIENT:" prefix: the example above
// becomes "SINCO SMC-Mixer-Master".
func cleanPortName(name string) string {
	clean := stablePortName(name)
	if colon := strings.Index(clean, ":"); colon != -1 {
		clean = strings.TrimSpace(clean[colon+1:])
	}
	return clean
}

// isInternalPort reports whether name belongs to an ALSA client that must
// never become a Home Assistant device.
func isInternalPort(name string) bool {
	for _, prefix := range internalPortPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// portIgnored reports whether the bridge must skip the port. Internal ports
// are always skipped. A user pattern skips every port whose name contains it,
// compared without case.
func (c *Config) portIgnored(name string) bool {
	if isInternalPort(name) {
		return true
	}
	lower := strings.ToLower(name)
	for _, pattern := range c.MIDI.IgnorePorts {
		if pattern != "" && strings.Contains(lower, strings.ToLower(pattern)) {
			return true
		}
	}
	return false
}
