package appconfig

import (
	"slices"
	"sync"

	"github.com/urfave/cli/v3"
)

// Flags have three tiers: a value given on the command line, a default from
// the environment or from ~/.pollytool/config, and the built-in default.
// Only the first tier overrides what a session has stored; the other two
// seed new sessions. urfave folds the first two into IsSet, but consults a
// flag's Sources only when the command line left it unset, so a source that
// records being used tells the tiers apart again (flagGiven).

const flagTrackerMetadataKey = "FlagTracker"

// flagTracker records, for a single CLI parse, which environment or config-file
// default keys supplied a flag's value. Scoping it per parse avoids
// process-global state so interleaved or concurrent parses stay isolated.
type FlagTracker struct {
	mu   sync.Mutex
	keys map[string]bool
}

func NewFlagTracker() *FlagTracker {
	return &FlagTracker{keys: map[string]bool{}}
}

func (t *FlagTracker) MarkUsed(key string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.keys[key] = true
	t.mu.Unlock()
}

func (t *FlagTracker) Used(key string) bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.keys[key]
}

// metadata returns a cli.Command Metadata map attaching t to the command tree.
func (t *FlagTracker) Metadata() map[string]any {
	return map[string]any{flagTrackerMetadataKey: t}
}

func FlagTrackerFrom(cmd *cli.Command) *FlagTracker {
	if cmd == nil {
		return nil
	}
	root := cmd.Root()
	if root == nil || root.Metadata == nil {
		return nil
	}
	t, _ := root.Metadata[flagTrackerMetadataKey].(*FlagTracker)
	return t
}

// envDefaultSource is cli.EnvVar with a memory of having been used: Lookup
// records the key in tracker, and String, GoString, Key, and IsFromEnv delegate
// to the real cli.EnvVar through the embedded interfaces, so help text cannot
// drift from urfave's own.
type envDefaultSource struct {
	cli.ValueSource
	cli.EnvValueSource
	tracker *FlagTracker
}

func newEnvDefaultSource(tracker *FlagTracker, key string) *envDefaultSource {
	env := cli.EnvVar(key)
	return &envDefaultSource{
		ValueSource:    env,
		EnvValueSource: env.(cli.EnvValueSource),
		tracker:        tracker,
	}
}

func (e *envDefaultSource) Lookup() (string, bool) {
	value, ok := e.ValueSource.Lookup()
	if ok {
		e.tracker.MarkUsed(e.EnvValueSource.Key())
	}
	return value, ok
}

// fileDefaultSource reads the same variable from ~/.pollytool/config.
type fileDefaultSource struct {
	key     string
	tracker *FlagTracker
}

func (f *fileDefaultSource) Lookup() (string, bool) {
	value, ok := UserConfigValue(f.key)
	if ok {
		f.tracker.MarkUsed(f.key)
	}
	return value, ok
}

func (f *fileDefaultSource) String() string   { return UserConfigDisplayPath + " \"" + f.key + "\"" }
func (f *fileDefaultSource) GoString() string { return "&fileDefaultSource{key:\"" + f.key + "\"}" }

// envDefault is the Sources value for a flag whose variable is a default
// rather than an override: the environment first, then the file, for each key
// in turn. Keys after the first are former spellings, still read so an
// existing environment or configuration file keeps working.
func (t *FlagTracker) EnvDefault(keys ...string) cli.ValueSourceChain {
	chain := cli.ValueSourceChain{}
	for _, key := range keys {
		chain.Chain = append(chain.Chain, newEnvDefaultSource(t, key), &fileDefaultSource{key: key, tracker: t})
	}
	return chain
}

// flagGiven reports whether the flag was set on the command line, as
// opposed to defaulted from the environment or file or left at its built-in
// value.
func (t *FlagTracker) FlagGiven(cmd *cli.Command, name string) bool {
	if !cmd.IsSet(name) {
		return false
	}
	for _, flag := range cmd.Root().Flags {
		if !slices.Contains(flag.Names(), name) {
			continue
		}
		if doc, ok := flag.(cli.DocGenerationFlag); ok {
			return !slices.ContainsFunc(doc.GetEnvVars(), t.Used)
		}
		return true
	}
	return true
}

// flagGiven reports whether the flag was set on the command line for cmd,
// consulting the per-parse flagTracker attached to cmd's root command.
func FlagGiven(cmd *cli.Command, name string) bool {
	return FlagTrackerFrom(cmd).FlagGiven(cmd, name)
}
