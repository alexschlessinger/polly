package appconfig

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/host"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/urfave/cli/v3"
)

func OpenAccounts() (*llm.Accounts, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("resolve account directory: %w", err)
	}
	return llm.OpenAccounts(llm.AccountConfig{AppName: "Polly", Remote: RemoteShell(), DataDir: filepath.Join(home, UserConfigDirName, "accounts")})
}

func DefaultAccountID() string {
	store, err := OpenAccounts()
	if err != nil {
		return ""
	}
	list, err := store.List()
	if err != nil {
		return ""
	}
	for _, a := range list {
		if a.Default {
			return a.ID
		}
	}
	return ""
}

func NewLLMRouter() *llm.MultiPass {
	var opts []llm.ClientOption
	if store, err := OpenAccounts(); err == nil {
		opts = append(opts, llm.WithAccounts(store, DefaultAccountID()))
	}
	return llm.NewMultiPass(LoadAPIKeys(), opts...)
}

// loginProvider names the provider a sign-in command is for: the default
// sign-in provider when none is given, and only a provider served on a sign-in.
func LoginProvider(name string) (string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		providers := llm.LoginProviders()
		if len(providers) == 0 {
			return "", fmt.Errorf("no sign-in providers are configured")
		}
		return providers[0], nil
	}
	if !slices.Contains(ValidModelProviders, name) {
		return "", fmt.Errorf("unknown provider '%s'. Valid providers: %s", name, strings.Join(ValidModelProviders, ", "))
	}
	if !llm.ProviderRequiresLogin(name + "/model") {
		return "", fmt.Errorf("provider '%s' takes an API key, not a sign-in: export %s, or set a process-only override with /setup", name, llm.ProviderKeyEnvVar(name))
	}
	return name, nil
}

// signedInNotice reports a sign-in without revealing anything but who.
func SignedInNotice(provider string, acct llm.Account) string {
	who := acct.Email
	if who == "" {
		who = acct.ID
	}
	line := fmt.Sprintf("signed in to %s as %s", provider, who)
	if acct.Plan != "" {
		line += " (" + acct.Plan + " plan)"
	}
	if acct.ID != "" && acct.Email != "" {
		line += " [" + acct.ID + "]"
	}
	if acct.SignedIn && !acct.PlanAccess {
		line += " · plan access off. Use --login " + provider + " --account " + acct.ID + " --enable-plan to grant access"
	}
	return line
}

const DeviceMigration = "Device codes have been retired. Run polly --login codex --ssh HOST on your laptop or polly --login codex in your SSH session."

func newLoginFlag() *cli.StringFlag {
	return newPromptAndFileFreeStringFlag("login", "Sign in with ChatGPT (--login codex), manage accounts or connect over SSH")
}
func newLogoutFlag() *cli.StringFlag {
	return newPromptAndFileFreeStringFlag("logout", "Sign out of the selected account (--account ID, otherwise the default)")
}
func loginConfigFlags() []cli.Flag {
	return []cli.Flag{
		&cli.BoolFlag{Name: "device", Usage: DeviceMigration},
		&cli.StringFlag{Name: "ssh", Usage: "With --login, open a browser on this laptop for a self-hosted SSH destination"},
		&cli.IntFlag{Name: "ssh-port", Hidden: true},
		&cli.StringFlag{Name: "account", Usage: "ChatGPT account ID for this conversation, sign-in or sign-out"},
		&cli.BoolFlag{Name: "list-accounts", Usage: "With --login, list ChatGPT registrations and plan access"},
		&cli.StringFlag{Name: "default-account", Usage: "With --login, set the default account ID for new chats"},
		&cli.BoolFlag{Name: "enable-plan", Usage: "With --login --account ID, explicitly request plan access again"},
	}
}

func ValidateLoginFlags(cmd *cli.Command, config *Config) error {
	if cmd.Bool("device") {
		return errors.New(DeviceMigration)
	}
	if config.Backend.Enabled() && (cmd.IsSet("account") || cmd.IsSet("login") || cmd.IsSet("logout")) {
		return errors.New("ChatGPT accounts are unavailable in managed backend mode")
	}
	actions := 0
	for _, key := range []string{"ssh", "ssh-port", "list-accounts", "default-account"} {
		if cmd.IsSet(key) {
			actions++
		}
	}
	if (actions > 0 || cmd.Bool("enable-plan")) && !cmd.IsSet("login") {
		return errors.New("account management requires --login codex")
	}
	if actions > 1 || actions > 0 && cmd.IsSet("account") && !cmd.IsSet("ssh") && !cmd.IsSet("ssh-port") {
		return errors.New("choose one account action")
	}
	if cmd.Bool("enable-plan") && cmd.String("account") == "" {
		return errors.New("--enable-plan requires --account ID")
	}
	if cmd.IsSet("account") && !validAccountID(cmd.String("account")) {
		return errors.New("use a registration ID from --login codex --list-accounts")
	}
	return nil
}

func validAccountID(id string) bool {
	if len(id) != 12 {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

func AccountLabel(a llm.Account, current string) string {
	label := strings.TrimSpace(a.ID + " " + a.Email)
	if a.Default {
		label += " · default"
	}
	if a.ID == current {
		label += " · this chat"
	}
	switch {
	case !a.SignedIn:
		label += " · signed out"
	case !a.PlanAccess:
		label += " · plan access off"
	default:
		label += " · plan access on"
	}
	return label
}

func HandleLoginFlag(ctx context.Context, name string, cmd *cli.Command) error {
	provider, err := LoginProvider(name)
	if err != nil {
		return err
	}
	id, enable := cmd.String("account"), cmd.Bool("enable-plan")
	if target := cmd.String("ssh"); target != "" {
		return LoginSSH(ctx, target, provider, id, enable, host.BrowserOpener)
	}
	flow, err := NewLoginFlow(provider)
	if err != nil {
		return err
	}
	say := func(line string) { fmt.Fprintln(os.Stderr, line) }
	if cmd.Bool("list-accounts") {
		list, err := flow.List()
		if err != nil {
			return err
		}
		if len(list) == 0 {
			say("No ChatGPT accounts. Sign in with polly --login " + provider)
		}
		for _, a := range list {
			say(AccountLabel(a, ""))
		}
		return nil
	}
	if next := cmd.String("default-account"); next != "" {
		if err := flow.SetDefault(ctx, next); err != nil {
			return err
		}
		say("Default for new conversations is " + next)
		return nil
	}
	if cmd.IsSet("ssh-port") {
		return serveSSHLogin(ctx, flow, cmd.Int("ssh-port"), id, enable, os.Stdin, os.Stdout)
	}
	acct, err := RunTextLogin(ctx, flow, id, enable, say, host.BrowserOpener)
	if err != nil {
		return err
	}
	say(SignedInNotice(provider, acct))
	return nil
}

func HandleLogoutFlag(ctx context.Context, name, id string) error {
	provider, err := LoginProvider(name)
	if err != nil {
		return err
	}
	flow, err := NewLoginFlow(provider)
	if err != nil {
		return err
	}
	line, err := flow.Logout(ctx, provider, id)
	if err == nil {
		fmt.Fprintln(os.Stderr, line)
	}
	return err
}

type BrowserLogin = llm.BrowserLogin

type LoginFlow struct {
	Label      string
	Browser    func(context.Context, string, bool, int) (BrowserLogin, error)
	List       func() ([]llm.Account, error)
	SetDefault func(context.Context, string) error
	SignOut    func(context.Context, string) error
}

func (flow LoginFlow) Logout(ctx context.Context, provider, id string) (string, error) {
	list, err := flow.List()
	if err != nil {
		return "", err
	}
	var signedIn []string
	for _, a := range list {
		if !a.SignedIn {
			continue
		}
		if a.ID == id || id == "" && a.Default {
			if err := flow.SignOut(ctx, a.ID); err != nil {
				return "", err
			}
			return "signed out of " + provider + " [" + a.ID + "]. Older Polly and Penfield logins remain active.", nil
		}
		signedIn = append(signedIn, a.ID)
	}
	if len(signedIn) != 0 {
		return fmt.Sprintf("No signed-in account selected. Choose an ID from %s with /logout %s ID or polly --logout %s --account ID", strings.Join(signedIn, ", "), provider, provider), nil
	}
	return "not signed in to " + provider, nil
}

var NewLoginFlow = func(provider string) (LoginFlow, error) {
	store, err := OpenAccounts()
	if err != nil {
		return LoginFlow{}, err
	}
	return LoginFlow{Label: llm.LoginProviderLabel(provider), Browser: func(ctx context.Context, id string, enable bool, port int) (BrowserLogin, error) {
		return store.StartLoginOnPort(ctx, id, enable, port)
	}, List: store.List, SetDefault: store.SetDefault, SignOut: store.SignOut}, nil
}

func RunTextLogin(ctx context.Context, flow LoginFlow, id string, enable bool, say func(string), open func(string) error) (llm.Account, error) {
	l, err := flow.Browser(ctx, id, enable, 0)
	if err != nil {
		return llm.Account{}, err
	}
	defer l.Close()
	if RemoteShell() {
		say(ForwardInstructions(l.Callback()))
	} else if open != nil && open(l.URL()) == nil {
		say("Opening " + flow.Label + " in your browser…")
	}
	say("Open " + l.URL() + " to authorize this app. The link expires in 10 minutes.")
	return l.Wait(ctx)
}
