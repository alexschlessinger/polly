package tui

import (
	"context"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/commands"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/panes"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/llm"
)

// Commands as questions (see repl_pane_ask.go): /help lists what can be typed
// after a slash, and the row chosen is typed for the user: a command that
// needs nothing more runs, and one that needs an argument waits in the
// composer for it. /title asks for the title, and /model lists the
// provider's models. The host's list asks where there is one, and polly's
// own otherwise.

// The host's questions about commands.
const (
	askCommands = "commands"
	askTitle    = "title"
	askModels   = "models"
)

// The rows of those lists that are not a command, a skill or a model.
const (
	pickHelpPage  = "help"
	pickSetupForm = "setup"
	pickSkill     = "skill:"
)

// modelCatalogTime bounds loading the models to list.
const modelCatalogTime = 15 * time.Second

// pickCommandInHost lists the commands and skills and types the one chosen.
// False means nobody could ask, and the caller shows the help page. Caller
// holds the visible model's lock.
func (r *managedREPL) PickCommandInHost() bool {
	if r.hostAsking(askCommands) {
		return true // The list is up already.
	}
	registry := commands.DefaultReplCommands
	var choices []panes.Choice
	commands := slices.Clone(registry.Commands)
	sort.Slice(commands, func(i, j int) bool { return commands[i].Name < commands[j].Name })
	for _, cmd := range commands {
		if cmd.Hidden {
			continue
		}
		choices = append(choices, panes.Choice{
			ID:       cmd.Name,
			Title:    cmd.Usage,
			Subtitle: cmd.Summary,
			Detail:   strings.Join(cmd.Aliases, " "),
			Icon:     panes.IconCommand,
		})
	}
	if catalog := r.composerCatalog(); catalog != nil {
		for _, skill := range catalog.List() {
			// A skill a command activates is listed as that command.
			if _, reserved := registry.Get("/" + skill.Name); reserved || skill.Command != "" {
				continue
			}
			choices = append(choices, panes.Choice{
				ID:       pickSkill + skill.Name,
				Title:    "/" + skill.Name,
				Subtitle: style.Truncate(strings.Join(strings.Fields(skill.Description), " "), pickTitleWidth),
				Detail:   "skill",
				Icon:     panes.IconSkill,
			})
		}
	}
	choices = append(choices, panes.Choice{ID: pickHelpPage, Title: "Keys and the full help", Subtitle: "open the help page in polly", Icon: panes.IconPage})
	return r.ask(panes.Question{Title: "Polly commands", Hint: "Filter commands and skills", Choices: choices}, askCommands, func(answer panes.Answer) {
		r.model.mu.Lock()
		defer r.model.mu.Unlock()
		switch skill, isSkill := strings.CutPrefix(answer.ID, pickSkill); {
		case !answer.Given:
		case answer.ID == pickHelpPage:
			if !r.dialogBusy() {
				r.OpenHelp(registry.HelpLines(), "Help")
			}
		case isSkill:
			// A skill is named at the start of the prompt it is for.
			r.model.ed.SetText("/" + skill + " " + r.model.ed.Text())
		default:
			if cmd, ok := registry.Get(answer.ID); ok {
				r.typeCommandLocked(cmd)
			}
		}
	})
}

// typeCommandLocked does what typing a command chosen from a list would: one
// that needs an argument waits in the composer for it, and any other runs as
// Enter would run it, leaving a draft where it was. Caller holds the visible
// model's lock.
func (r *managedREPL) typeCommandLocked(cmd commands.ReplCommand) {
	m := r.model
	draft := m.ed.Text()
	drafted := strings.TrimSpace(draft) != ""
	if strings.Contains(cmd.Usage, "<") {
		if drafted {
			// The draft is not this command's argument, and is not thrown away.
			m.appendNoticeLine("usage: " + cmd.Usage)
			return
		}
		m.ed.SetText(cmd.Name + " ")
		return
	}
	m.ed.SetText(cmd.Name)
	r.submitComposerLocked()
	if drafted {
		m.ed.SetText(draft)
	}
}

// editTitle is /title with nothing after it: the visible session's title, for
// the user to change. Caller holds the visible model's lock.
func (r *managedREPL) EditTitle() {
	tab := r.visibleTab()
	if tab == nil || r.hostAsking(askTitle) {
		return
	}
	title := r.model.status.title
	r.ask(panes.Question{Title: "Session title", Hint: "A title for this session", Text: true, Value: title, Confirm: "Save title"}, askTitle, func(answer panes.Answer) {
		if !answer.Given || strings.TrimSpace(answer.Text) == "" || !slices.Contains(r.tabs, tab) {
			return // Declined, or the session closed while the question was up.
		}
		tab.model.mu.Lock()
		defer tab.model.mu.Unlock()
		r.runOrQueueCommandOn(tab, "/title "+answer.Text)
	})
}

// runOrQueueCommandOn runs line against tab when idle, or queues it behind an
// active turn so non-busySafe commands never mutate state.settings mid-turn.
// Caller holds tab.model.mu.
func (r *managedREPL) runOrQueueCommandOn(tab *replTab, line string) {
	if tab.model.busy {
		tab.model.queue = append(tab.model.queue, queuedREPLInput{text: line})
		tab.model.appendQueuedInput(&tab.model.queue[len(tab.model.queue)-1])
		return
	}
	r.runCommandOn(tab, line)
}

// pickModelInHost is /model: the models the session's provider offers, for
// this session to switch to, with the setup form one row away. False means
// there is no list to show, and the caller opens the form. Caller holds the
// visible model's lock.
func (r *managedREPL) PickModelInHost() bool {
	if r.hostAsking(askModels) {
		return true // The list is up already.
	}
	tab, state := r.visibleTab(), r.state
	if tab == nil || state == nil || state.Agent == nil || r.work == nil {
		return false
	}
	current := state.Settings.Model
	provider, _, routed := strings.Cut(current, "/")
	if !routed {
		return false
	}
	agent, target := state.Agent, r.browserTarget(provider, "")
	// The form is what the list falls back to, whatever goes wrong.
	form := func() {
		r.model.mu.Lock()
		defer r.model.mu.Unlock()
		if r.model == tab.model && !r.dialogBusy() {
			r.OpenSetupForm()
		}
	}
	return r.background(func() {
		ctx, cancel := context.WithTimeout(r.work.ctx, modelCatalogTime)
		defer cancel()
		catalog, err := agent.ListModels(ctx, target, false)
		r.postUI(r.work.ctx, func() {
			choices := modelChoices(provider, current, catalog)
			if err != nil || len(choices) == 0 {
				form()
				return
			}
			choices = append(choices, panes.Choice{ID: pickSetupForm, Title: "Setup…", Subtitle: "provider, keys and launch defaults", Icon: panes.IconSetup})
			r.model.mu.Lock()
			asked := r.model == tab.model && r.ask(panes.Question{Title: "Model for this session", Hint: "Filter " + provider + " models", Choices: choices}, askModels, func(answer panes.Answer) {
				switch {
				case answer.Given && answer.ID == pickSetupForm:
					form()
				case answer.Given && slices.Contains(r.tabs, tab):
					tab.model.mu.Lock()
					defer tab.model.mu.Unlock()
					r.runOrQueueCommandOn(tab, "/set model "+answer.ID)
				}
			})
			r.model.mu.Unlock()
			if !asked {
				form()
			}
		})
	})
}

// modelChoices is the rows of the models list: the models the catalog does
// not rule out for text and tools, as the setup form suggests them, each
// under the name /set takes.
func modelChoices(provider, current string, catalog llm.ModelCatalog) []panes.Choice {
	var choices []panes.Choice
	for _, info := range catalog.Models {
		base, effective := info.ModelCapabilities, info.EffectiveCapabilities("")
		if !textTools(base) && !textTools(effective) && (textToolsRuledOut(base) || textToolsRuledOut(effective)) {
			continue
		}
		choice := panes.Choice{ID: provider + "/" + info.ID, Title: info.ID}
		if info.Name != "" && info.Name != info.ID {
			choice.Subtitle = info.Name
		}
		if choice.ID == current {
			choice.Detail = "current"
		}
		choices = append(choices, choice)
	}
	sort.Slice(choices, func(i, j int) bool { return choices[i].ID < choices[j].ID })
	// One row is kept for the setup form.
	return choices[:min(len(choices), 1999)]
}
