package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

func TestSandboxContextUsesLiveLayersWithoutEnvironmentValues(t *testing.T) {
	root, extra := realTempDir(t), realTempDir(t)
	registry := stubSandboxRegistry(t, sandbox.Config{WritablePaths: []string{root}, AllowNetwork: true})
	defer registry.Close()
	derived := registry.Derive()
	defer derived.Close()
	before, err := derived.SandboxContext()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.SetSandboxLayer("profile", &SandboxLayer{Config: sandbox.Config{
		PrivateHome: true, DenyDNS: true, ReadPaths: []string{extra}, WritablePaths: []string{extra},
		PassEnv: []string{"NPM_TOKEN"}, Env: map[string]string{"GOCACHE": "DO_NOT_EXPOSE_CONFIG_VALUE"},
	}}); err != nil {
		t.Fatal(err)
	}
	after, err := derived.SandboxContext()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{root, extra, "Home: private", "Process network: allowed; DNS blocked", "GOCACHE", "NPM_TOKEN", "MCP servers and other tools may have different permissions"} {
		if !strings.Contains(after, want) {
			t.Fatalf("missing %q in context:\n%s", want, after)
		}
	}
	if strings.Contains(after, "DO_NOT_EXPOSE_CONFIG_VALUE") {
		t.Fatal("environment value leaked into the prompt")
	}
	if _, err := registry.SetSandboxLayer("profile", nil); err != nil {
		t.Fatal(err)
	}
	restored, err := derived.SandboxContext()
	if err != nil || restored != before {
		t.Fatalf("removing the layer did not restore the context: %v\n%s", err, restored)
	}
}

func TestSandboxContextModes(t *testing.T) {
	for _, tc := range []struct {
		name         string
		registry     *ToolRegistry
		want, absent []string
	}{
		{name: "nil"},
		{name: "unconfigured", registry: NewToolRegistry(nil)},
		{name: "unsafe", registry: NewToolRegistry(nil, WithUnsafeNoSandbox()), want: []string{"Process sandbox: disabled"}, absent: []string{"Home:"}},
		{name: "readonly", registry: stubSandboxRegistry(t, sandbox.Config{DenyWrite: true}), want: []string{"Writes: all denied, including temporary files."}, absent: []string{"temp write grants"}},
		{name: "no host temp", registry: stubSandboxRegistry(t, sandbox.Config{DenyHostTemp: true}), want: []string{"Host temp: no implicit write grant."}, absent: []string{"Additional temp write grants"}},
		// A member bound without a sandbox: the policy covers file tools
		// only, host temp is simply writable, and the env it lists is what
		// the bound tools export, not what a sandbox would supply.
		{name: "bound unsafe", registry: boundUnsafeRegistry(t), want: []string{"Process sandbox: disabled", "the policy does not bind them", "Host temp: writable by commands", "Environment exported to commands", "TMPDIR"},
			absent: []string{"Additional temp write grants", "Environment supplied by policy", "Inherited environment allowlist", "Credential environment passthrough"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.registry != nil {
				defer tc.registry.Close()
			}
			got, err := tc.registry.SandboxContext()
			if err != nil || len(tc.want) == 0 && got != "" {
				t.Fatalf("context = %q, %v", got, err)
			}
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Fatalf("context lacks %q: %q", want, got)
				}
			}
			for _, absent := range tc.absent {
				if strings.Contains(got, absent) {
					t.Fatalf("context still says %q: %q", absent, got)
				}
			}
		})
	}
}

// boundUnsafeRegistry binds an execution context with a scratch on an
// unsandboxed native registry; the parent registry is closed with the test.
func boundUnsafeRegistry(t *testing.T) *ToolRegistry {
	t.Helper()
	registry := NewToolRegistry(nil, WithNativeTools(), WithUnsafeNoSandbox())
	t.Cleanup(func() { registry.Close() })
	ec, err := registry.ExecutionPolicy(realTempDir(t), ExecutionGrant{Scratch: realTempDir(t)})
	if err != nil {
		t.Fatal(err)
	}
	bound, _, err := registry.BindExecutionContext(ec, nil)
	if err != nil {
		t.Fatal(err)
	}
	return bound
}

func TestSandboxContextPolicyErrorsAreNotReportedAsPermissions(t *testing.T) {
	registry := stubSandboxRegistry(t, sandbox.Config{Env: map[string]string{"invalid=name": "value"}})
	defer registry.Close()
	if got, err := registry.SandboxContext(); err == nil || got != "" {
		t.Fatalf("invalid policy context = %q, %v", got, err)
	}
}

func TestSandboxContextListsAreBoundedAndQuoted(t *testing.T) {
	values := []string{"line\nbreak", "line\nbreak", strings.Repeat("x", 2000)}
	for i := 15; i >= 0; i-- {
		values = append(values, fmt.Sprintf("path-%02d", i))
	}
	var b strings.Builder
	writeSandboxContextList(&b, "Paths", values)
	got := b.String()
	if len(got) > 1200 || strings.Count(got, "\n") != 1 || !strings.Contains(got, `"line\nbreak"`) || !strings.Contains(got, "(10 more entries omitted)") {
		t.Fatalf("unbounded or ambiguous list: %q", got)
	}
	if strings.Index(got, "path-00") > strings.Index(got, "path-01") {
		t.Fatal("list is not sorted")
	}
}

func TestSandboxContextDoesNotConfuseGitPointerWithMetadata(t *testing.T) {
	root := realTempDir(t)
	t.Chdir(root)
	git := filepath.Join(root, ".git")
	if err := os.WriteFile(git, []byte("gitdir: elsewhere\n"), 0600); err != nil {
		t.Fatal(err)
	}
	registry := stubSandboxRegistry(t, sandbox.Config{WritablePaths: []string{root}, DenyWritePaths: []string{git}})
	defer registry.Close()
	got, err := registry.SandboxContext()
	if err != nil || strings.Contains(got, "Git metadata: read-only") {
		t.Fatalf("protected pointer mistaken for read-only metadata: %v\n%s", err, got)
	}
}

func TestSandboxContextCacheInvalidatesOnDynamicChanges(t *testing.T) {
	root := realTempDir(t)
	other := realTempDir(t)
	extra := realTempDir(t)
	t.Chdir(root)
	gitPath := filepath.Join(root, ".git")
	registry := stubSandboxRegistry(t, sandbox.Config{
		WritablePaths:  []string{root},
		DenyWritePaths: []string{gitPath},
		DenyHostTemp:   true,
	})
	defer registry.Close()
	derived := registry.Derive()
	defer derived.Close()

	// 1. Initial call warms cache; second call hits cache with identical result.
	first, err := registry.SandboxContext()
	if err != nil {
		t.Fatal(err)
	}
	second, err := registry.SandboxContext()
	if err != nil || second != first {
		t.Fatalf("cached context mismatch: %v\n%s\n---\n%s", err, second, first)
	}
	if strings.Contains(first, "Git metadata: read-only") {
		t.Fatalf("expected writable git metadata when .git is absent:\n%s", first)
	}

	// 2. Creating a protected .git directory invalidates the cached context.
	if err := os.Mkdir(gitPath, 0o700); err != nil {
		t.Fatal(err)
	}
	withGitDir, err := registry.SandboxContext()
	if err != nil || !strings.Contains(withGitDir, "Git metadata: read-only") {
		t.Fatalf("expected read-only git metadata after .git dir creation: %v\n%s", err, withGitDir)
	}

	// 3. Removing .git and replacing it with a pointer file invalidates again.
	if err := os.Remove(gitPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gitPath, []byte("gitdir: elsewhere\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	withGitFile, err := registry.SandboxContext()
	if err != nil || strings.Contains(withGitFile, "Git metadata: read-only") {
		t.Fatalf("expected pointer file not to mark git metadata read-only: %v\n%s", err, withGitFile)
	}

	// 4. Working directory change invalidates unbound registry cache.
	t.Chdir(other)
	inOther, err := registry.SandboxContext()
	if err != nil || !strings.Contains(inOther, other) || !strings.Contains(inOther, "Working directory: writes denied.") {
		t.Fatalf("expected chdir to invalidate cached context: %v\n%s", err, inOther)
	}

	// 5. AppendBaseReadPaths invalidates both parent and derived registry caches.
	derivedBefore, err := derived.SandboxContext()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(derivedBefore, extra) {
		t.Fatalf("unexpected extra path before append:\n%s", derivedBefore)
	}
	if _, err := registry.AppendBaseReadPaths(extra); err != nil {
		t.Fatal(err)
	}
	derivedAfter, err := derived.SandboxContext()
	if err != nil || !strings.Contains(derivedAfter, extra) {
		t.Fatalf("derived SandboxContext did not reflect AppendBaseReadPaths: %v\n%s", err, derivedAfter)
	}
}
