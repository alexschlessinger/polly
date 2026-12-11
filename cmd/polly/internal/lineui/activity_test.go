package lineui

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
)

func mapGetenv(env map[string]string) func(string) string {
	return func(key string) string { return env[key] }
}

func TestLineStatusCapabilities(t *testing.T) {
	for _, tt := range []struct {
		name        string
		tty         bool
		env         map[string]string
		live, color bool
	}{
		{"terminal", true, map[string]string{"TERM": "xterm-256color"}, true, true},
		{"no color retains live status", true, map[string]string{"NO_COLOR": "1"}, true, false},
		{"dumb", true, map[string]string{"TERM": "dumb"}, false, false},
		{"redirected", false, map[string]string{"TERM": "xterm-256color"}, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := resolveLineStatusCapabilities(tt.tty, 80, mapGetenv(tt.env))
			if got.live != tt.live || got.color != tt.color {
				t.Fatalf("capabilities = %+v", got)
			}
		})
	}
}

func ActivityTestUI(t *testing.T, live bool, config *appconfig.Config) (*LineTurnUI, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("NO_COLOR", "1")
	ui := NewLineTurnUIWithCapabilities(config, nil, turnui.OutputCapabilities{Columns: 80})
	out, status := new(bytes.Buffer), new(bytes.Buffer)
	// Exercise the fallback REPL scrollback contract here. One-shot is covered separately.
	ui.Interactive = true
	ui.Writer, ui.ErrWriter = out, status
	ui.StdoutTTY, ui.StderrTTY = false, live
	ui.Start()
	t.Cleanup(ui.Stop)
	return ui, out, status
}

func TestLineActivityLiveSettlesOnceAndLeavesAnswerClean(t *testing.T) {
	ui, out, status := ActivityTestUI(t, true, &appconfig.Config{})
	ui.ShowThinking("private reasoning")
	call := messages.ChatMessageToolCall{ID: "call", Name: "read_file", Arguments: `{"path":"main.go"}`}
	ui.AppendToolStart([]messages.ChatMessageToolCall{call})
	ui.AppendToolEnd(call, "private tool result", time.Second, nil)
	ui.AppendAssistantText("the answer")
	ui.RecordTurnTokens(12, 8, false)
	ui.RecordContextUsage(12, false, turnfmt.BudgetDetails{Input: 100})
	ui.FinishTextTurn()
	ui.SetTurnOutcome(messages.StopReasonEndTurn, nil)
	ui.Stop()
	if got := out.String(); got != "\nthe answer\n" {
		t.Fatalf("answer = %q", got)
	}
	got := status.String()
	for _, want := range []string{"thinking", "running read_file", "streaming", "\r\x1b[2K"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q: %q", want, got)
		}
	}
	if strings.Contains(got, "→") || strings.Contains(got, "private") || strings.Contains(got, "\x1b[2m") {
		t.Fatalf("live status duplicated or leaked output/color: %q", got)
	}
	// The settled line is the TUI trailer without its click glyphs, and
	// without a mark for success: it opens with the elapsed time.
	trailer := regexp.MustCompile(`^  thought( \S+)? · 1 tool · [0-9.]+s · 12 in / 8 out\n$`)
	if settled := settledActivityLines(got); !trailer.MatchString(settled) {
		t.Fatalf("settled summary = %q", settled)
	}
	before := status.Len()
	ui.Stop()
	if status.Len() != before {
		t.Fatal("Stop duplicated status")
	}
	select {
	case <-ui.renderDone:
	default:
		t.Fatal("status timer did not stop")
	}
}

func TestLineActivityChildrenAreAttributedAndConcurrent(t *testing.T) {
	ui, out, status := ActivityTestUI(t, true, &appconfig.Config{})
	spawn := []messages.ChatMessageToolCall{
		{ID: "a", Name: "spawn_agent", Arguments: `{"label":"review"}`},
		{ID: "b", Name: "spawn_agent", Arguments: `{"label":"tests"}`},
	}
	ui.AppendToolStart(spawn)
	var wg sync.WaitGroup
	for _, call := range spawn {
		child := &engine.ChildTurnUI{Parent: ui, Activity: ui.ChildActivity(call)}
		wg.Go(func() {
			child.ShowThinking("hidden child reasoning")
			tool := messages.ChatMessageToolCall{ID: "same-provider-id", Name: "read_file", Arguments: `{"path":"a.go"}`}
			child.AppendToolStart([]messages.ChatMessageToolCall{tool})
			child.AppendToolMedia(tool, []style.Image{{Alt: "frame.png", Width: 8, Height: 4, Inspection: true}})
			child.AppendToolEnd(tool, "hidden child result", time.Second, nil)
			child.AppendAssistantText("hidden child answer")
			child.FinishTextTurn()
			ui.AppendToolEnd(call, "hidden report", 2*time.Second, nil)
		})
	}
	wg.Wait()
	ui.FinishTextTurn()
	ui.Stop()
	got := status.String()
	for _, want := range []string{"review: viewed", "tests: viewed", "2 agents"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q: %q", want, got)
		}
	}
	if ui.Activity.Tools != 0 || ui.Activity.Images != 0 {
		t.Fatal("child work entered parent totals")
	}
	for _, launch := range ui.Activity.Launches {
		if launch.Tools != 1 || launch.Images != 1 {
			t.Fatalf("unattributed child activity: %+v", launch)
		}
	}
	if len(ui.Activity.Active) != 0 || strings.Contains(got+out.String(), "hidden") {
		t.Fatalf("unsettled or leaked child: %q", got)
	}
}

func TestLineActivityPlainWarningsDoNotSplitRedirectedAnswer(t *testing.T) {
	ui, out, status := ActivityTestUI(t, false, &appconfig.Config{})
	ui.AppendAssistantText("the ")
	ui.AppendWarning("check\x1b]52;payload\a")
	ui.AppendAssistantText("answer")
	ui.FinishTextTurn()
	ui.Stop()
	if out.String() != "the answer\n" {
		t.Fatalf("status changed stdout: %q", out.String())
	}
	if strings.ContainsAny(status.String(), "\x1b\r\a") || !strings.Contains(status.String(), "Warning: check") {
		t.Fatalf("unsafe plain status: %q", status.String())
	}
}

func TestLineActivityQuietAndSchema(t *testing.T) {
	for _, quiet := range []bool{false, true} {
		t.Run(fmt.Sprint(quiet), func(t *testing.T) {
			ui, out, status := ActivityTestUI(t, true, &appconfig.Config{Quiet: quiet, SchemaPath: "schema.json"})
			ui.ShowThinking("hidden")
			ui.AppendAssistantText("hidden")
			ui.PauseActivity()
			ui.SetTurnOutcome(messages.StopReasonEndTurn, nil)
			ui.Stop()
			if out.Len() != 0 {
				t.Fatalf("status polluted schema: %q", out.String())
			}
			if quiet && status.Len() != 0 {
				t.Fatalf("quiet status: %q", status.String())
			}
			if !quiet && !regexp.MustCompile(`(?m)^  (thought \S+ · )?[0-9.]+s$`).MatchString(settledActivityLines(status.String())) {
				t.Fatalf("schema lost stderr status: %q", status.String())
			}
		})
	}
}

func TestLineActivityInterruptedToolsAndFailedResults(t *testing.T) {
	ui, _, status := ActivityTestUI(t, false, &appconfig.Config{})
	calls := []messages.ChatMessageToolCall{{ID: "1", Name: "read_file"}, {ID: "2", Name: "bash"}}
	ui.AppendToolStart(calls)
	ui.AppendToolEnd(calls[0], "private", time.Second, errors.New("private error"))
	ui.SetTurnOutcome(messages.StopReasonEndTurn, errors.New("interrupted"))
	ui.Stop()
	got := status.String()
	if !strings.Contains(got, "\n  2 tools · ✗ failed · ") || strings.Contains(got, "✓") || strings.Contains(got, "private") {
		t.Fatalf("interrupted status = %q", got)
	}
	// The call that never ended is named in scrollback, before the summary.
	unfinished := strings.Index(got, "✗ bash · unfinished")
	if unfinished < 0 || unfinished > strings.Index(got, "2 tools") || strings.Contains(got, "read_file · unfinished") {
		t.Fatalf("unfinished tool not reported: %q", got)
	}
}

// The live line and the plain log speak the TUI's busy vocabulary. The log
// records state changes without naming tools and without the waits between
// batches.
func TestLineActivityUsesTheTUIBusyLabels(t *testing.T) {
	read := messages.ChatMessageToolCall{ID: "1", Name: "read_file", Arguments: `{"path":"main.go"}`}
	run := messages.ChatMessageToolCall{ID: "2", Name: "bash", Arguments: `{"command":"go test"}`}
	drive := func(ui *LineTurnUI, check func(string)) {
		ui.ShowThinking("private")
		check("thinking")
		ui.AppendToolStart([]messages.ChatMessageToolCall{read, run})
		check("running read_file")
		ui.AppendToolEnd(read, "", time.Second, nil)
		check("running bash")
		ui.AppendToolEnd(run, "", time.Second, nil)
		check("waiting")
		ui.AppendToolStart([]messages.ChatMessageToolCall{run})
		ui.AppendToolEnd(run, "", time.Second, nil)
		ui.AppendAssistantText("answer")
		check("streaming")
		ui.FinishTextTurn()
		ui.Stop()
	}

	t.Run("live", func(t *testing.T) {
		ui, _, status := ActivityTestUI(t, true, &appconfig.Config{})
		ui.toolMu.Lock()
		ui.Activity.waitingHold = 0
		ui.toolMu.Unlock()
		drive(ui, func(want string) {
			t.Helper()
			frames := strings.Split(strings.TrimSuffix(status.String(), "\x1b[K"), "\x1b[K")
			last := frames[len(frames)-1]
			if i := strings.LastIndex(last, "\r"); i >= 0 {
				last = last[i+1:]
			}
			if !regexp.MustCompile(`^  [⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏] ` + regexp.QuoteMeta(want) + `  `).MatchString(last) {
				t.Fatalf("live label = %q, want spinner + %q", last, want)
			}
		})
	})

	t.Run("log", func(t *testing.T) {
		ui, _, status := ActivityTestUI(t, false, &appconfig.Config{})
		drive(ui, func(string) {})
		if got := status.String(); !strings.HasPrefix(got, "waiting\nthinking\nrunning tool\nstreaming\n  thought ") {
			t.Fatalf("logged states = %q", got)
		}
	})
}

func TestLineActivitySummaryOutcomesMatchTheTUITrailer(t *testing.T) {
	for _, tt := range []struct {
		name   string
		reason messages.StopReason
		err    error
		want   string
	}{
		{"done", messages.StopReasonEndTurn, nil, `\n  [0-9.]+s\n`},
		{"failed", messages.StopReasonError, errors.New("boom"), `\n  ✗ failed · `},
		{"canceled", messages.StopReasonError, context.Canceled, `\n  canceled · `},
		{"incomplete", messages.StopReasonMaxIterations, llm.ErrMaxIterations, `\n  incomplete · `},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ui, _, status := ActivityTestUI(t, false, &appconfig.Config{})
			ui.SetTurnOutcome(tt.reason, tt.err)
			ui.Stop()
			if got := settledActivityLines(status.String()); !regexp.MustCompile(tt.want).MatchString(got) || strings.Contains(got, "✓") {
				t.Fatalf("summary = %q", got)
			}
		})
	}
}

func TestLineActivitySummaryFoldsAgentOutcomesLikeTheTUI(t *testing.T) {
	ui, _, status := ActivityTestUI(t, false, &appconfig.Config{})
	spawn := []messages.ChatMessageToolCall{{ID: "a", Name: "spawn_agent"}, {ID: "b", Name: "spawn_agent"}, {ID: "c", Name: "spawn_agent"}}
	ui.AppendToolStart(spawn)
	ui.AppendToolEnd(spawn[0], "", time.Second, nil)
	ui.AppendToolEnd(spawn[1], "", time.Second, errors.New("boom"))
	ui.SetTurnOutcome(messages.StopReasonError, context.Canceled)
	ui.Stop()
	if got := settledActivityLines(status.String()); !strings.Contains(got, "\n  3 agents, 1 failed, 1 canceled · canceled · ") {
		t.Fatalf("summary = %q", got)
	}
}

var ansiCursorUpPattern = regexp.MustCompile("\\x1b\\[([0-9]*)A")

// Model the current-line replacement used by the renderer: only text before a
// newline survives in scrollback; CR replaces the transient status preceding
// it, and a cursor-up rewinds over rows a multi-row dock already emitted, so
// those rows never settle either.
func settledActivityLines(raw string) string {
	var settled []string
	for _, line := range strings.SplitAfter(raw, "\n") {
		if up := ansiCursorUpPattern.FindAllStringSubmatch(line, -1); up != nil {
			for _, match := range up {
				rows := 1
				if match[1] != "" {
					rows, _ = strconv.Atoi(match[1])
				}
				settled = settled[:max(len(settled)-rows, 0)]
			}
		}
		if !strings.HasSuffix(line, "\n") {
			continue
		}
		if i := strings.LastIndex(line, "\r"); i >= 0 {
			line = line[i+1:]
		}
		line = strings.ReplaceAll(line, "\x1b[2K", "")
		settled = append(settled, ansiSGRPattern.ReplaceAllString(line, ""))
	}
	return strings.Join(settled, "")
}

func TestLineActivitySuccessfulFanoutLeavesOnlySummary(t *testing.T) {
	for _, live := range []bool{false, true} {
		t.Run(fmt.Sprint(live), func(t *testing.T) {
			ui, _, status := ActivityTestUI(t, live, &appconfig.Config{})
			for i := range 5 {
				spawn := messages.ChatMessageToolCall{ID: fmt.Sprint(i), Name: "spawn_agent", Arguments: `{"task":"Read the file /Users/alex/workspace/polly/README.md in full"}`}
				ui.AppendToolStart([]messages.ChatMessageToolCall{spawn})
				child := &engine.ChildTurnUI{Parent: ui, Activity: ui.ChildActivity(spawn)}
				if got := child.Activity.(*LineChildActivity).Label; got != fmt.Sprintf("agent %d", i+1) {
					t.Fatalf("verbose unnamed agent: %q", got)
				}
				// A nested spawn takes a scope of its own without renumbering
				// the parent's later agents away from their launch rows.
				if i == 0 {
					nested := messages.ChatMessageToolCall{ID: "nested", Name: "spawn_agent", Arguments: `{"task":"look deeper"}`}
					grandchild := child.ChildActivity(nested)
					if grandchild == nil || !strings.HasPrefix(grandchild.(*LineChildActivity).Label, "agent 1: agent ") {
						t.Fatalf("nested agent label: %#v", grandchild)
					}
				}
				for j := range 2 {
					call := messages.ChatMessageToolCall{ID: fmt.Sprint(j), Name: "read_file", Arguments: `{"path":"README.md"}`}
					child.AppendToolStart([]messages.ChatMessageToolCall{call})
					child.AppendToolEnd(call, strings.Repeat("private result\n", 502), time.Second, nil)
				}
				ui.AppendToolEnd(spawn, "child report\nreply", time.Second, nil)
			}
			ui.FinishTextTurn()
			ui.Stop()
			got := settledActivityLines(status.String())
			for _, forbidden := range []string{"read_file", "spawn_agent", "README", "Read the file", " lines", "→", "private result", "child report"} {
				if strings.Contains(got, forbidden) {
					t.Fatalf("successful tool detail %q survived in scrollback: %q", forbidden, got)
				}
			}
			if !regexp.MustCompile(`5 agents · [0-9.]+s`).MatchString(got) || strings.Contains(got, "10 tools") || strings.Contains(got, "✓") {
				t.Fatalf("missing aggregate summary: %q", got)
			}
			// A log gets one line per stretch of activity, never one per batch.
			if strings.Count(got, "\n") > 3 || strings.Contains(got, "waiting\nrunning tool\nwaiting") {
				t.Fatalf("fanout flooded scrollback: %q", got)
			}
		})
	}
}

// Status ignores the theme: live rows use normal foreground for state and ANSI
// dim for metadata, settled failures/warnings use alert red, and NO_COLOR
// strips all SGR escapes.
func TestLineActivityColorsOnlyFailuresAndWarnings(t *testing.T) {
	for _, tt := range []struct {
		name      string
		live      bool
		noColor   string
		wantColor bool
	}{
		{"color terminal", true, "", true},
		{"no color terminal", true, "1", false},
		{"redirected", false, "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ui, _, status := ActivityTestUI(t, tt.live, &appconfig.Config{})
			ui.Stop()
			t.Setenv("NO_COLOR", tt.noColor)
			status.Reset()
			ui.Start()
			ui.ShowThinking("private")
			call := messages.ChatMessageToolCall{ID: "1", Name: "read_file"}
			ui.AppendToolStart([]messages.ChatMessageToolCall{call})
			ui.AppendToolEnd(call, "private", time.Second, errors.New("private failure"))
			ui.AppendWarning("careful")
			ui.FinishTextTurn()
			ui.Stop()
			got := status.String()
			if !tt.wantColor {
				if ansiSGRPattern.MatchString(got) {
					t.Fatalf("unexpected color: %q", got)
				}
				return
			}
			for _, want := range []string{"  \x1b[31m✗ read_file\x1b[0m · failed\n", "\x1b[31mWarning: careful\x1b[0m\n", " thinking  ", "\x1b[2m"} {
				if !strings.Contains(got, want) {
					t.Fatalf("missing styled status %q: %q", want, got)
				}
			}
			for _, seq := range ansiSGRPattern.FindAllString(got, -1) {
				if seq != "\x1b[2m" && seq != "\x1b[31m" && seq != "\x1b[0m" {
					t.Fatalf("status styled beyond dim/alert red: %q", got)
				}
			}
			if !strings.Contains(settledActivityLines(got), "\n  thought") {
				t.Fatalf("trailer missing: %q", got)
			}
		})
	}
}

func TestLineActivityAlertSeverityIsExplicitNotStringSniffed(t *testing.T) {
	t.Run("interactive notices and captions containing alert glyphs stay plain", func(t *testing.T) {
		ui, _, status := ActivityTestUI(t, true, &appconfig.Config{})
		ui.Stop()
		t.Setenv("NO_COLOR", "")
		status.Reset()
		ui.Start()

		ui.AppendNotice("check ✗ passed")
		ui.AppendNotice("Warning: not a warning")
		ui.AppendToolMedia(messages.ChatMessageToolCall{Name: "view_image"}, []style.Image{{Alt: "diagram ✗.png", Width: 8, Height: 4, Inspection: true}})
		ui.AppendWarning("genuine warning")
		call := messages.ChatMessageToolCall{ID: "1", Name: "bash"}
		ui.AppendToolStart([]messages.ChatMessageToolCall{call})
		ui.AppendToolEnd(call, "", time.Second, errors.New("boom"))
		ui.SetTurnModel("provider/model-✗", "")
		ui.SetTurnOutcome(messages.StopReasonError, errors.New("failed"))
		ui.Stop()

		got := status.String()
		for _, nonAlert := range []string{"check ✗ passed", "Warning: not a warning", "diagram ✗.png", "model-✗"} {
			if strings.Contains(got, "\x1b[31m"+nonAlert) {
				t.Fatalf("non-alert text %q was painted alert red: %q", nonAlert, got)
			}
		}
		if strings.Contains(got, "\x1b[31mviewed · diagram ✗.png") {
			t.Fatalf("image caption containing ✗ was painted alert red: %q", got)
		}
		for _, wantAlert := range []string{
			"\x1b[31mWarning: genuine warning\x1b[0m\n",
			"  \x1b[31m✗ bash\x1b[0m · failed\n",
			"\x1b[31m✗ failed\x1b[0m",
		} {
			if !strings.Contains(got, wantAlert) {
				t.Fatalf("genuine alert %q missing from output: %q", wantAlert, got)
			}
		}
	})

	t.Run("live row respects explicit alert flag only", func(t *testing.T) {
		plainRow := formatLiveStatusRow(
			[]liveStatusField{
				{text: "⠋ waiting", drop: 0, alert: false},
				{text: "check ✗ · Warning: nope", drop: 1, alert: false},
			},
			[]liveStatusField{{text: "   1s", drop: 0}},
			80,
			true,
		)
		if strings.Contains(plainRow, "\x1b[31m") {
			t.Fatalf("non-alert live row painted red: %q", plainRow)
		}
		alertRow := formatLiveStatusRow(
			[]liveStatusField{
				{text: "⠋ waiting", drop: 0, alert: false},
				{text: "Warning: real", drop: 1, alert: true},
			},
			[]liveStatusField{{text: "   1s", drop: 0}},
			80,
			true,
		)
		if !strings.Contains(alertRow, "\x1b[31mWarning: real\x1b[0m") {
			t.Fatalf("explicit alert live row missing red: %q", alertRow)
		}
	})

	t.Run("one-shot live notice carries explicit alert severity", func(t *testing.T) {
		t.Setenv("TERM", "xterm-256color")
		t.Setenv("NO_COLOR", "")
		ui := NewLineTurnUIWithCapabilities(&appconfig.Config{}, nil, turnui.OutputCapabilities{Columns: 100})
		var answer, status bytes.Buffer
		ui.Writer, ui.ErrWriter = &answer, &status
		ui.StderrTTY = true
		ui.Start()
		t.Cleanup(ui.Stop)

		ui.AppendNotice("output contains ✗ and Warning: prefix")
		ui.toolMu.Lock()
		nonAlertRows := ui.activityRowsLocked(false)
		ui.toolMu.Unlock()
		if len(nonAlertRows) != 1 || strings.Contains(nonAlertRows[0], "\x1b[31m") {
			t.Fatalf("one-shot non-alert notice painted red: %q", nonAlertRows)
		}

		ui.AppendWarning("disk full")
		ui.toolMu.Lock()
		alertRows := ui.activityRowsLocked(false)
		ui.toolMu.Unlock()
		if len(alertRows) != 1 || !strings.Contains(alertRows[0], "\x1b[31mWarning: disk full\x1b[0m") {
			t.Fatalf("one-shot warning missing red: %q", alertRows)
		}
	})
}

func TestFormatLiveTokPerSecPlaceholderMatchesWidth(t *testing.T) {
	placeholder := formatLiveTokPerSec(turnfmt.Throughput{}, true)
	sample := formatLiveTokPerSec(turnfmt.Throughput{TokensPerSec: 84, Known: true, Estimated: true}, true)
	if lineOutputWidth(placeholder) != liveTokPerSecWidth || lineOutputWidth(sample) != liveTokPerSecWidth {
		t.Fatalf("widths placeholder=%d (%q) sample=%d (%q), want %d", lineOutputWidth(placeholder), placeholder, lineOutputWidth(sample), sample, liveTokPerSecWidth)
	}
	if got := formatLiveTokPerSec(turnfmt.Throughput{}, false); got != "" {
		t.Fatalf("without aggregate got %q, want empty", got)
	}
}

// The live row is one calm line: the busy label, optional model, counts,
// whole-second elapsed time, aggregate tok/s, and total cost. Raw token counts
// and the thought timer wait for the settled trailer, and a narrow terminal
// drops fields rather than wrapping.
func TestLineActivityLiveRowIsOneStillLine(t *testing.T) {
	ui, _, status := ActivityTestUI(t, true, &appconfig.Config{})
	ui.toolMu.Lock()
	ui.Activity.waitingHold = 0
	ui.toolMu.Unlock()
	ui.ShowThinking("private")
	call := messages.ChatMessageToolCall{ID: "1", Name: "read_file"}
	ui.AppendToolStart([]messages.ChatMessageToolCall{call})
	ui.RecordTurnTokens(1200, 300, false)
	ui.RecordTurnCost(0.004321, false)
	ui.AppendToolEnd(call, "", time.Second, nil)
	raw := status.String()
	// Live transitions overwrite in place with \r...\x1b[K rather than flashing
	// a separate \r\x1b[2K blank frame before redrawing.
	if strings.Contains(raw, "\r\x1b[2K") {
		t.Fatalf("live transitions emitted blank clear frame: %q", raw)
	}
	frames := strings.Split(strings.TrimSuffix(raw, "\x1b[K"), "\x1b[K")
	last := frames[len(frames)-1]
	if i := strings.LastIndex(last, "\r"); i >= 0 {
		last = last[i+1:]
	}
	if !regexp.MustCompile(`^  [⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏] waiting\s+1 tool ·\s+\d+s ·  \$0\.00$`).MatchString(last) {
		t.Fatalf("live row = %q", last)
	}
	if strings.Contains(raw, "thought") {
		t.Fatalf("live row shows the thought timer: %q", raw)
	}
	ui.Stop()

	narrow, _, _ := ActivityTestUI(t, false, &appconfig.Config{})
	narrow.Activity.caps = lineStatusCapabilities{live: true, columns: 24}
	narrow.Activity.model = "openai/gpt-5.4"
	narrow.ShowThinking("private")
	narrow.RecordTurnCost(0.04, false)
	narrow.toolMu.Lock()
	rows := narrow.activityRowsLocked(false)
	narrow.toolMu.Unlock()
	if len(rows) != 1 || style.TextWidth(rows[0]) > 23 || !regexp.MustCompile(`^  [⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏] thinking`).MatchString(rows[0]) || !strings.HasSuffix(rows[0], "s") {
		t.Fatalf("narrow live rows = %q", rows)
	}
}

func TestLineActivityDoesNotAddToolBoundaryNewlinesToPipedAnswer(t *testing.T) {
	ui, out, _ := ActivityTestUI(t, false, &appconfig.Config{})
	ui.AppendAssistantText("before")
	call := messages.ChatMessageToolCall{ID: "1", Name: "read_file"}
	ui.AppendToolStart([]messages.ChatMessageToolCall{call})
	ui.AppendToolEnd(call, "ok", time.Second, nil)
	ui.AppendAssistantText("after")
	ui.FinishTextTurn()
	ui.Stop()
	if out.String() != "before\nafter\n" {
		t.Fatalf("activity added answer whitespace: %q", out.String())
	}
}

func TestLineActivityNarrowStatusAndPause(t *testing.T) {
	ui, _, status := ActivityTestUI(t, false, &appconfig.Config{})
	ui.toolMu.Lock()
	status.Reset()
	ui.Activity.caps = lineStatusCapabilities{live: true, columns: 2}
	ui.renderActivityLocked()
	ui.toolMu.Unlock()
	if got := status.String(); got != "" {
		t.Fatalf("status would wrap narrow terminal: %q", got)
	}
	ui.PauseActivity()
	before := status.String()
	ui.ShowThinking("thinking while output is paused")
	if status.String() != before {
		t.Fatalf("paused status repainted: %q", status.String())
	}
	ui.Stop()
}

func TestLineActivityQuietSuppressesToolsAndImages(t *testing.T) {
	ui, _, status := ActivityTestUI(t, true, &appconfig.Config{Quiet: true})
	call := messages.ChatMessageToolCall{ID: "1", Name: "spawn_agent"}
	ui.AppendToolStart([]messages.ChatMessageToolCall{call})
	if child := ui.ChildActivity(call); child != nil {
		t.Fatal("quiet turn created child display")
	}
	ui.AppendToolMedia(call, []style.Image{{Alt: "frame.png", Inspection: true}})
	ui.AppendToolEnd(call, "ok", time.Second, nil)
	ui.Stop()
	if status.Len() != 0 {
		t.Fatalf("quiet activity = %q", status.String())
	}
	ui.AppendWarning("still visible")
	if status.String() != "Warning: still visible\n" {
		t.Fatalf("quiet warning = %q", status.String())
	}
}

func TestLineActivityInterruptedRawAnswerPreservesPartialBytes(t *testing.T) {
	ui, out, _ := ActivityTestUI(t, false, &appconfig.Config{})
	ui.AppendAssistantText("partial")
	ui.SetTurnOutcome(messages.StopReasonError, errors.New("interrupted"))
	ui.Stop()
	if out.String() != "partial" {
		t.Fatalf("interruption changed captured answer: %q", out.String())
	}
}

// lockedBuffer captures the approval prompt, written outside toolMu, in the
// same stream as status writes made under it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func waitForStatusCount(t *testing.T, status *lockedBuffer, want string, count int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for strings.Count(status.String(), want) < count {
		if time.Now().After(deadline) {
			t.Fatalf("status never showed %q x%d: %q", want, count, status.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A child's approval prompt runs inside a parent tool goroutine; siblings must
// keep reporting while it waits on stdin, and their notices must not land on
// the prompt line.
func TestLineActivityApprovalPromptDoesNotBlockSiblings(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("NO_COLOR", "1")
	ui := NewLineTurnUIWithCapabilities(&appconfig.Config{}, nil, turnui.OutputCapabilities{Columns: 80})
	status := new(lockedBuffer)
	stdin, answers := io.Pipe()
	ui.Writer, ui.ErrWriter = io.Discard, status
	ui.Interactive = true
	ui.StdoutTTY, ui.StderrTTY = false, true
	ui.Approver = &toolApprover{reader: bufio.NewReader(stdin), Out: status}
	ui.Start()
	t.Cleanup(ui.Stop)
	// Closing stdin releases any prompt still open when an assertion fails,
	// so Stop can take toolMu instead of hanging the test.
	t.Cleanup(func() { answers.Close() })

	spawn := []messages.ChatMessageToolCall{
		{ID: "a", Name: "spawn_agent", Arguments: `{"label":"review"}`},
		{ID: "b", Name: "spawn_agent", Arguments: `{"label":"tests"}`},
	}
	ui.AppendToolStart(spawn)
	review := &engine.ChildTurnUI{Parent: ui, Activity: ui.ChildActivity(spawn[0])}
	tests := &engine.ChildTurnUI{Parent: ui, Activity: ui.ChildActivity(spawn[1])}
	tool := messages.ChatMessageToolCall{ID: "t", Name: "read_file", Arguments: `{"path":"a.go"}`}
	const prompt = "allow? (Y/n/a): "

	reviewApproved := make(chan []bool, 1)
	go func() {
		reviewApproved <- review.ApproveToolCalls(context.Background(), "", []messages.ChatMessageToolCall{tool})
	}()
	waitForStatusCount(t, status, prompt, 1)

	siblingDone := make(chan struct{})
	go func() {
		defer close(siblingDone)
		tests.ShowThinking("still streaming")
		tests.AppendToolStart([]messages.ChatMessageToolCall{tool})
		tests.AppendToolEnd(tool, "", time.Second, errors.New("boom"))
		ui.AppendToolEnd(spawn[1], "report", time.Second, nil)
	}()
	select {
	case <-siblingDone:
	case <-time.After(5 * time.Second):
		answers.Close()
		t.Fatal("sibling child blocked behind the approval prompt")
	}
	if got := status.String(); !strings.HasSuffix(got, prompt) || strings.Contains(got, "✗") {
		t.Fatalf("prompt overwritten while open: %q", got)
	}

	// A second prompt waits its turn on the shared reader, so the answers
	// line up with the prompts in order.
	testsApproved := make(chan []bool, 1)
	go func() {
		testsApproved <- tests.ApproveToolCalls(context.Background(), "", []messages.ChatMessageToolCall{tool})
	}()
	fmt.Fprintln(answers, "y")
	if got := <-reviewApproved; len(got) != 1 || !got[0] {
		t.Fatalf("first approval = %v", got)
	}
	waitForStatusCount(t, status, prompt, 2)
	fmt.Fprintln(answers, "n")
	if got := <-testsApproved; len(got) != 1 || got[0] {
		t.Fatalf("second approval = %v", got)
	}

	got := status.String()
	first := strings.Index(got, prompt)
	failed := strings.Index(got, "✗ tests: read_file · failed")
	second := strings.LastIndex(got, prompt)
	if first < 0 || failed < first || second < failed {
		t.Fatalf("queued notice out of order: %q", got)
	}
	if !strings.Contains(got[failed:second], "\x1b[K") {
		t.Fatalf("status did not resume after the prompt: %q", got)
	}
}

// SetTurnOutcome completes the turn with only its outcome, the way the
// production callers do at the end of a run.
func (ui *LineTurnUI) SetTurnOutcome(reason messages.StopReason, err error) {
	ui.CompleteTurn(turnfmt.Completion{Reason: reason, Err: err})
}

func TestOneShotActivityKeepsSettledTrailerOnTTYOnly(t *testing.T) {
	for _, tc := range []struct {
		name     string
		live     bool
		metadata bool
		wantEnd  bool
	}{
		{"redirected stderr stays silent", false, false, false},
		{"live tty keeps full settled trailer", true, false, true},
		{"metadata suppresses human settled trailer", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TERM", "xterm-256color")
			t.Setenv("NO_COLOR", "1")
			ui := NewLineTurnUIWithCapabilities(&appconfig.Config{Metadata: tc.metadata}, nil, turnui.OutputCapabilities{Columns: 120})
			var answer, status bytes.Buffer
			ui.Writer, ui.ErrWriter = &answer, &status
			ui.StderrTTY = tc.live
			ui.SetTurnModel("openai/gpt-5.4", "")
			ui.Start()
			t.Cleanup(ui.Stop)
			ui.ShowThinking("private thought")
			call := messages.ChatMessageToolCall{ID: "read", Name: "read_file"}
			ui.AppendToolStart([]messages.ChatMessageToolCall{call})
			ui.AppendToolEnd(call, "", time.Second, errors.New("failed"))
			ui.AppendToolMedia(call, []style.Image{{Alt: "inspection.png", Width: 8, Height: 4, Inspection: true}})
			ui.AppendWarning("test warning")
			ui.RecordTurnTokens(1200, 300, false)
			ui.RecordTurnCost(0.04, false)
			ui.AppendAssistantText("the answer")
			ui.FinishTextTurn()
			ui.CompleteTurn(turnfmt.Completion{Reason: messages.StopReasonEndTurn, Elapsed: 2 * time.Second})
			ui.Stop()
			if got := answer.String(); strings.TrimSpace(got) != "the answer" {
				t.Fatalf("answer = %q", got)
			}
			settled := settledActivityLines(status.String())
			if tc.wantEnd {
				for _, want := range []string{"gpt-5.4", "thought", "1 tool", "2.0s", "1.2k in / 300 out", "$0.04"} {
					if !strings.Contains(settled, want) {
						t.Fatalf("settled trailer missing %q: %q", want, settled)
					}
				}
			} else if settled != "" {
				t.Fatalf("unexpected activity scrollback = %q", settled)
			}
			if !tc.live && status.Len() != 0 {
				t.Fatalf("redirected activity = %q", status.String())
			}
			if tc.live && !strings.Contains(status.String(), "test warning") {
				t.Fatalf("warning missing from live status: %q", status.String())
			}
		})
	}
}
