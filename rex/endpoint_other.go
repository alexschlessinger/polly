//go:build !unix

package rex

import "runtime"

func defaultEndpointCandidates(func(string) string) []string {
	return nil
}

func defaultClientPlatform() string {
	if runtime.GOOS == "windows" {
		return "windows"
	}
	return "other"
}
