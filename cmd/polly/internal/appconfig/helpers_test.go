package appconfig

import (
	"context"
	"testing"

	"github.com/alexschlessinger/pollytool/llm"
	"github.com/urfave/cli/v3"
)

func parseEnvTestConfig(t *testing.T, args ...string) (*Config, *cli.Command) {
	t.Helper()
	var config *Config
	var parsed *cli.Command
	cmd := NewRootCommand(nil)
	cmd.Action = func(_ context.Context, cmd *cli.Command) error {
		config, parsed = ParseConfig(cmd), cmd
		return nil
	}
	if err := cmd.Run(context.Background(), append([]string{"polly"}, args...)); err != nil {
		t.Fatal(err)
	}
	return config, parsed
}

func runConfigValidationCommand(args ...string) error {
	tracker := NewFlagTracker()
	flags, groups := DefineFlagsWithGroups(tracker)
	cmd := &cli.Command{
		Name:                   "polly",
		Flags:                  flags,
		MutuallyExclusiveFlags: groups,
		Metadata:               tracker.Metadata(),
		Action: func(ctx context.Context, cmd *cli.Command) error {
			return ValidateSandboxFlagCombination(cmd, ParseConfig(cmd))
		},
	}
	return cmd.Run(context.Background(), NormalizeCommandArgs(append([]string{"polly"}, args...)))
}

type fakeAccountLogin struct{ signedOut bool }

func (l *fakeAccountLogin) Credential(context.Context) (llm.Credential, error) {
	if l.signedOut {
		return llm.Credential{}, llm.ErrNotSignedIn
	}
	return llm.Credential{AccessToken: "tok", AccountID: "acct_1"}, nil
}

func (l *fakeAccountLogin) Refresh(ctx context.Context, _ string) (llm.Credential, error) {
	return l.Credential(ctx)
}

func (l *fakeAccountLogin) Account() (llm.Account, bool) {
	if l.signedOut {
		return llm.Account{}, false
	}
	return testAccount, true
}
