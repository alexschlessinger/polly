package tui

import (
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/messages"
)

func cacheMessage(in, read int, known bool) messages.ChatMessage {
	m := messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "answer"}
	m.SetTokenUsage(in, 10)
	if known {
		m.SetPromptCacheUsage(read, 0)
	}
	return m
}

func TestTurnCacheRateWeightedAndUnknown(t *testing.T) {
	for _, tc := range []struct {
		name string
		msgs []messages.ChatMessage
		want string
	}{
		{"weighted", []messages.ChatMessage{cacheMessage(100, 0, true), cacheMessage(300, 300, true)}, "75% cache hit"},
		{"zero", []messages.ChatMessage{cacheMessage(100, 0, true)}, "0% cache hit"},
		{"unknown", []messages.ChatMessage{cacheMessage(100, 0, false)}, ""},
		{"mixed", []messages.ChatMessage{cacheMessage(100, 100, true), cacheMessage(100, 0, false)}, ""},
		{"empty", nil, ""},
		{"invalid", []messages.ChatMessage{cacheMessage(100, 101, true)}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c turnfmt.CacheUsage
			for _, m := range tc.msgs {
				c.Add(m)
			}
			f, ok := turnfmt.CacheField(c)
			if f.Raw != tc.want || ok != (tc.want != "") {
				t.Fatalf("got %q, %v", f.Raw, ok)
			}
		})
	}
}

func TestSettledAndResumedCacheRate(t *testing.T) {
	withDisplayTTY(t)
	msgs := []messages.ChatMessage{cacheMessage(100, 0, true), cacheMessage(300, 300, true)}
	var cache turnfmt.CacheUsage
	for _, msg := range msgs {
		cache.Add(msg)
	}
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	m := r.model
	m.beginTurn("work")
	tui := &gotuiTurnUI{repl: r, model: m, config: r.config, turnID: m.turnID}
	tui.RecordTurnTokens(400, 20, false)
	tui.CompleteTurn(turnfmt.Completion{Cache: cache})
	r.endTurn(nil)
	// The rate is /context's to report, never the transcript's.
	if got := m.LastTurnSummary(); !strings.Contains(got, "75% cache hit") {
		t.Fatalf("settled: %s", got)
	}
	if got := plainStyledText(strings.Join(transcriptTexts(m), "\n")); strings.Contains(got, "cache hit") {
		t.Fatalf("settled transcript: %s", got)
	}
	history := append([]messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "work"}}, msgs...)
	history = append(history, messages.ChatMessage{Role: messages.MessageRoleUser, Content: "next"}, cacheMessage(100, 0, false))
	resumed := newReplModel()
	resumed.hydrateHistory(history, "ctx")
	// The latest resumed turn reported no cache, so none is claimed for it.
	if got := resumed.LastTurnSummary(); strings.Contains(got, "cache hit") {
		t.Fatalf("resumed: rate leaked to next turn: %s", got)
	}
	if got := plainStyledText(strings.Join(transcriptTexts(resumed), "\n")); strings.Contains(got, "cache hit") {
		t.Fatalf("resumed transcript: %s", got)
	}
}

func TestResumedCompactionUsage(t *testing.T) {
	summary := cacheMessage(1_000, 600, true)
	summary.Content = "summary of the earlier conversation"
	summary.SetTokenUsage(1_000, 1_000)
	last := cacheMessage(80, 40, true)
	last.SetTokenUsage(80, 7)
	generated := engine.DurableTurnMessages([]messages.ChatMessage{summary.UsageRecord(), last})
	resumed := newReplModel()
	resumed.hydrateHistory(append(messages.User("go"), generated...), "ctx")
	dock := resumed.settledDock
	// The summary's tokens count toward the turn's output and cache rate,
	// but its input is no measure of the turn's context.
	if dock.inputTokens != 80 || dock.outputTokens != 1_007 || dock.cache.Input != 1_080 || dock.cache.Read != 640 {
		t.Fatalf("resumed accounting = %+v", dock)
	}
	if strings.Contains(resumed.fullTranscript(), "summary of the earlier conversation") {
		t.Fatal("the summary's usage record was restored as visible content")
	}
}
