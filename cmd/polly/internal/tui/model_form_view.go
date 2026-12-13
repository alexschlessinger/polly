package tui

import (
	"cmp"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/commands"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"image"
	"slices"
	"strconv"
	"strings"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	rw "github.com/mattn/go-runewidth"
)

// The setup form docks in the composer's place under the rule, without a
// border: a title row with the form's scope and its key hints, then one row
// per field — caret, label, value, and a muted note in the right-hand column.

const (
	formPad           = 1  // cells of padding at each side
	formCaretW        = 2  // "› " on the focused row
	formLabelW        = 10 // label column, its gap included
	formNoteGap       = 3  // least space between a value and its note
	formMinNote       = 8  // a note with less room is dropped, not stubbed
	formMinTranscript = 3  // transcript rows a docked form leaves above it
)

// formValueX is the cell where field values start.
const formValueX = formPad + formCaretW + formLabelW

// dockedFormRows is how many rows the open setup form or question takes in the
// composer's place in a w×h terminal, 0 when neither is open. Caller holds
// m.mu.
func (m *replModel) dockedFormRows(w, h, statusRows int) int {
	if m.modal == nil {
		return 0
	}
	maxRows := dockedFormMaxRows(h, statusRows)
	switch {
	case m.modal.modelForm != nil:
		return strings.Count(m.modal.modelForm.text(maxRows, w), "\n") + 1
	case m.modal.ask != nil:
		return strings.Count(m.modal.ask.text(maxRows, w), "\n") + 1
	}
	return 0
}

// dockedFormMaxRows leaves the status bar, the rule, and a few transcript
// rows above the form.
func dockedFormMaxRows(h, statusRows int) int {
	return max(1, h-statusRows-1-formMinTranscript)
}

type formHitKind int

const (
	hitField formHitKind = iota // focus field n
	hitCycle                    // step the focused field back (n < 0) or on
	hitApply
)

// formHit is a click target in form coordinates: x from the form's left
// edge, y its row.
type formHit struct {
	rect image.Rectangle
	kind formHitKind
	n    int
}

// hitAt is the target under p. Targets added later sit on earlier ones, so
// the last match wins.
func (f *modelForm) hitAt(p image.Point) (formHit, bool) {
	for i := len(f.hits) - 1; i >= 0; i-- {
		if p.In(f.hits[i].rect) {
			return f.hits[i], true
		}
	}
	return formHit{}, false
}

func (f *modelForm) hit(kind formHitKind, n, x0, y, x1 int) {
	if x1 > x0 {
		f.hits = append(f.hits, formHit{rect: image.Rect(x0, y, x1, y+1), kind: kind, n: n})
	}
}

// formSpan is one styled piece of a form row.
type formSpan struct{ text, role, mod string }

func spansWidth(spans []formSpan) int {
	n := 0
	for _, s := range spans {
		n += rw.StringWidth(appconfig.MetadataDisplayText(s.text, false))
	}
	return n
}

func mutedSpans(spans []formSpan) []formSpan {
	out := make([]formSpan, len(spans))
	for i, s := range spans {
		out[i] = formSpan{s.text, "muted", ""}
	}
	return out
}

func mutedNote(text string) []formSpan {
	if text == "" {
		return nil
	}
	return []formSpan{{text, "muted", ""}}
}

// fitSpans renders spans in at most limit cells. The span that crosses the
// limit ends in an ellipsis and the rest are dropped.
func fitSpans(spans []formSpan, limit int) (string, int) {
	var b strings.Builder
	used := 0
	for _, s := range spans {
		text := appconfig.MetadataDisplayText(s.text, false)
		w := rw.StringWidth(text)
		if used+w > limit {
			text = rw.Truncate(text, max(0, limit-used), "…")
			b.WriteString(style.Styled(text, s.role, s.mod))
			return b.String(), used + rw.StringWidth(text)
		}
		b.WriteString(style.Styled(text, s.role, s.mod))
		used += w
	}
	return b.String(), used
}

// formLine lays out a row width cells wide: left from the padding, note
// right-aligned against the far padding. The note gives way to the left
// side, and is dropped when it would get fewer than formMinNote cells.
// noteX is the note's first cell, -1 when dropped.
func formLine(width int, left, note []formSpan) (string, int) {
	inner := max(1, width-2*formPad)
	noteW := spansWidth(note)
	if noteW > 0 {
		room := inner - spansWidth(left) - formNoteGap
		if room < min(noteW, formMinNote) {
			noteW = 0
		} else {
			noteW = min(noteW, room)
		}
	}
	limit := inner
	if noteW > 0 {
		limit = inner - noteW - formNoteGap
	}
	text, used := fitSpans(left, limit)
	row := strings.Repeat(" ", formPad) + text
	if noteW == 0 {
		return row, -1
	}
	noteText, w := fitSpans(note, noteW)
	gap := inner - used - w
	return row + strings.Repeat(" ", gap) + noteText, formPad + used + gap
}

func (f *modelForm) text(maxRows, width int) string {
	f.hits = f.hits[:0]
	if f.modal != nil {
		// The form owns its click targets and says everything on its rows.
		f.modal.titleNotice = ""
		f.modal.visible = 0
	}
	f.syncContextLimit()
	return strings.Join(f.setupRows(maxRows, width), "\n")
}

// titleRow names the form, or the error that stopped Apply, with the key
// hints on the right; "apply" is a link.
func (f *modelForm) titleRow(width, y int) string {
	left := []formSpan{{"Setup", "", "bold"}}
	if f.err != "" {
		left = append(left, formSpan{"  " + f.err, "err", ""})
	}
	room := max(1, width-2*formPad) - spansWidth(left) - formNoteGap
	for _, pairs := range hintVariants(f.keyHints()) {
		hints, applyAt, applyW := hintSpans(pairs, f.changed())
		if spansWidth(hints) > room {
			continue
		}
		row, x := formLine(width, left, hints)
		if x >= 0 && applyAt >= 0 {
			f.hit(hitApply, 0, x+applyAt, y, x+applyAt+applyW)
		}
		return row
	}
	row, _ := formLine(width, left, nil)
	return row
}

func (f *modelForm) keyHints() [][2]string {
	var hints [][2]string
	if f.focus == formFieldModel {
		hints = append(hints, [2]string{"Tab", "complete"})
	}
	return append(hints, [2]string{"Enter", "apply"}, [2]string{"Esc", "cancel"})
}

// hintVariants are the hint lists to try, longest first: the leading hints
// give way one by one, and Enter apply outlasts Esc cancel.
func hintVariants(hints [][2]string) [][][2]string {
	var out [][][2]string
	for k := 0; k+1 < len(hints); k++ {
		out = append(out, hints[k:])
	}
	return append(out, hints[len(hints)-2:len(hints)-1])
}

// hintSpans renders key hints like style.KeyHints: the key in the text
// color, its verb muted, middle dots between. The apply verb is a link,
// bold while Apply would change something. applyAt is the offset of the
// apply pair, -1 when absent.
func hintSpans(pairs [][2]string, changed bool) (spans []formSpan, applyAt, applyW int) {
	applyAt, at := -1, 0
	for i, p := range pairs {
		if i > 0 {
			spans = append(spans, formSpan{" · ", "muted", ""})
			at += 3
		}
		verb := formSpan{" " + p[1], "muted", ""}
		w := rw.StringWidth(p[0]) + 1 + rw.StringWidth(p[1])
		if p[1] == "apply" {
			verb.role = "accent"
			if changed {
				verb.mod = "bold"
			}
			applyAt, applyW = at, w
		}
		spans = append(spans, formSpan{p[0], "", ""}, verb)
		at += w
	}
	return spans, applyAt, applyW
}

// cycles reports whether Left and Right step field n through its values.
func (f *modelForm) cycles(n int) bool {
	switch n {
	case formFieldProvider, formFieldThinking, formFieldTheme, formFieldSandbox:
		return true
	}
	return false
}

// setupRows lays out the form: the title, then a row per field. A short
// terminal drops the blank rows first, then shows the fields around focus.
func (f *modelForm) setupRows(maxRows, width int) []string {
	fields := []int{formFieldProvider, formFieldModel, formFieldKey, formFieldContext, formFieldEndpoint, formFieldThinking, formFieldTheme, formFieldSandbox}
	rows := []string{f.titleRow(width, 0)}
	room := max(1, maxRows) - 1
	roomy := room >= len(fields)+2
	if roomy {
		rows = append(rows, "")
		room -= 2
	}
	start := 0
	if room < len(fields) {
		start = max(0, min(f.focus-room/2, len(fields)-room))
	}
	for _, n := range fields[start:min(len(fields), start+room)] {
		rows = append(rows, f.fieldRow(width, len(rows), n))
	}
	if roomy {
		rows = append(rows, "")
	}
	return rows
}

// fieldRow is one field: caret, label, value, note. A focused cycler shows
// its arrows, and they step it when clicked.
func (f *modelForm) fieldRow(width, y, n int) string {
	label, value, note := f.field(n, max(1, width-formValueX-formPad))
	caret, name := formSpan{"  ", "", ""}, formSpan{rw.FillRight(label, formLabelW), "", ""}
	focused := f.focus == n
	if focused {
		caret = formSpan{"› ", "accent", "bold"}
		name.role, name.mod = "accent", "bold"
	}
	row, _ := formLine(width, append([]formSpan{caret, name}, value...), note)
	f.hit(hitField, n, 0, y, width)
	if focused && f.cycles(n) {
		end := formValueX + spansWidth(value)
		f.hit(hitCycle, -1, formValueX, y, formValueX+2)
		f.hit(hitCycle, 1, end-2, y, end)
	}
	return row
}

func cycler(value string, focused bool) []formSpan {
	if !focused {
		return []formSpan{{value, "", ""}}
	}
	return []formSpan{{"‹ ", "accent", ""}, {value, "", ""}, {" ›", "accent", ""}}
}

// position is a focused cycler's note: where its value sits in the list.
func position(values []string, value string, focused bool) []formSpan {
	i := slices.Index(values, value)
	if !focused || i < 0 || len(values) < 2 {
		return nil
	}
	return mutedNote(fmt.Sprintf("%d of %d", i+1, len(values)))
}

// field is field n's label, value, and note; width bounds an editor's text.
func (f *modelForm) field(n, width int) (string, []formSpan, []formSpan) {
	focused := f.focus == n
	switch n {
	case formFieldProvider:
		return "Provider", cycler(f.provider, focused), position(appconfig.ValidModelProviders, f.provider, focused)
	case formFieldModel:
		var value []formSpan
		switch {
		case focused:
			value = []formSpan{{formEditorText(&f.model, false, width), "", ""}}
			if f.model.Cursor() == len(f.model.Runes()) {
				value = append(value, formSpan{f.completionShadow(), "muted", "dim"})
			}
		case strings.TrimSpace(f.model.Text()) == "":
			value = []formSpan{{"not set", "muted", ""}}
		default:
			value = []formSpan{{f.model.Text(), "", ""}}
		}
		return "Model", value, mutedNote(cmp.Or(f.modelPricing(), f.status))
	case formFieldKey:
		return f.keyField(focused, width)
	case formFieldContext:
		value, note := f.contextField(focused, width)
		return "Context", value, note
	case formFieldEndpoint:
		value := []formSpan{{f.endpoint.Text(), "", ""}}
		if focused {
			value = []formSpan{{formEditorText(&f.endpoint, false, width), "", ""}}
		} else if strings.TrimSpace(f.endpoint.Text()) == "" {
			value = []formSpan{{"provider default", "muted", ""}}
		}
		return "Endpoint", value, nil
	case formFieldThinking:
		return "Effort", cycler(f.thinking, focused), nil
	case formFieldTheme:
		return "Theme", cycler(f.theme, focused), position(f.themeNames, f.theme, focused)
	case formFieldSandbox:
		// The values name the --sandbox vocabulary: the preset that
		// applies, or none at all.
		value, note := f.sandboxPreset, ""
		if !f.sandbox {
			value, note = "none", "tool calls run unsandboxed"
		}
		if f.sandbox != f.initialSandbox {
			note = "from the next launch"
		}
		return "Sandbox", cycler(value, focused), mutedNote(note)
	}
	return "", nil, nil
}

// keyField is the Key row: where the provider's key comes from, or the
// sign-in for a provider served on one. Focused, a typed key shows masked;
// before any typing the source sits muted after the cursor, since typing
// replaces it.
func (f *modelForm) keyField(focused bool, width int) (string, []formSpan, []formSpan) {
	if f.login {
		if f.signedIn {
			plan := ""
			if f.plan != "" {
				plan = f.plan + " plan"
			}
			return "Account", []formSpan{{f.account, "", ""}}, mutedNote(plan)
		}
		return "Account", []formSpan{{"not signed in", "", ""}}, mutedNote("/login " + f.provider)
	}
	envVar := llm.ProviderKeyEnvVar(f.provider)
	var value []formSpan
	note := "this process only"
	switch {
	case f.keyChanged && len(f.key.Runes()) > 0:
		value = []formSpan{{strings.Repeat("*", len(f.key.Runes())), "", ""}}
	case f.keyChanged:
		value = []formSpan{{"cleared", "muted", ""}}
	case f.keyOrigin == "environment":
		value, note = []formSpan{{"environment", "", ""}}, envVar
	case f.keyOrigin == "session":
		value = []formSpan{{"override", "", ""}}
	case f.provider == "ollama":
		value, note = []formSpan{{"none", "muted", ""}}, "optional"
	default:
		value, note = []formSpan{{"not set", "muted", ""}}, "type one or export "+envVar
	}
	if focused {
		if f.keyChanged {
			value = []formSpan{{formEditorText(&f.key, true, width), "", ""}}
		} else {
			value = append([]formSpan{{"│", "", ""}}, mutedSpans(value)...)
		}
	}
	return "Key", value, mutedNote(note)
}

// contextField is the Context row: the limit in tokens, digits while it is
// edited, and the model's window when the catalog gives one.
func (f *modelForm) contextField(focused bool, width int) ([]formSpan, []formSpan) {
	text := strings.TrimSpace(f.contextLimit.Text())
	value := []formSpan{{text, "", ""}}
	if focused {
		value = []formSpan{{formEditorText(&f.contextLimit, false, width), "", ""}}
	} else if n, err := strconv.Atoi(text); err == nil && n > 0 {
		value = []formSpan{{turnfmt.HumanizeTokens(n), "", ""}}
	}
	// The window is worth a note while the limit is edited or falls short.
	var note []formSpan
	if window := f.modelContextWindow(); window > 0 && (focused || text != strconv.Itoa(window)) {
		note = mutedNote("of " + turnfmt.HumanizeTokens(window))
	}
	return value, note
}

// applySetupSessionSettings applies the setup form's session-scoped fields in
// one atomic commit through the /set validation and persistence path.
func (r *managedREPL) applySetupSessionSettings(model, host, effort string, window int, contextOverride *string) error {
	ctx := newManagedReplCommandContext(r)
	if ctx.Settings == nil {
		return fmt.Errorf("model settings unavailable")
	}
	candidate := ctx.Settings.Clone()
	if err := commands.ParseReplSetting(ctx, &candidate, "model", model); err != nil {
		return err
	}
	if err := commands.ParseReplSetting(ctx, &candidate, "modelhost", host); err != nil {
		return err
	}
	if contextOverride != nil {
		if err := commands.ParseReplSetting(ctx, &candidate, "maxcontext", *contextOverride); err != nil {
			return err
		}
	}
	candidate.MaxHistoryTokens = candidate.ContextLimit(window)
	if err := commands.ParseReplSetting(ctx, &candidate, "effort", effort); err != nil {
		return err
	}
	return commands.ApplyReplSettings(ctx, candidate, "model", "modelhost", "maxcontext", "effort")
}

// A direct-provider selection warms only that model's detail record. Active
// requests coalesce with this read if the user starts a turn immediately.
func (r *managedREPL) prefetchSelectedModel(model, host string) {
	if r.state == nil || r.state.Agent == nil || r.work == nil {
		return
	}
	provider, _, _ := strings.Cut(model, "/")
	target := r.browserTarget(provider, model)
	target.Host = host
	agent := r.state.Agent
	r.background(func() { _, _ = agent.LookupModel(r.work.ctx, target, false) })
}

func (r *managedREPL) browserTarget(provider, model string) llm.ModelTarget {
	t := llm.ModelTarget{Provider: provider, Model: strings.TrimPrefix(model, provider+"/")}
	if r.config != nil {
		t.BaseURL = engine.ModelMetadataBaseURL(provider, r.config.BaseURL)
	}
	return t
}

// modelPricing is the drafted route's advertised prices per million tokens
// for the Model row's note, "$2 in · $8 out · $0.5 cached", leaving out the
// rates the catalog does not give.
func (f *modelForm) modelPricing() string {
	info, host, exact := f.selectedModelInfo()
	if !exact {
		return ""
	}
	in, out, cached := turnfmt.RouteRates(info, host)
	var parts []string
	for _, rate := range [][2]string{{in, "in"}, {out, "out"}, {cached, "cached"}} {
		if rate[0] != "" {
			parts = append(parts, rate[0]+" "+rate[1])
		}
	}
	return strings.Join(parts, " · ")
}

func (f *modelForm) selectedModelInfo() (llm.ModelInfo, string, bool) {
	model, host, err := f.route()
	if err != nil {
		return llm.ModelInfo{}, "", false
	}
	name := strings.TrimPrefix(model, f.provider+"/")
	info, exact := f.infos[name]
	if !exact && f.provider == "huggingface" {
		if i := strings.LastIndex(name, ":"); i >= 0 {
			host = name[i+1:]
			info, exact = f.infos[name[:i]]
		}
	}
	if !exact {
		return llm.ModelInfo{}, "", false
	}
	return info, host, true
}

func (f *modelForm) modelContextWindow() int {
	info, host, ok := f.selectedModelInfo()
	if !ok {
		return 0
	}
	return info.EffectiveCapabilities(host).ContextWindow()
}
