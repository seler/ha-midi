package main

import (
	"net"
	"os"
	"strconv"
	"time"
)

// notifySystemd sends a state string such as "READY=1" or "WATCHDOG=1" to the
// socket named by $NOTIFY_SOCKET. It does nothing, and returns nil, when the
// process does not run under a systemd unit with Type=notify or WatchdogSec.
func notifySystemd(state string) error {
	addr := os.Getenv("NOTIFY_SOCKET")
	if addr == "" {
		return nil
	}
	if addr[0] == '@' { // abstract socket
		addr = "\x00" + addr[1:]
	}

	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: addr, Net: "unixgram"})
	if err != nil {
		return err
	}
	defer conn.Close()

	_, err = conn.Write([]byte(state))
	return err
}

// systemdWatchdogInterval returns the unit's WatchdogSec value, read from
// $WATCHDOG_USEC. It returns zero when no watchdog is configured.
func systemdWatchdogInterval() time.Duration {
	usec, err := strconv.ParseInt(os.Getenv("WATCHDOG_USEC"), 10, 64)
	if err != nil || usec <= 0 {
		return 0
	}
	return time.Duration(usec) * time.Microsecond
}
