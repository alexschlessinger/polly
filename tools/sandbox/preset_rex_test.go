package sandbox

import (
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestRexPresetValidationAndOptIn(t *testing.T) {
	if err := ValidatePreset("rex"); err != nil {
		t.Fatalf("ValidatePreset(rex): %v", err)
	}
	if err := ValidatePreset("workspace+git+net+rex"); err != nil {
		t.Fatalf("ValidatePreset(workspace+git+net+rex): %v", err)
	}

	def, err := parsePresetAtAbsoluteRoot(DefaultPresetSpec, t.TempDir())
	if err != nil {
		t.Fatalf("parsePresetAtAbsoluteRoot(default): %v", err)
	}
	for _, env := range []string{"REX_SESSION", "REX_BLOCK", "REX_RUNTIME_DIR"} {
		if slices.Contains(def.PassEnv, env) {
			t.Fatalf("default preset must not pass %s", env)
		}
	}
	if len(def.AllowUnixSockets) != 0 {
		t.Fatalf("default preset must not grant Unix sockets: %v", def.AllowUnixSockets)
	}
}

func TestRexPresetResolvesLiveSocketAndIgnoresRegularFile(t *testing.T) {
	// Keep the socket path short for macOS/Linux sun_path limits.
	dir, err := os.MkdirTemp("/tmp", "polly-rex-sock-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	// A regular file named server.sock must NOT be granted as a Unix socket.
	fakeFile := filepath.Join(dir, "server.sock")
	if err := os.WriteFile(fakeFile, []byte("not a socket"), 0600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	t.Setenv("REX_SERVER", "")
	t.Setenv("REX_RUNTIME_DIR", dir)
	t.Setenv("HOME", dir)
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("XDG_STATE_HOME", dir)

	cfg, err := ParsePreset("rex")
	if err != nil {
		t.Fatalf("ParsePreset(rex) with regular file: %v", err)
	}
	for _, wantEnv := range []string{"REX_SESSION", "REX_BLOCK", "REX_RUNTIME_DIR"} {
		if !slices.Contains(cfg.PassEnv, wantEnv) {
			t.Fatalf("PassEnv missing %q: %v", wantEnv, cfg.PassEnv)
		}
	}
	if slices.Contains(cfg.AllowUnixSockets, fakeFile) {
		t.Fatalf("regular file must not be granted in AllowUnixSockets: %v", cfg.AllowUnixSockets)
	}

	// Replace with an actual live Unix socket.
	if err := os.Remove(fakeFile); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	ln, err := net.Listen("unix", fakeFile)
	if err != nil {
		t.Fatalf("net.Listen unix: %v", err)
	}
	defer ln.Close()

	realSock, err := filepath.EvalSymlinks(fakeFile)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}

	cfg, err = ParsePreset("rex")
	if err != nil {
		t.Fatalf("ParsePreset(rex) with live socket: %v", err)
	}
	if !slices.Contains(cfg.AllowUnixSockets, realSock) {
		t.Fatalf("AllowUnixSockets = %v, want %q", cfg.AllowUnixSockets, realSock)
	}

	// Also verify unix:// URI form in REX_SERVER (including percent-encoded spaces).
	spaceDir := filepath.Join(dir, "App Support")
	if err := os.MkdirAll(spaceDir, 0700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	uriSock := filepath.Join(spaceDir, "s.sock")
	ln2, err := net.Listen("unix", uriSock)
	if err != nil {
		t.Fatalf("net.Listen uriSock: %v", err)
	}
	defer ln2.Close()
	realURISock, err := filepath.EvalSymlinks(uriSock)
	if err != nil {
		t.Fatalf("EvalSymlinks uriSock: %v", err)
	}

	t.Setenv("REX_SERVER", (&url.URL{Scheme: "unix", Path: uriSock}).String())
	cfgURI, err := ParsePreset("rex")
	if err != nil {
		t.Fatalf("ParsePreset(rex) with REX_SERVER unix://: %v", err)
	}
	if !slices.Contains(cfgURI.AllowUnixSockets, realURISock) {
		t.Fatalf("AllowUnixSockets = %v, want %q", cfgURI.AllowUnixSockets, realURISock)
	}

	// Child restriction must not allow escalating to rex if parent did not grant it.
	parent, err := ParsePreset("base")
	if err != nil {
		t.Fatalf("ParsePreset(base): %v", err)
	}
	restricted, err := RestrictPreset(parent, cfgURI)
	if err != nil {
		t.Fatalf("RestrictPreset: %v", err)
	}
	if len(restricted.AllowUnixSockets) != 0 || slices.Contains(restricted.PassEnv, "REX_SESSION") {
		t.Fatalf("child rex preset escalated past parent: sockets=%v passEnv=%v", restricted.AllowUnixSockets, restricted.PassEnv)
	}
}

func TestUnixSocketAllowed(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "polly-unix-policy-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	grantedSock := filepath.Join(dir, "granted.sock")
	otherSock := filepath.Join(dir, "other.sock")
	ln1, err := net.Listen("unix", grantedSock)
	if err != nil {
		t.Fatalf("listen granted: %v", err)
	}
	defer ln1.Close()
	ln2, err := net.Listen("unix", otherSock)
	if err != nil {
		t.Fatalf("listen other: %v", err)
	}
	defer ln2.Close()

	linkToGranted := filepath.Join(dir, "link.sock")
	if err := os.Symlink(grantedSock, linkToGranted); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	regFile := filepath.Join(dir, "regular.sock")
	if err := os.WriteFile(regFile, []byte("nope"), 0600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	// Empty policy denies every Unix socket.
	if err := UnixSocketAllowed(Config{}, grantedSock); err == nil {
		t.Fatalf("empty config unexpectedly allowed %q", grantedSock)
	}

	cfg, err := PrepareConfig(Config{AllowUnixSockets: []string{grantedSock}})
	if err != nil {
		t.Fatalf("PrepareConfig: %v", err)
	}

	if err := UnixSocketAllowed(cfg, grantedSock); err != nil {
		t.Fatalf("granted socket denied: %v", err)
	}
	if err := UnixSocketAllowed(cfg, linkToGranted); err != nil {
		t.Fatalf("symlink to granted socket denied: %v", err)
	}
	if err := UnixSocketAllowed(cfg, otherSock); err == nil {
		t.Fatalf("ungranted socket %q unexpectedly allowed", otherSock)
	}
	if err := UnixSocketAllowed(cfg, regFile); err == nil {
		t.Fatalf("regular file %q unexpectedly allowed", regFile)
	}
	if err := UnixSocketAllowed(cfg, "relative.sock"); err == nil {
		t.Fatalf("relative path unexpectedly allowed")
	}

	// Replacing a granted path with a regular file must fail closed.
	_ = ln1.Close()
	_ = os.Remove(grantedSock)
	if err := os.WriteFile(grantedSock, []byte("replaced"), 0600); err != nil {
		t.Fatalf("replace with file: %v", err)
	}
	if err := UnixSocketAllowed(cfg, grantedSock); err == nil {
		t.Fatalf("replaced regular file at granted path unexpectedly allowed")
	}

	// Restricting against a parent without the grant revokes it.
	restricted, err := RestrictPreset(Config{}, cfg)
	if err != nil {
		t.Fatalf("RestrictPreset: %v", err)
	}
	if err := UnixSocketAllowed(restricted, otherSock); err == nil {
		t.Fatalf("restricted policy unexpectedly allowed socket")
	}
}
