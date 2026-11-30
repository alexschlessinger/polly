package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
)

// UnixSocketAllowed reports whether the sandbox policy lets an in-process
// client dial socketPath, judged as the OS backends judge a sandboxed process:
// only a live Unix socket matching an effective AllowUnixSockets grant is
// permitted. It is the Unix-socket counterpart of NetworkAllowed and
// ReadAllowed for tools that connect in-process instead of through a wrapped
// command.
func UnixSocketAllowed(cfg Config, socketPath string) error {
	if socketPath == "" || !filepath.IsAbs(socketPath) {
		return fmt.Errorf("unix socket %q is blocked: path must be absolute", socketPath)
	}
	real, err := filepath.EvalSymlinks(filepath.Clean(socketPath))
	if err != nil {
		return fmt.Errorf("unix socket %q is blocked: %w", socketPath, err)
	}
	real = filepath.Clean(real)
	info, err := os.Lstat(real)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("unix socket %q is blocked: target is not a live Unix socket", socketPath)
	}
	for _, grant := range effectiveUnixSocketGrants(cfg) {
		if grant.path == real || os.SameFile(info, grant.info) {
			return nil
		}
	}
	return fmt.Errorf("unix socket %q is blocked: not granted by sandbox policy (add the rex preset or allowUnixSockets)", socketPath)
}
