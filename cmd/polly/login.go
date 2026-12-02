package main

import (
	"bufio"
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/alexschlessinger/pollytool/llm"
	"github.com/urfave/cli/v3"
)

// A sign-in is the one credential polly keeps on disk. API keys never
// persist (see userconfig.go): they live in the environment, which is
// where the user keeps them. A sign-in's refresh token is minted for polly
// and replaced on every use, so there is nowhere else for it to live; it
// sits beside the configuration file, readable by its owner alone, and
// inside the sandbox's private root so sandboxed tools cannot read it.
const authFileName = "auth.json"

// authStorePath is ~/.pollytool/auth.json.
func authStorePath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, userConfigDirName, authFileName), nil
}

// openAuthStore opens provider's sign-in store. Every store on the path reads
// the same file, so the router's and a /login's agree.
func openAuthStore(provider string) (llm.LoginStore, error) {
	path, err := authStorePath()
	if err != nil {
		return nil, err
	}
	return llm.OpenLoginStore(provider, path)
}

// newLLMRouter builds the provider router on the environment's keys and
// the sign-ins on disk.
func newLLMRouter() *llm.MultiPass {
	var opts []llm.ClientOption
	for _, provider := range llm.LoginProviders() {
		if store, err := openAuthStore(provider); err == nil {
			opts = append(opts, llm.WithLogin(provider, store))
		} else {
			slog.Debug("auth_store_unavailable", "provider", provider, "error", err)
		}
	}
	return llm.NewMultiPass(loadAPIKeys(), opts...)
}

// loginProvider names the provider a sign-in command is for: the default
// sign-in provider when none is given, and only a provider served on a sign-in.
func loginProvider(name string) (string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		providers := llm.LoginProviders()
		if len(providers) == 0 {
			return "", fmt.Errorf("no sign-in providers are configured")
		}
		return providers[0], nil
	}
	if !slices.Contains(validModelProviders, name) {
		return "", fmt.Errorf("unknown provider '%s'. Valid providers: %s", name, strings.Join(validModelProviders, ", "))
	}
	if !llm.ProviderRequiresLogin(name + "/model") {
		return "", fmt.Errorf("provider '%s' takes an API key, not a sign-in: export %s, or set a process-only override with /setup", name, llm.ProviderKeyEnvVar(name))
	}
	return name, nil
}

// signedInNotice reports a sign-in without revealing anything but who.
func signedInNotice(provider string, acct llm.Account) string {
	who := acct.Email
	if who == "" {
		who = acct.ID
	}
	line := fmt.Sprintf("signed in to %s as %s", provider, who)
	if acct.Plan != "" {
		line += " (" + acct.Plan + " plan)"
	}
	return line
}

// The sign-in flags run instead of a conversation, like the context
// management flags: --login signs in to a provider served on a
// subscription and --logout forgets the sign-in. --device makes --login
// hand out a code to type on a web page instead of opening a browser
// here, for a shell with no browser beside it.
func newLoginFlag() *cli.StringFlag {
	return newPromptAndFileFreeStringFlag("login", "Sign in to a provider on a subscription instead of an API key (codex: a ChatGPT plan), then exit")
}

func newLogoutFlag() *cli.StringFlag {
	return newPromptAndFileFreeStringFlag("logout", "Forget a provider's sign-in, then exit")
}

func loginConfigFlags() []cli.Flag {
	return []cli.Flag{
		&cli.BoolFlag{Name: "device", Usage: "With --login, sign in by entering a code on a web page instead of opening a browser here"},
	}
}

// handleLoginFlag is --login: the text sign-in on this terminal.
func handleLoginFlag(r *commandRunner, name string) error {
	provider, err := loginProvider(name)
	if err != nil {
		return err
	}
	flow, err := newLoginFlow(provider)
	if err != nil {
		return err
	}
	var readInput func(string) (string, error)
	if canPromptOnStdin() {
		reader := bufio.NewReader(os.Stdin)
		readInput = func(prompt string) (string, error) {
			fmt.Fprint(os.Stderr, prompt)
			return readLine(reader)
		}
	}
	say := func(line string) { fmt.Fprintln(os.Stderr, line) }
	acct, err := runTextLogin(r.ctx, flow, r.cmd.Bool("device"), readInput, say, browserOpener)
	if err != nil {
		return err
	}
	say(signedInNotice(provider, acct))
	return nil
}

// handleLogoutFlag is --logout.
func handleLogoutFlag(r *commandRunner, name string) error {
	provider, err := loginProvider(name)
	if err != nil {
		return err
	}
	flow, err := newLoginFlow(provider)
	if err != nil {
		return err
	}
	if _, ok := flow.account(); !ok {
		fmt.Fprintf(os.Stderr, "not signed in to %s\n", provider)
		return nil
	}
	if err := flow.signOut(); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "signed out of %s\n", provider)
	return nil
}

// browserLogin is a browser sign-in in progress.
type browserLogin = llm.BrowserLogin

// deviceLogin is a device sign-in in progress.
type deviceLogin = llm.DeviceLogin

// loginFlow is what a sign-in command does with a provider's store: start
// a sign-in either way, describe the current one, and forget it.
type loginFlow struct {
	label   string
	browser func() (browserLogin, error)
	device  func(context.Context) (deviceLogin, error)
	account func() (llm.Account, bool)
	signOut func() error
}

// storeLoginFlow builds a loginFlow backed by a provider's persistent sign-in store.
func storeLoginFlow(provider string, store llm.LoginStore) loginFlow {
	return loginFlow{
		label:   llm.LoginProviderLabel(provider),
		browser: store.StartBrowserLogin,
		device:  store.StartDeviceLogin,
		account: store.Account,
		signOut: store.Clear,
	}
}

// newLoginFlow opens the flow for a provider; tests substitute one.
var newLoginFlow = func(provider string) (loginFlow, error) {
	store, err := openAuthStore(provider)
	if err != nil {
		return loginFlow{}, err
	}
	return storeLoginFlow(provider, store), nil
}

// runTextLogin signs in from a plain terminal. A browser sign-in prints
// the page, opens it when it can, and then asks: Enter alone once the
// browser has come back on its own, or the address it landed on when it
// could not. A device sign-in prints the code and waits. say prints a
// line; readInput is nil where nothing can be asked, and the sign-in then
// waits for the callback alone.
func runTextLogin(ctx context.Context, flow loginFlow, device bool, readInput func(prompt string) (string, error), say func(string), open func(string) error) (llm.Account, error) {
	if device {
		d, err := flow.device(ctx)
		if err != nil {
			return llm.Account{}, err
		}
		say(fmt.Sprintf("Open %s and enter the code %s", d.VerifyURL(), d.UserCode()))
		say("Waiting for the code to be approved…")
		return d.Wait(ctx)
	}
	l, err := flow.browser()
	if err != nil {
		return llm.Account{}, err
	}
	defer l.Close()
	say(fmt.Sprintf("Sign in to %s at:", cmp.Or(flow.label, "your account")))
	say("  " + l.URL())
	if open != nil && open(l.URL()) == nil {
		say("The browser is opening that page.")
	}
	if cb := l.Callback(); cb != "" {
		say(fmt.Sprintf("The browser comes back to %s when the sign-in is done.", cb))
	} else {
		say("No sign-in callback port is free, so the browser cannot come back here on its own.")
	}
	if readInput == nil {
		say("Waiting for the sign-in…")
		return l.Wait(ctx)
	}
	for {
		line, err := readInput("Press Enter once the browser has come back, or paste the address it landed on: ")
		if err != nil {
			return llm.Account{}, err
		}
		if strings.TrimSpace(line) == "" {
			break
		}
		if err := l.Submit(line); err != nil {
			say(err.Error())
			continue
		}
		break
	}
	say("Waiting for the sign-in…")
	return l.Wait(ctx)
}
