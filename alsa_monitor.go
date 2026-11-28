package main

import (
	"bufio"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
)

// alsaSeqClientsPath is a variable so tests can point it at a fixture.
var alsaSeqClientsPath = "/proc/asound/seq/clients"

// readALSAClientsFingerprint returns a canonical fingerprint of external ALSA
// sequencer clients and ports by reading procfs without opening /dev/snd/seq.
// On non-Linux systems or when ALSA procfs is unavailable, ok is false.
func readALSAClientsFingerprint() (string, bool) {
	f, err := os.Open(alsaSeqClientsPath)
	if err != nil {
		return "", false
	}
	defer f.Close()

	return parseALSASeqClients(f), true
}

// parseALSASeqClients extracts a deterministic fingerprint of external MIDI
// clients and ports from /proc/asound/seq/clients, ignoring System and RtMidi
// clients created by this process so our own handles do not trigger rescans.
func parseALSASeqClients(r io.Reader) string {
	scanner := bufio.NewScanner(r)
	var entries []string
	var currentClient string
	ignoreClient := false

	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "Client ") && strings.Contains(line, " : ") {
			name := extractQuoted(line)
			if name == "" || name == "System" || strings.HasPrefix(name, "RtMidi ") {
				currentClient = ""
				ignoreClient = true
				continue
			}
			currentClient = name
			ignoreClient = false
			entries = append(entries, "C:"+currentClient)
			continue
		}

		if !ignoreClient && currentClient != "" && strings.HasPrefix(line, "  Port ") && strings.Contains(line, " : ") {
			portName := extractQuoted(line)
			entries = append(entries, "P:"+currentClient+":"+portName)
		}
	}

	sort.Strings(entries)
	return strings.Join(entries, "\n")
}

func extractQuoted(s string) string {
	start := strings.IndexByte(s, '"')
	if start == -1 {
		return ""
	}
	rest := s[start+1:]
	end := strings.IndexByte(rest, '"')
	if end == -1 {
		return ""
	}
	return rest[:end]
}

// alsaClientLimitPercent is the share of the kernel's sequencer client limit
// at which the process exits so systemd restarts it with a clean client table.
const alsaClientLimitPercent = 90

// readALSAClientUsage returns the current and maximum ALSA sequencer client
// counts from /proc/asound/seq/clients. ok is false when procfs is unavailable
// or the header cannot be parsed.
func readALSAClientUsage() (cur, max int, ok bool) {
	f, err := os.Open(alsaSeqClientsPath)
	if err != nil {
		return 0, 0, false
	}
	defer f.Close()

	return parseALSAClientUsage(f)
}

// parseALSAClientUsage reads the "cur  clients" and "max  clients" header lines.
func parseALSAClientUsage(r io.Reader) (cur, max int, ok bool) {
	scanner := bufio.NewScanner(r)
	var haveCur, haveMax bool

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		name, value, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		fields := strings.Fields(name)
		if len(fields) != 2 || fields[1] != "clients" {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil {
			continue
		}
		switch fields[0] {
		case "cur":
			cur, haveCur = n, true
		case "max":
			max, haveMax = n, true
		}
		if haveCur && haveMax {
			break
		}
	}

	return cur, max, haveCur && haveMax && max > 0
}

// alsaClientsNearLimit reports whether cur has reached alsaClientLimitPercent
// of max.
func alsaClientsNearLimit(cur, max int) bool {
	return max > 0 && cur*100 >= max*alsaClientLimitPercent
}
