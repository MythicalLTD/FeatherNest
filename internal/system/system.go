// Package system holds build metadata and host information.
package system

import (
	"os"
	"runtime"
)

// Version is set at build time with -ldflags "-X .../system.Version=...".
var Version = "develop"

// Info describes the host the agent runs on.
func Info() map[string]any {
	host, _ := os.Hostname()
	return map[string]any{
		"hostname": host,
		"os":       runtime.GOOS,
		"arch":     runtime.GOARCH,
		"cpus":     runtime.NumCPU(),
		"go":       runtime.Version(),
	}
}
