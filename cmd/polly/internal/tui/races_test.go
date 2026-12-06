package tui

import (
	"context"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/tools"
)

func TestConfigBackgroundSnapshotIsolatesMutations(t *testing.T) {
	cfg := &appconfig.Config{
		BaseURL: "https://one.example",
		Launch: appconfig.Settings{
			Model:     "openai/gpt-5.4",
			SkillDirs: []string{"/a"},
		},
		ReadPaths: []string{"/r1"},
	}
	snap := cfg.BackgroundSnapshot()
	cfg.BaseURL = "https://two.example"
	cfg.Launch.Model = "anthropic/claude-sonnet-4-6"
	cfg.Launch.SkillDirs[0] = "/b"
	cfg.ReadPaths[0] = "/r2"

	if snap.BaseURL != "https://one.example" || snap.Launch.Model != "openai/gpt-5.4" || snap.Launch.SkillDirs[0] != "/a" || snap.ReadPaths[0] != "/r1" {
		t.Fatalf("snapshot mutated with live config: %+v", snap)
	}
}

func TestChildDisplayCopyNilsSpendAndMeasuresSafelyUnderRace(t *testing.T) {
	var spend turnfmt.SessionSpend
	m := newReplModel()
	m.status.spend = &spend
	budget := turnfmt.BudgetDetails{Input: 1000}
	m.status.contextBudget = &budget
	m.transcript = append(m.transcript, transcriptEntry{
		text:    "hello",
		trailer: &turnDockState{inputTokens: 10, toolIDs: []int64{1}},
	})

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				spend.ObserveTurn(turnfmt.Cost{USD: 0.01, Known: true})
				spend.FinishTurn(turnfmt.Cost{USD: 0.01, Known: true}, false)
			}
		}
	}()

	m.mu.Lock()
	cp := childDisplayCopy(m)
	m.mu.Unlock()
	if cp.status.spend != nil {
		t.Fatal("childDisplayCopy retained live spend pointer")
	}
	if size := childViewSize(cp); size <= 0 {
		t.Fatalf("childViewSize = %d, want > 0", size)
	}
	close(stop)
	wg.Wait()
}

func TestInlineToolOutputQuestionBodyConcurrentRenderAndSize(t *testing.T) {
	out := &inlineToolOutput{
		question: "Pick **one** option:\n- alpha\n- beta",
		loaded:   true,
		rendered: &renderedQuestionCache{},
	}
	m := newReplModel()
	m.toolDisclosures.add(&toolDisclosureRecord{
		rows: []toolDisclosureRow{{callID: "c1", toolName: engine.AskUserToolName, output: out}},
	}, 0)

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for range 80 {
			_ = out.questionBody(40)
		}
	}()
	go func() {
		defer wg.Done()
		for range 80 {
			_ = out.questionBody(80)
		}
	}()
	go func() {
		defer wg.Done()
		for range 80 {
			_ = childViewSize(m)
		}
	}()
	wg.Wait()
}

func TestThemeChangedDoesNotRaceWithModelSwap(t *testing.T) {
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	defer r.work.close()
	tui := &gotuiTurnUI{repl: r}
	m1 := r.model
	m2 := newReplModel()
	sel := appconfig.ThemeSelection{Theme: style.DefaultTheme()}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 50 {
			tui.ThemeChanged(sel)
		}
	}()
	for i := 0; ; i++ {
		if i%2 == 0 {
			r.model = m2
		} else {
			r.model = m1
		}
		select {
		case fn := <-r.uiTasks:
			fn()
		case <-done:
			for {
				select {
				case fn := <-r.uiTasks:
					fn()
				default:
					return
				}
			}
		}
	}
}

func TestPreparePathPasteDoesNotExternalizeImages(t *testing.T) {
	dir := t.TempDir()
	imgPath := filepath.Join(dir, "sample.png")
	writeImageFixture(t, imgPath, 8, 8)

	store := testOpenMemoryStore(t, nil)
	session := testAcquireSession(t, store, "paste-no-externalize")
	registry := tools.NewToolRegistry(nil, tools.WithNativeTools(), tools.WithUnsafeNoSandbox())
	t.Cleanup(func() { registry.Close() })
	state := &engine.ConversationState{
		Session:       session,
		ArtifactStore: failingContextArtifactStore{},
		ToolRegistry:  registry,
	}

	replacement, recognized, err := preparePathPaste(context.Background(), state, dir, []string{imgPath})
	if err != nil {
		t.Fatalf("preparePathPaste attempted artifact storage or failed: %v", err)
	}
	if !recognized || !strings.Contains(replacement, "sample.png") {
		t.Fatalf("preparePathPaste = (%q, %v), want recognized token", replacement, recognized)
	}
}

func TestScheduleHostAskWakeReschedulesEarlierDeadline(t *testing.T) {
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	defer r.work.close()
	now := time.Now()

	r.scheduleHostAskWake(now, now.Add(10*time.Second))
	first := r.panes.waking
	if first == nil {
		t.Fatal("expected waking timer to be armed")
	}

	earlier := now.Add(20 * time.Millisecond)
	r.scheduleHostAskWake(now, earlier)
	if r.panes.waking == first {
		t.Fatal("scheduleHostAskWake did not replace timer for earlier deadline")
	}
	if !r.panes.wakingAt.Equal(earlier) {
		t.Fatalf("wakingAt = %v, want %v", r.panes.wakingAt, earlier)
	}

	// Wait for the shorter timer to fire and post its cleanup task.
	select {
	case fn := <-r.uiTasks:
		fn()
	case <-time.After(2 * time.Second):
		t.Fatal("rescheduled earlier wake timer did not fire promptly")
	}
	if r.panes.waking != nil {
		t.Fatal("waking timer was not cleared after firing")
	}
}
