package commands

import (
	"errors"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/host"
	"strings"
)

// loginUsage is how /login is spelled.
const loginUsage = "/login [provider] [--device]"

func registerLoginCommands(r *replCommandRegistry) {
	r.Register(ReplCommand{
		Name:    "/login",
		Usage:   loginUsage,
		Summary: "sign in with a subscription (codex: a ChatGPT plan)",
		Run:     replLoginCommand,
	})
	r.Register(ReplCommand{
		Name:    "/logout",
		Usage:   "/logout [provider]",
		Summary: "forget a provider's sign-in",
		Run:     replLogoutCommand,
	})
}

// parseLoginArgs reads the provider and the device switch off a /login
// line, after the command itself.
func ParseLoginArgs(args []string) (provider string, device bool, err error) {
	name := ""
	for _, arg := range args {
		switch strings.ToLower(arg) {
		case "--device", "device":
			device = true
		default:
			if name != "" {
				return "", false, errors.New("usage: " + loginUsage)
			}
			name = arg
		}
	}
	provider, err = appconfig.LoginProvider(name)
	return provider, device, err
}

// replLoginCommand runs /login: the dialog in the managed TUI, the text
// sign-in elsewhere.
func replLoginCommand(ctx *ReplCommandContext, args []string) ReplCommandResult {
	provider, device, err := ParseLoginArgs(args[1:])
	if err != nil {
		return ReplCommandResult{Err: ctx.replyLine(err.Error())}
	}
	if ctx.Managed != nil {
		ctx.Managed.OpenLogin(provider, device)
		return ReplCommandResult{}
	}
	flow, err := appconfig.NewLoginFlow(provider)
	if err != nil {
		return ReplCommandResult{Err: ctx.replyLine("sign-in: " + err.Error())}
	}
	acct, err := appconfig.RunTextLogin(ctx.operationContext(), flow, device, ctx.ReadInput, func(line string) { _ = ctx.replyLine(line) }, host.BrowserOpener)
	if err != nil {
		return ReplCommandResult{Err: ctx.replyLine("sign-in failed: " + err.Error())}
	}
	return ReplCommandResult{Err: ctx.replyLine(appconfig.SignedInNotice(provider, acct))}
}

// replLogoutCommand runs /logout.
func replLogoutCommand(ctx *ReplCommandContext, args []string) ReplCommandResult {
	if len(args) > 2 {
		return ReplCommandResult{Err: ctx.replyLine("usage: /logout [provider]")}
	}
	name := ""
	if len(args) == 2 {
		name = args[1]
	}
	provider, err := appconfig.LoginProvider(name)
	if err != nil {
		return ReplCommandResult{Err: ctx.replyLine(err.Error())}
	}
	flow, err := appconfig.NewLoginFlow(provider)
	if err != nil {
		return ReplCommandResult{Err: ctx.replyLine("sign-out: " + err.Error())}
	}
	if _, ok := flow.Account(); !ok {
		return ReplCommandResult{Err: ctx.replyLine("not signed in to " + provider)}
	}
	if err := flow.SignOut(); err != nil {
		return ReplCommandResult{Err: ctx.replyLine("sign-out failed: " + err.Error())}
	}
	return ReplCommandResult{Err: ctx.replyLine("signed out of " + provider)}
}
