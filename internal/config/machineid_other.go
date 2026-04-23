//go:build !windows

package config

import (
	"os"
	"strings"
)

// machineID returns a stable-per-host identifier on non-Windows (for dev).
func machineID() string {
	for _, p := range []string{"/etc/machine-id", "/var/lib/dbus/machine-id"} {
		if b, err := os.ReadFile(p); err == nil {
			s := strings.TrimSpace(string(b))
			if s != "" {
				return s
			}
		}
	}
	host, _ := os.Hostname()
	if host == "" {
		host = "cc-bridge-fallback-machine-id"
	}
	return host
}
