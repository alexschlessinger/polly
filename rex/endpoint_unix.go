//go:build unix && !darwin && !linux

package rex

import (
	"path/filepath"
	"runtime"
	"strings"
)

func defaultEndpointCandidates(getenv func(string) string) []string {
	var out []string
	if runtimeDir := strings.TrimSpace(getenv("XDG_RUNTIME_DIR")); runtimeDir != "" && filepath.IsAbs(runtimeDir) {
		out = append(out, filepath.Join(filepath.Clean(runtimeDir), "rex", "server.sock"))
	}
	if stateHome := strings.TrimSpace(getenv("XDG_STATE_HOME")); stateHome != "" && filepath.IsAbs(stateHome) {
		out = append(out, filepath.Join(filepath.Clean(stateHome), "rex", "run", "server.sock"))
	} else if home := strings.TrimSpace(getenv("HOME")); home != "" && filepath.IsAbs(home) {
		out = append(out, filepath.Join(filepath.Clean(home), ".local", "state", "rex", "run", "server.sock"))
	}
	out = append(out, "/run/rex/server.sock")
	return out
}

func defaultClientPlatform() string {
	if runtime.GOOS == "freebsd" {
		return "freebsd"
	}
	return "other"
}
