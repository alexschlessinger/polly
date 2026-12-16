package commands

import (
	"context"
	"errors"
	"strings"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/host"
)

// loginUsage is how /login is spelled.
const loginUsage = "/login [provider]"

func registerLoginCommands(r *replCommandRegistry) {
	r.Register(ReplCommand{Name: "/account", Usage: "/account [use|default|reconnect|enable] [ID]", Summary: "choose a ChatGPT account for this chat or new chats", Run: replAccountCommand})
	r.Register(ReplCommand{
		Name:    "/login",
		Usage:   loginUsage,
		Summary: "sign in with a subscription (codex: a ChatGPT plan)",
		Run:     replLoginCommand,
	})
	r.Register(ReplCommand{
		Name:    "/logout",
		Usage:   "/logout [provider] [ID]",
		Summary: "sign out of the selected ChatGPT account",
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
	if device {
		return ReplCommandResult{Err: ctx.replyLine(appconfig.DeviceMigration)}
	}
	return textLogin(ctx, provider, flow, "", false)
}

func textLogin(ctx *ReplCommandContext, provider string, flow appconfig.LoginFlow, id string, enable bool) ReplCommandResult {
	acct, err := appconfig.RunTextLogin(ctx.operationContext(), flow, id, enable, func(line string) { _ = ctx.replyLine(line) }, host.BrowserOpener)
	if err != nil {
		return ReplCommandResult{Err: ctx.replyLine("sign-in failed: " + err.Error())}
	}
	if acct.PlanAccess && ctx.State != nil && (ctx.State.Settings.ChatGPTAccount == "" || ctx.State.Settings.ChatGPTAccount == acct.ID) {
		if err := ctx.State.SelectAccount(ctx.operationContext(), acct.ID); err != nil {
			return ReplCommandResult{Err: err}
		}
	}
	return ReplCommandResult{Err: ctx.replyLine(appconfig.SignedInNotice(provider, acct))}
}

func replAccountCommand(ctx *ReplCommandContext, args []string) ReplCommandResult {
	say := func(s string) ReplCommandResult { return ReplCommandResult{Err: ctx.replyLine(s)} }
	provider, err := appconfig.LoginProvider("")
	if err != nil {
		return say(err.Error())
	}
	if len(args) == 1 && ctx.Managed != nil {
		ctx.Managed.OpenLogin(provider, false)
		return ReplCommandResult{}
	}
	flow, err := appconfig.NewLoginFlow(provider)
	if err != nil {
		return say(err.Error())
	}
	list, err := flow.List()
	if err != nil {
		return say(err.Error())
	}
	if len(args) == 1 {
		current := ""
		if ctx.State != nil {
			current = ctx.State.Settings.ChatGPTAccount
		}
		for _, a := range list {
			if err := ctx.replyLine(appconfig.AccountLabel(a, current)); err != nil {
				return ReplCommandResult{Err: err}
			}
		}
		return say("Use /login for a new account or /account use ID to switch this chat, including its history")
	}
	if len(args) == 3 {
		for _, a := range list {
			if a.ID != args[2] {
				continue
			}
			switch args[1] {
			case "use":
				if !a.SignedIn || !a.PlanAccess {
					return say("Reconnect or enable plan access before switching accounts")
				}
				if err := ctx.State.SelectAccount(ctx.operationContext(), a.ID); err != nil {
					return say(err.Error())
				}
				return say("This chat now uses " + a.ID)
			case "default":
				if ctx.Managed != nil {
					return ReplCommandResult{Err: SetDefaultAccount(ctx.Managed, flow, a.ID)}
				}
				if err := flow.SetDefault(ctx.operationContext(), a.ID); err != nil {
					return say(err.Error())
				}
				return say("New chats will use " + a.ID)
			case "enable", "reconnect":
				if ctx.Managed != nil {
					ctx.Managed.StartLogin(flow, provider, a.ID, args[1] == "enable")
					return ReplCommandResult{}
				}
				return textLogin(ctx, provider, flow, a.ID, args[1] == "enable")
			}
		}
	}
	return say("usage: /account [use|default|reconnect|enable] [ID]")
}

// SetDefaultAccount waits for the account file lock off the UI thread.
func SetDefaultAccount(ui ManagedCommandUI, flow appconfig.LoginFlow, id string) error {
	return ui.StartSessionBackgroundWork("change default", func(ctx context.Context) ([]string, error) {
		return []string{"New chats will use " + id}, flow.SetDefault(ctx, id)
	})
}

func replLogoutCommand(ctx *ReplCommandContext, args []string) ReplCommandResult {
	if len(args) > 3 {
		return ReplCommandResult{Err: ctx.replyLine("usage: /logout [provider] [ID]")}
	}
	name, id := "", ""
	if len(args) >= 2 {
		name = args[1]
	}
	if len(args) == 3 {
		id = args[2]
	} else if ctx.State != nil {
		id = ctx.State.Settings.ChatGPTAccount
	}
	provider, err := appconfig.LoginProvider(name)
	if err != nil {
		return ReplCommandResult{Err: ctx.replyLine(err.Error())}
	}
	flow, err := appconfig.NewLoginFlow(provider)
	if err != nil {
		return ReplCommandResult{Err: ctx.replyLine(err.Error())}
	}
	if ctx.Managed != nil {
		return ReplCommandResult{Err: ctx.Managed.StartSessionBackgroundWork("sign-out", func(ctx context.Context) ([]string, error) {
			line, err := flow.Logout(ctx, provider, id)
			return []string{line}, err
		})}
	}
	line, err := flow.Logout(ctx.operationContext(), provider, id)
	if err != nil {
		line = "sign-out: " + err.Error()
	}
	return ReplCommandResult{Err: ctx.replyLine(line)}
}
