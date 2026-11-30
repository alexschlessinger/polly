//go:build darwin

package rex

import (
	"path/filepath"
	"strings"
)

func defaultEndpointCandidates(getenv func(string) string) []string {
	home := strings.TrimSpace(getenv("HOME"))
	if home == "" || !filepath.IsAbs(home) {
		return nil
	}
	return []string{
		filepath.Join(filepath.Clean(home), "Library", "Application Support", "rex", "server.sock"),
	}
}

func defaultClientPlatform() string {
	return "macos"
}
