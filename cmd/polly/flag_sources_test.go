package main

import (
	"context"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/urfave/cli/v3"
)

// parseEnvTestConfig parses args with the environment left as it is, unlike
// parseStorageTestConfig, which clears the POLLYTOOL_* variables first.
func parseEnvTestConfig(t *testing.T, args ...string) (*appconfig.Config, *cli.Command) {
	t.Helper()
	var config *appconfig.Config
	var parsed *cli.Command
	cmd := getCommand()
	cmd.Action = func(_ context.Context, cmd *cli.Command) error {
		config, parsed = appconfig.ParseConfig(cmd), cmd
		return nil
	}
	if err := cmd.Run(context.Background(), append([]string{"polly"}, args...)); err != nil {
		t.Fatal(err)
	}
	return config, parsed
}

// parseWith runs the root command on args and reports flagGiven and IsSet
// for name as seen from the action.
func parseWith(t *testing.T, name string, args ...string) (given, isSet bool, value string) {
	t.Helper()
	cmd := getCommand()
	cmd.Action = func(ctx context.Context, cmd *cli.Command) error {
		given, isSet, value = appconfig.FlagGiven(cmd, name), cmd.IsSet(name), cmd.String(name)
		return nil
	}
	if err := cmd.Run(context.Background(), append([]string{"polly"}, args...)); err != nil {
		t.Fatal(err)
	}
	return given, isSet, value
}

func TestFlagGivenSeparatesArgumentsFromEnvironmentDefaults(t *testing.T) {
	t.Setenv("POLLYTOOL_MODEL", "")
	os.Unsetenv("POLLYTOOL_MODEL")
	if given, isSet, _ := parseWith(t, "model"); given || isSet {
		t.Fatal("built-in default counted as set")
	}
	t.Setenv("POLLYTOOL_MODEL", "openai/from-env")
	given, isSet, value := parseWith(t, "model")
	if given || !isSet || value != "openai/from-env" {
		t.Fatalf("environment default: given=%v isSet=%v value=%q", given, isSet, value)
	}
	given, _, value = parseWith(t, "model", "-m", "openai/from-arg")
	if !given || value != "openai/from-arg" {
		t.Fatalf("argument over environment: given=%v value=%q", given, value)
	}
	// A flag with no environment source behaves as before.
	if given, _, _ := parseWith(t, "confirm", "--confirm"); !given {
		t.Fatal("argument-only flag not reported as given")
	}
}

func TestFlagTrackerIsolatesInterleavedParses(t *testing.T) {
	t.Setenv("POLLYTOOL_MODEL", "openai/from-env")

	// Parse one command that relies on the environment default, then parse a
	// second command that overrides --model on the CLI. Inspecting the first
	// command afterwards must still report model as coming from the environment
	// rather than being clobbered by the second parse.
	cfgEnv, cmdEnv := parseEnvTestConfig(t)
	cfgCLI, cmdCLI := parseEnvTestConfig(t, "--model", "openai/from-arg")

	if cfgEnv.FlagTracker == nil || cfgCLI.FlagTracker == nil || cfgEnv.FlagTracker == cfgCLI.FlagTracker {
		t.Fatal("interleaved parses did not receive distinct per-parse flagTrackers")
	}
	if appconfig.FlagGiven(cmdEnv, "model") {
		t.Fatal("first parse's env default was clobbered into appconfig.FlagGiven=true by second parse")
	}
	if !appconfig.FlagGiven(cmdCLI, "model") {
		t.Fatal("second parse's CLI argument was not reported as appconfig.FlagGiven=true")
	}
}

// --thinking and POLLYTOOL_THINKING are what --effort and POLLYTOOL_EFFORT
// used to be called. Both still parse, the current spelling wins, and a
// former spelling is still a default rather than an argument.
func TestEffortKeepsItsFormerSpellings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	themeTestUnsetEnv(t, appconfig.EnvVarEffort)
	themeTestUnsetEnv(t, appconfig.EnvVarThinking)
	if given, _, value := parseWith(t, "effort", "--thinking", "high"); !given || value != "high" {
		t.Fatalf("former flag: given=%v value=%q", given, value)
	}
	t.Setenv(appconfig.EnvVarThinking, "low")
	given, isSet, value := parseWith(t, "effort")
	if given || !isSet || value != "low" {
		t.Fatalf("former variable: given=%v isSet=%v value=%q", given, isSet, value)
	}
	t.Setenv(appconfig.EnvVarEffort, "xhigh")
	if _, _, value := parseWith(t, "effort"); value != "xhigh" {
		t.Fatalf("current variable lost to the former one: %q", value)
	}
	// The same pairing in the configuration file, where saving replaces the
	// former line instead of leaving both.
	themeTestUnsetEnv(t, appconfig.EnvVarEffort)
	themeTestUnsetEnv(t, appconfig.EnvVarThinking)
	path := filepath.Join(home, appconfig.UserConfigDirName, appconfig.UserConfigFileName)
	if err := appconfig.WriteUserConfig(path, map[string]string{appconfig.EnvVarThinking: "medium"}); err != nil {
		t.Fatal(err)
	}
	if _, _, value := parseWith(t, "effort"); value != "medium" {
		t.Fatalf("former configuration line: %q", value)
	}
	if err := appconfig.WriteUserConfig(path, map[string]string{appconfig.EnvVarEffort: "high", appconfig.EnvVarThinking: ""}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), appconfig.EnvVarThinking) {
		t.Fatalf("former line outlived its replacement:\n%s", raw)
	}
	if _, _, value := parseWith(t, "effort"); value != "high" {
		t.Fatalf("saved effort: %q", value)
	}
}

func TestEnvironmentDefaultsDoNotOverrideStoredSession(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("POLLYTOOL_MODEL", "openai/from-env")
	t.Setenv("POLLYTOOL_THINKING", "high")
	config, cmd := parseEnvTestConfig(t)
	if config.Launch.Model != "openai/from-env" || config.Launch.ThinkingEffort != "high" {
		t.Fatalf("launch settings ignore the environment: %+v", config.Launch)
	}
	store, err := engine.SetupSessionStore(config, "stored", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	session := testAcquireSession(t, store, "stored")
	if err := engine.UpdateMetadata(context.Background(), session, func(md *sessions.Metadata) {
		md.Model, md.ThinkingEffort = "anthropic/stored", "off"
	}); err != nil {
		t.Fatal(err)
	}
	opener := &engine.ConversationOpener{Config: config, SessionStore: store, Cmd: cmd}
	_, settings, err := opener.Prepare(context.Background(), "stored", engine.NotifyStderr)
	if err != nil {
		t.Fatal(err)
	}
	if settings.Model != "anthropic/stored" || settings.ThinkingEffort != "off" {
		t.Fatalf("environment default overrode the stored session: %+v", settings)
	}
	md := &sessions.Metadata{Model: "anthropic/stored", ThinkingEffort: "off"}
	engine.ApplyFlagSettings(md, &settings, cmd)
	if md.Model != "anthropic/stored" || md.ThinkingEffort != "off" {
		t.Fatalf("environment default reached metadata: %+v", md)
	}

	// The same values on the command line still override and persist.
	config, cmd = parseEnvTestConfig(t, "--model", "openai/from-arg")
	opener = &engine.ConversationOpener{Config: config, SessionStore: store, Cmd: cmd}
	_, settings, err = opener.Prepare(context.Background(), "stored", engine.NotifyStderr)
	if err != nil {
		t.Fatal(err)
	}
	if settings.Model != "openai/from-arg" || settings.ThinkingEffort != "off" {
		t.Fatalf("argument did not override only its own setting: %+v", settings)
	}
}

// openExtraReadDirSession stores ExtraReadDirs on a fresh session and opens it
// the way a run does: through a conversationOpener with the parsed flags, so
// the --add-dir merge and validation in open run against a real record.
func openExtraReadDirSession(t *testing.T, args []string, stored []string, name string, prepareHome ...func(home string)) (sessions.SessionStore, error) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, setup := range prepareHome {
		setup(home)
	}
	config, cmd := parseEnvTestConfig(t, args...)
	store, err := engine.SetupSessionStore(config, name, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if stored != nil {
		// Stage the persisted list, then release the session so open can
		// acquire it the way a real run does.
		session, err := store.Acquire(context.Background(), name, sessions.AcquireOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if err := engine.UpdateMetadata(context.Background(), session, func(md *sessions.Metadata) {
			md.ExtraReadDirs = stored
		}); err != nil {
			_ = session.Close()
			t.Fatal(err)
		}
		if err := session.Close(); err != nil {
			t.Fatal(err)
		}
	}
	opener := &engine.ConversationOpener{Config: config, SessionStore: store, Cmd: cmd}
	_, err = opener.Open(context.Background(), name, appconfig.Settings{}, false)
	return store, err
}

func TestResumeMergesAddDirIntoStoredExtraReadDirs(t *testing.T) {
	store, err := openExtraReadDirSession(t, []string{"--nosandbox", "--add-dir", "/opt"},
		[]string{"/usr/local", "/polly-add-dir-recreate-me"}, "stored")
	if err != nil {
		t.Fatal(err)
	}
	// The flagged dir joins the stored list instead of replacing it, a
	// stored dir that no longer exists stays on the record, and the
	// merged list is persisted by the open.
	md, err := store.GetMetadata(context.Background(), "stored")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/usr/local", "/polly-add-dir-recreate-me", "/opt"}
	if !slices.Equal(md.ExtraReadDirs, want) {
		t.Fatalf("ExtraReadDirs = %v, want the stored list plus the flagged dir %v", md.ExtraReadDirs, want)
	}

	// A repeated open with the same flag dedupes instead of growing the list.
	store, err = openExtraReadDirSession(t, []string{"--nosandbox", "--add-dir", "/opt"},
		[]string{"/usr/local"}, "stored2")
	if err != nil {
		t.Fatal(err)
	}
	md, err = store.GetMetadata(context.Background(), "stored2")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(md.ExtraReadDirs, []string{"/usr/local", "/opt"}) {
		t.Fatalf("ExtraReadDirs = %v, want each directory once", md.ExtraReadDirs)
	}
}

func TestOpenRejectsInvalidAddDirEntries(t *testing.T) {
	// Each subtest's HOME is its own t.TempDir, so on Linux /tmp itself is
	// an ancestor of HOME and fails the home check first; this sibling temp
	// directory is inside the OS temp directory without containing HOME.
	temp := t.TempDir()
	file := filepath.Join(temp, "file.txt")
	if err := os.WriteFile(file, []byte("text"), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		path    string
		want    string
		prepare func(home string)
	}{
		{"nonexistent", "/polly-no-such-add-dir", "does not exist", nil},
		{"filesystem root", "/", "is the filesystem root", nil},
		{"home and ancestor", "~", "is the home directory or an ancestor of it", nil},
		{"temp directory", temp, "is inside the OS temp directory", nil},
		{"workspace interior", ".", "is inside the workspace", nil},
		{"not a directory", file, "is not a directory", nil},
		{"credential directory", "~/.ssh", "contains the masked credential path", func(home string) {
			_ = os.Mkdir(filepath.Join(home, ".ssh"), 0o700)
		}},
		{"inside a credential directory", "~/.aws/sso", "is inside the masked credential path", func(home string) {
			_ = os.MkdirAll(filepath.Join(home, ".aws", "sso"), 0o700)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// --nosandbox still validates: the open must fail before the
			// session runs, and the entry never reaches the record. The
			// validator's message names the canonical path itself.
			var prepare []func(home string)
			if tt.prepare != nil {
				prepare = append(prepare, tt.prepare)
			}
			_, err := openExtraReadDirSession(t, []string{"--nosandbox", "--add-dir", tt.path}, nil, "stored", prepare...)
			if err == nil || !strings.Contains(err.Error(), "--add-dir") || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("open error = %v, want an --add-dir rejection containing %q", err, tt.want)
			}
		})
	}
}
