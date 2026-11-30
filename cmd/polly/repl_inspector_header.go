package main

import (
	"image"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/swarm"
	rw "github.com/mattn/go-runewidth"
)

type inspectorHeaderLayout struct {
	text    string
	buttons []inspectorButton
	rows    int
}

// The header owns both its visible spans and their click targets. Its measured
// height is also the transcript's origin, including after search.
type inspectorHeaderBuilder struct {
	width, col int
	origin     image.Point
	lines      []string
	buttons    []inspectorButton
}

func (b *inspectorHeaderBuilder) newline() {
	b.lines = append(b.lines, "")
	b.col = 0
}

func (b *inspectorHeaderBuilder) write(text, color, modifier, action string) {
	if b.col >= b.width {
		return
	}
	if len(b.lines) == 0 {
		b.newline()
	}
	text = rw.Truncate(text, max(0, b.width-b.col), "…")
	cols := rw.StringWidth(text)
	if cols == 0 {
		return
	}
	row := len(b.lines) - 1
	b.lines[row] += style.Styled(text, color, modifier)
	if action != "" {
		at := b.origin.Add(image.Pt(b.col, row))
		rect := image.Rect(at.X, at.Y, at.X+cols, at.Y+1)
		// Adjacent spans with one action are one control, so a title and its
		// back chevron share a hitbox.
		if n := len(b.buttons); n > 0 && b.buttons[n-1].action == action && b.buttons[n-1].rect.Min.Y == at.Y && b.buttons[n-1].rect.Max.X == at.X {
			b.buttons[n-1].rect.Max.X = rect.Max.X
		} else {
			b.buttons = append(b.buttons, inspectorButton{rect, action})
		}
	}
	b.col += cols
}

func (b *inspectorHeaderBuilder) item(text, color, modifier, action string) {
	if b.col > 0 {
		if b.col+1+rw.StringWidth(text) > b.width {
			b.newline()
		} else {
			b.write(" ", "", "", "")
		}
	}
	b.write(text, color, modifier, action)
}

// link adds a clickable word: accent when enabled, muted and inert when not,
// and the attention color when it is the action the row exists for.
func (b *inspectorHeaderBuilder) link(label, action string, enabled, selected bool) {
	color, modifier := "accent", ""
	if !enabled {
		color, action = "muted", ""
	} else if selected {
		color, modifier = "active", "bold"
	}
	b.item(label, color, modifier, action)
}

func (b *inspectorHeaderBuilder) inlineLink(label, action string, enabled, selected bool) {
	color, modifier := "accent", ""
	if !enabled {
		color, action = "muted", ""
	} else if selected {
		color, modifier = "active", "bold"
	}
	b.write(label, color, modifier, action)
}

func (b *inspectorHeaderBuilder) rule() {
	if b.width <= 0 {
		return
	}
	b.newline()
	b.write(strings.Repeat("─", b.width), "muted", "", "")
}

type inspectorHeaderAction struct {
	label, action     string
	enabled, selected bool
}

// title renders a single-line title with optional right-aligned muted status.
func (b *inspectorHeaderBuilder) title(name, right string) {
	b.newline()
	rightW := rw.StringWidth(right)
	if rightW > 0 && b.width-rightW-2 >= 4 {
		room := b.width - rightW - 2
		b.write(rw.Truncate(name, room, "…"), "accent", "bold", "parent")
		b.write(strings.Repeat(" ", max(2, b.width-rightW-b.col)), "", "", "")
		b.write(right, "muted", "", "")
		return
	}
	b.write(rw.Truncate(name, max(1, b.width), "…"), "accent", "bold", "parent")
}

// agentTitle renders the strictly 1-line single-agent header:
// "‹ Name · Action      status"
// It never wraps onto a second content row; on narrow panes the name truncates
// first, then the right-aligned status yields so actions stay reachable.
func (b *inspectorHeaderBuilder) agentTitle(name string, actions []inspectorHeaderAction, status, statusColor string, warn bool) {
	b.newline()
	if b.width <= 0 {
		return
	}
	const backPrefix = "‹ "
	const backWidth = 2

	actionsWidth := 0
	for _, a := range actions {
		actionsWidth += 3 + rw.StringWidth(a.label) // " · " + label
	}
	statusWidth := rw.StringWidth(status)
	showStatus := statusWidth > 0 && b.width-actionsWidth-statusWidth-2 >= backWidth+2
	reserved := actionsWidth
	if showStatus {
		reserved += statusWidth + 2
	}
	if b.width-reserved >= backWidth+1 {
		nameRoom := b.width - reserved - backWidth
		b.write(backPrefix, "accent", "bold", "parent")
		b.write(rw.Truncate(name, nameRoom, "…"), "accent", "bold", "parent")
		for _, a := range actions {
			b.write(" · ", "muted", "", "")
			b.inlineLink(a.label, a.action, a.enabled, a.selected)
		}
		if showStatus {
			pad := max(2, b.width-statusWidth-b.col)
			b.write(strings.Repeat(" ", pad), "", "", "")
			text, clock := splitWarnedTail(status, warn)
			b.write(text, statusColor, "", "")
			b.write(clock, "active", "", "")
		}
		return
	}
	// Very narrow pane: keep the back target on row 0 and fit actions inline.
	if b.width >= backWidth+1 {
		b.write(backPrefix+"…", "accent", "bold", "parent")
	} else {
		b.write("‹", "accent", "bold", "parent")
	}
	for _, a := range actions {
		need := 3 + rw.StringWidth(a.label)
		if b.col+need > b.width {
			break
		}
		b.write(" · ", "muted", "", "")
		b.inlineLink(a.label, a.action, a.enabled, a.selected)
	}
}

func (b *inspectorHeaderBuilder) agentsHeader(entries map[string]agentsInspectorEntry) {
	b.newline()
	if b.width <= 0 {
		return
	}
	b.write("Agents", "code", "bold", "")
	parts := agentsHeaderSummary(entries)
	if len(parts) == 0 {
		return
	}
	summaryWidth := 0
	for n, part := range parts {
		if n > 0 {
			summaryWidth += 3 // " · "
		}
		summaryWidth += rw.StringWidth(part.text)
	}
	if b.col+2+summaryWidth > b.width {
		return
	}
	b.write(strings.Repeat(" ", b.width-summaryWidth-b.col), "", "", "")
	for n, part := range parts {
		if n > 0 {
			b.write(" · ", "muted", "", "")
		}
		b.write(part.text, part.color, "", "")
	}
}

func (b *inspectorHeaderBuilder) layout(height int) inspectorHeaderLayout {
	rows := min(max(0, height), len(b.lines))
	bounds := image.Rectangle{Min: b.origin, Max: b.origin.Add(image.Pt(b.width, rows))}
	buttons := make([]inspectorButton, 0, len(b.buttons))
	for _, button := range b.buttons {
		if !button.rect.Empty() && button.rect.In(bounds) {
			buttons = append(buttons, button)
		}
	}
	return inspectorHeaderLayout{strings.Join(b.lines[:rows], "\n"), buttons, rows}
}

// Called during paint with no model locks held. Availability comes from the
// owning runtime, never the display projection, and does not activate a runtime.
func (r *managedREPL) inspectorHeader(width, height, x, y int) inspectorHeaderLayout {
	w := r.workspace()
	i := &w.inspector
	b := inspectorHeaderBuilder{width: max(0, width), origin: image.Pt(x, y)}
	root := r.visibleTab()
	isRoot := r.targetsVisibleTab(i.target)

	if i.searching {
		// Search temporarily replaces the 1-line header above the rule.
		b.newline()
		b.write("Find: ", "accent", "", "")
		hint := "  Enter find · Esc cancel"
		room := width - b.col - 1
		if room-rw.StringWidth(hint) >= 8 {
			room -= rw.StringWidth(hint)
		} else {
			hint = ""
		}
		b.write(rw.TruncatePrefix(i.searchInput.text(), max(0, room), "…")+"▏", "", "", "")
		b.write(hint, "muted", "", "")
		b.rule()
		return b.layout(height)
	}

	switch {
	case i.target.kind == agentsViewKind:
		var entries map[string]agentsInspectorEntry
		if state := w.viewState(i.target); state.agents != nil && state.agents.entries != nil {
			entries = state.agents.entries
		} else {
			entries = r.agentsInspectorEntries()
		}
		b.agentsHeader(entries)
		b.rule()

	case i.target.kind == swarmViewKind:
		sep := func() {
			if b.col > 0 {
				b.write(" ·", "muted", "", "")
			}
		}
		b.newline()
		if p, ok := r.parentPresentation(root); ok {
			b.item(p.Display, "muted", "", "")
			sep()
		}
		b.link("Agents", "swarm_agents", true, false)
		for _, name := range swarmInspectorSections {
			sep()
			b.link(name, "swarm_"+name, true, i.target.item == name)
		}
		b.rule()

	case i.target.kind == conversationViewKind && !isRoot:
		name := i.target.session.Name
		if i.current != nil && i.current.info != nil && i.current.info.Metadata != nil {
			name = sessions.DisplayLabel(i.current.info.Metadata)
		}
		if name == "" {
			name = "Conversation"
		}
		owner := r.rootTab(root)
		if snapshot := owner.swarmSnapshot; snapshot != nil && snapshot.Members[i.target.session.ID] != nil {
			member := snapshot.Members[i.target.session.ID]
			owner.model.mu.Lock()
			approval := owner.model.memberNeedsApproval(member.ID)
			owner.model.mu.Unlock()
			canControl := r.inspectedSwarm(i.target) != nil
			busy := agentExecutionBusy(snapshot, member)
			var actions []inspectorHeaderAction
			if canControl && busy && member.Control != swarm.MemberControlStopped {
				actions = append(actions, inspectorHeaderAction{"Stop", "stop", true, false})
			}
			if canControl && !busy && member.Control == swarm.MemberControlStopped {
				actions = append(actions, inspectorHeaderAction{"Resume", "resume", true, false})
			}
			if canControl && approval {
				actions = append(actions, inspectorHeaderAction{"Approve", "review", true, true})
			}
			p := swarmMemberActivity(snapshot, member)
			status, warn := agentPanelStatus(snapshot, member, p, owner.swarmActivities[member.ID], approval, time.Now())
			statusColor := "muted"
			if approval || p.Attention {
				statusColor = "active"
			}
			b.agentTitle(name, actions, status, statusColor, warn)
		} else {
			busy, canceling, approval := false, false, false
			outcome := turnOutcomeNone
			if tab := r.inspectionTab(i.target); tab != nil && tab != root {
				m := tab.model
				m.mu.Lock()
				busy, canceling, approval = m.busy, m.canceling, m.approval != nil
				outcome = m.lastOutcome
				m.mu.Unlock()
			} else if i.current != nil && i.current.model != nil {
				outcome = i.current.model.lastOutcome
			}
			var actions []inspectorHeaderAction
			if busy {
				actions = append(actions, inspectorHeaderAction{"Stop", "stop", !canceling, false})
			}
			if approval {
				actions = append(actions, inspectorHeaderAction{"Approve", "review", true, true})
			}
			status := ""
			statusColor := "muted"
			switch {
			case r.heldElsewhere(i.target):
				status = "read-only"
			case approval:
				status, statusColor = "approval", "active"
			case busy:
				status = "running"
			case outcome != turnOutcomeNone:
				status = turnOutcomeLabel(outcome)
			case i.current != nil && i.current.info != nil && i.current.info.Metadata != nil && i.current.info.Metadata.SpawnOutcome != "":
				status = agentShortPresentationStatus(spawnOutcomeState(i.current.info.Metadata.SpawnOutcome), false)
			}
			b.agentTitle(name, actions, status, statusColor, false)
		}
		b.rule()

	case i.target.kind == conversationViewKind && isRoot:
		name := i.target.session.Name
		if i.current != nil && i.current.info != nil && i.current.info.Metadata != nil {
			name = sessions.DisplayLabel(i.current.info.Metadata)
		}
		if name == "" {
			name = "Conversation"
		}
		right := ""
		if p, ok := r.parentPresentation(root); ok && tabHasSwarm(root) && parentInformative(p) {
			right = p.Display
		}
		b.title(name, right)
		b.rule()
	}

	return b.layout(height)
}
