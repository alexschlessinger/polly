package tui

import (
	"context"
	"errors"
	"image"
	"strings"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/commands"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/llm"
	ui "github.com/metaspartan/gotui/v5"
)

const (
	loginBrowserButton = "Open browser again"
	loginCancelButton  = "Cancel"
)

type loginDialog struct {
	modal                             *replModal
	provider                          string
	state                             *engine.ConversationState
	running                           bool
	cancel                            context.CancelFunc
	browser                           appconfig.BrowserLogin
	url, callback, status, statusRole string
	focus, buttonsY                   int
	buttonsX                          [][2]int
}

func (r *managedREPL) OpenLogin(provider string, device bool) {
	if device {
		r.model.appendNoticeLine(appconfig.DeviceMigration)
		return
	}
	flow, err := appconfig.NewLoginFlow(provider)
	if err != nil {
		r.model.appendNoticeLine(err.Error())
		return
	}
	accounts, err := flow.List()
	if err != nil {
		r.model.appendNoticeLine(err.Error())
		return
	}
	if len(accounts) == 0 {
		r.StartLogin(flow, provider, "", false)
		return
	}
	current := ""
	if r.state != nil {
		current = r.state.Settings.ChatGPTAccount
	}
	var items []replModalItem
	for _, a := range accounts {
		label := appconfig.AccountLabel(a, current)
		if a.SignedIn && a.PlanAccess {
			items = append(items, replModalItem{label: "Use for this chat and its history · " + label, value: "use " + a.ID})
			if !a.Default {
				items = append(items, replModalItem{label: "Make default for new chats · " + label, value: "default " + a.ID})
			}
		}
		items = append(items, replModalItem{label: "Reconnect · " + label, value: "reconnect " + a.ID})
		if !a.PlanAccess {
			items = append(items, replModalItem{label: "Enable plan access · " + label, value: "enable " + a.ID})
		}
	}
	items = append(items, replModalItem{label: "Add a ChatGPT account or workspace", value: "add"})
	state := r.state
	r.openModal(&replModal{title: "ChatGPT accounts", width: 100, items: items, onSubmit: func(value string) {
		action, id, _ := strings.Cut(value, " ")
		switch action {
		case "use":
			if err := state.SelectAccount(context.Background(), id); err != nil {
				r.model.appendNoticeLine(err.Error())
				return
			}
			r.model.appendNoticeLine("This chat now uses " + id)
		case "default":
			if err := commands.SetDefaultAccount(r, flow, id); err != nil {
				r.model.appendNoticeLine(err.Error())
			}
		default:
			r.StartLogin(flow, provider, id, action == "enable")
		}
	}})
}

func (r *managedREPL) StartLogin(flow appconfig.LoginFlow, provider, id string, enable bool) {
	m := r.model
	d := &loginDialog{provider: provider, state: r.state}
	d.modal = &replModal{title: "Sign in to " + provider, width: 94, login: d, onCancel: func() { m.appendNoticeLine("sign-in cancelled") }}
	r.openModal(d.modal)
	ctx, cancel := context.WithCancel(d.state.SessionContext())
	d.running, d.cancel = true, cancel
	if !r.background(func() {
		stop := context.AfterFunc(r.work.ctx, cancel)
		defer stop()
		defer cancel()
		// Opening the listener can wait for another process to finish a
		// credential update. Keep both preparation and the callback off the UI.
		l, err := flow.Browser(ctx, id, enable, 0)
		var acct llm.Account
		if err == nil {
			defer l.Close()
			if !r.postUI(ctx, func() {
				m.mu.Lock()
				defer m.mu.Unlock()
				if ctx.Err() != nil || m.modal != d.modal && m.pendingModal != d.modal {
					return
				}
				d.browser, d.url, d.callback = l, l.URL(), l.Callback()
				if !appconfig.RemoteShell() && r.openURL != nil {
					if err := r.openURL(d.url); err != nil {
						d.setStatus("Open the link in your browser", "muted")
					}
				}
			}) {
				return
			}
			acct, err = l.Wait(ctx)
		}
		r.postUI(r.work.ctx, func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.modal == d.modal || m.pendingModal == d.modal {
				r.finishLogin(m, d, acct, err)
			}
		})
	}) {
		d.stop()
		r.finishLogin(m, d, llm.Account{}, errors.New("the workspace is closing"))
	}
}

// finishLogin ends the dialog on a sign-in, or shows why one stopped.
// Caller holds m.mu.
func (r *managedREPL) finishLogin(m *replModel, d *loginDialog, acct llm.Account, err error) {
	d.running, d.cancel = false, nil
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, llm.ErrLoginClosed) {
			return
		}
		d.setStatus("sign-in failed: "+err.Error(), "err")
		return
	}
	r.removeModalLocked(m, d.modal)
	if acct.PlanAccess && d.state != nil && d.state.Agent != nil && (d.state.Settings.ChatGPTAccount == "" || d.state.Settings.ChatGPTAccount == acct.ID) {
		if err := d.state.SelectAccount(d.state.SessionContext(), acct.ID); err != nil {
			m.appendNoticeLine(err.Error())
		}
	}
	m.appendNoticeLine(appconfig.SignedInNotice(d.provider, acct))
}

// stop ends a running sign-in; closing the dialog calls it.
func (d *loginDialog) stop() {
	if d.cancel != nil {
		d.cancel()
		d.cancel = nil
	}
	if d.browser != nil {
		d.browser.Close()
	}
	d.running = false
}

func (d *loginDialog) setStatus(text, role string) {
	d.status, d.statusRole = text, role
}

// buttons are the dialog's buttons for the sign-in in progress.
func (d *loginDialog) buttons() []string {
	if appconfig.RemoteShell() || !d.running || d.url == "" {
		return []string{loginCancelButton}
	}
	return []string{loginBrowserButton, loginCancelButton}
}

func (r *managedREPL) handleLoginEvent(d *loginDialog, e ui.Event) bool {
	if e.Type == ui.MouseEvent {
		r.handleLoginMouse(d, e)
		return true
	}
	buttons := d.buttons()
	d.focus = min(d.focus, len(buttons)-1)
	switch e.ID {
	case "<Escape>":
		r.dismissModal()
	case "<Right>", "<Tab>":
		d.focus = (d.focus + 1) % len(buttons)
	case "<Left>", "<S-Tab>", "<Backtab>":
		d.focus = (d.focus + len(buttons) - 1) % len(buttons)
	case "<Enter>":
		r.pressLoginButton(d, buttons[d.focus])
	}
	return true
}

func (r *managedREPL) handleLoginMouse(d *loginDialog, e ui.Event) {
	mouse, ok := e.Payload.(ui.Mouse)
	if !ok || e.ID != "<MouseLeft>" {
		return
	}
	point := image.Pt(mouse.X, mouse.Y)
	if !d.modal.bounds.Empty() && !point.In(d.modal.bounds) {
		r.dismissModal()
		return
	}
	origin := d.modal.bounds.Min.Add(image.Pt(1, 1))
	local := point.Sub(origin)
	if local.Y != d.buttonsY {
		return
	}
	if i, ok := hitDialogButton(d.buttonsX, local.X); ok {
		buttons := d.buttons()
		if i < len(buttons) {
			d.focus = i
			r.pressLoginButton(d, buttons[i])
		}
	}
}

// pressLoginButton runs one of the dialog's buttons.
func (r *managedREPL) pressLoginButton(d *loginDialog, label string) {
	switch label {
	case loginBrowserButton:
		if d.url == "" || r.openURL == nil {
			return
		}
		if err := r.openURL(d.url); err != nil {
			d.setStatus("no browser opened ("+err.Error()+"); open the address yourself", "err")
		} else {
			d.setStatus("the browser is opening the page again", "muted")
		}
	case loginCancelButton:
		r.dismissModal()
	}
}

// text renders the dialog for a frame of maxRows rows at modalWidth.
func (d *loginDialog) text(maxRows, modalWidth int) string {
	inner := max(20, modalWidth-2)
	var lines []string
	add := func(text, role, mod string) {
		for _, row := range wrapModalText(text, inner) {
			lines = append(lines, style.Styled(row, role, mod))
		}
	}
	if d.running && d.url == "" {
		add("Preparing sign-in…", "muted", "")
	} else if d.running {
		if appconfig.RemoteShell() {
			add(appconfig.ForwardInstructions(d.callback), "muted", "")
		}
		add("Open this link in your browser within 10 minutes", "", "")
		add(d.url, "accent", "")
		add("Waiting for the browser to come back to "+d.callback+"…", "muted", "")
	}
	lines = append(lines, "")
	if d.status != "" {
		add(d.status, d.statusRole, "")
		lines = append(lines, "")
	}
	d.buttonsY = len(lines)
	lines = append(lines, d.buttonRow())
	help := "Tab next · Enter press · Esc cancel"
	lines = append(lines, "", centeredModalHelper(help, modalWidth))
	return strings.Join(lines, "\n")
}

// buttonRow draws the buttons and records where for the mouse.
func (d *loginDialog) buttonRow() string {
	row, spans := renderDialogButtons(d.buttons(), d.focus)
	d.buttonsX = spans
	return row
}
