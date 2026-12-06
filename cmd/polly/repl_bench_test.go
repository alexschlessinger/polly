package main

import (
	"context"
	"encoding/json"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ui "github.com/metaspartan/gotui/v5"
)

func TestBenchFlagValidation(t *testing.T) {
	cmd := benchCommand()

	if err := cmd.Run(context.Background(), []string{"bench", "--speed", "0"}); err == nil {
		t.Fatal("expected error for --speed 0")
	}
	if err := cmd.Run(context.Background(), []string{"bench", "--speed", "65"}); err == nil {
		t.Fatal("expected error for --speed 65")
	}
	if err := cmd.Run(context.Background(), []string{"bench", "--fps", "1001"}); err == nil {
		t.Fatal("expected error for --fps 1001")
	}
	if err := cmd.Run(context.Background(), []string{"bench", "--size", "bad"}); err == nil {
		t.Fatal("expected error for --size bad")
	}
	if err := cmd.Run(context.Background(), []string{"bench", "--context-tokens", "-1"}); err == nil {
		t.Fatal("expected error for --context-tokens -1")
	}

	opts := benchOptions{Headless: true, Speed: 1, Size: "100x32"}
	if err := opts.validate(); err != nil {
		t.Fatalf("unexpected validate error: %v", err)
	}
	if opts.Turns != benchDefaultTurns || opts.Width != 100 || opts.Height != 32 {
		t.Fatalf("unexpected validated opts: %+v", opts)
	}

	noAuto := benchOptions{Headless: true, Speed: 4, NoAutopilot: true, Frames: 10}
	if err := noAuto.validate(); err != nil {
		t.Fatalf("unexpected validate error: %v", err)
	}
	if noAuto.Turns != 0 || !noAuto.NoAutopilot {
		t.Fatalf("expected Frames-only headless opts to keep Turns=0 and NoAutopilot=true, got %+v", noAuto)
	}
}

func TestBenchHeadlessEndToEndRealSystem(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	report, err := runBench(ctx, benchOptions{
		Headless: true,
		Turns:    8,
		Speed:    8,
		Size:     "120x40",
		Seed:     1,
	})
	if err != nil {
		t.Fatalf("runBench error: %v", err)
	}
	if report.Turns < 8 {
		t.Fatalf("Turns = %d, want >= 8", report.Turns)
	}
	if report.Frames <= 0 || report.OutputBytes <= 0 {
		t.Fatalf("expected frames > 0 and output bytes > 0, got frames=%d bytes=%d", report.Frames, report.OutputBytes)
	}
	if report.ChildAgents <= 0 {
		t.Fatalf("expected real swarm ChildAgents > 0, got %d", report.ChildAgents)
	}
	if report.ToolCalls <= 0 {
		t.Fatalf("expected ToolCalls > 0, got %d", report.ToolCalls)
	}
	if report.ModalsOpened <= 0 {
		t.Fatalf("expected ModalsOpened > 0, got %d", report.ModalsOpened)
	}
	if report.ScrollActions <= 0 {
		t.Fatalf("expected ScrollActions > 0, got %d", report.ScrollActions)
	}
	if report.Expansions <= 0 {
		t.Fatalf("expected Expansions > 0, got %d", report.Expansions)
	}
	if report.HistoryMessages <= 0 {
		t.Fatalf("expected persisted SQLite HistoryMessages > 0, got %d", report.HistoryMessages)
	}
	if report.SessionTitle == "" {
		t.Fatal("expected set_session_title to set SessionTitle")
	}

	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("json.Marshal error: %v", err)
	}
	var decoded benchReport
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal error: %v", err)
	}
	if decoded.Turns != report.Turns || decoded.ChildAgents != report.ChildAgents || decoded.SessionTitle != report.SessionTitle {
		t.Fatalf("JSON round-trip mismatch: got %+v, want %+v", decoded, report)
	}
}

func TestBenchHeadlessCompaction(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	report, err := runBench(ctx, benchOptions{
		Headless:      true,
		Turns:         10,
		Speed:         16,
		Size:          "120x40",
		Seed:          2,
		NoAutopilot:   true,
		contextTokens: 9000,
	})
	if err != nil {
		t.Fatalf("runBench compaction error: %v", err)
	}
	if report.Compactions <= 0 {
		t.Fatalf("expected Compactions > 0 with 9000 context window, got %+v", report)
	}
}

func TestBenchExpandedIncreasesVisualRows(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	collapsed, err := runBench(ctx, benchOptions{
		Headless:    true,
		Turns:       4,
		Speed:       16,
		Size:        "120x40",
		Seed:        1,
		NoAutopilot: true,
	})
	if err != nil {
		t.Fatalf("collapsed runBench error: %v", err)
	}
	expanded, err := runBench(ctx, benchOptions{
		Headless:    true,
		Turns:       4,
		Speed:       16,
		Size:        "120x40",
		Seed:        1,
		Expanded:    true,
		NoAutopilot: true,
	})
	if err != nil {
		t.Fatalf("expanded runBench error: %v", err)
	}
	if expanded.MaxVisualRows <= collapsed.MaxVisualRows {
		t.Fatalf("expected expanded MaxVisualRows (%d) > collapsed MaxVisualRows (%d)", expanded.MaxVisualRows, collapsed.MaxVisualRows)
	}
}

func TestBenchStopByFramesDurationAndFPSCap(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	byFrames, err := runBench(ctx, benchOptions{
		Headless: true,
		Frames:   15,
		Speed:    8,
		Size:     "100x30",
	})
	if err != nil {
		t.Fatalf("byFrames error: %v", err)
	}
	if byFrames.Frames != 15 {
		t.Fatalf("Frames = %d, want 15", byFrames.Frames)
	}

	byDur, err := runBench(ctx, benchOptions{
		Headless:    true,
		Duration:    250 * time.Millisecond,
		Speed:       8,
		NoAutopilot: true,
		Size:        "100x30",
	})
	if err != nil {
		t.Fatalf("byDur error: %v", err)
	}
	if byDur.Frames <= 0 || byDur.ElapsedSeconds > 1.5 {
		t.Fatalf("unexpected duration stop report: %+v", byDur)
	}
	if byDur.ModalsOpened != 0 {
		t.Fatalf("expected ModalsOpened == 0 with NoAutopilot, got %d", byDur.ModalsOpened)
	}

	capped, err := runBench(ctx, benchOptions{
		Headless: true,
		Frames:   8,
		FPS:      30,
		Speed:    8,
		Size:     "100x30",
	})
	if err != nil {
		t.Fatalf("capped error: %v", err)
	}
	if capped.Frames != 8 || capped.FPS > 90 {
		t.Fatalf("expected capped FPS <= 90 and 8 frames, got frames=%d fps=%.1f", capped.Frames, capped.FPS)
	}
}

func TestBenchInteractiveControlsAndGuards(t *testing.T) {
	configDir := filepath.Join(t.TempDir(), ".pollytool")
	t.Setenv("HOME", filepath.Dir(configDir))

	r := newManagedREPL(&appconfig.Config{}, "bench", 0, 0)
	b := newBenchRun(benchOptions{Headless: true, Speed: 2, Size: "120x40"}, nil, nil)
	r.bench = b

	r.model.mu.Lock()
	handled, quit := r.handleBenchEventLocked(ui.Event{Type: ui.KeyboardEvent, ID: "<Space>"})
	r.model.mu.Unlock()
	if !handled || quit || !b.isPaused() {
		t.Fatalf("Space should pause: handled=%v quit=%v paused=%v", handled, quit, b.isPaused())
	}

	r.model.mu.Lock()
	r.handleBenchEventLocked(ui.Event{Type: ui.KeyboardEvent, ID: "<Space>"})
	r.handleBenchEventLocked(ui.Event{Type: ui.KeyboardEvent, ID: "+"})
	r.handleBenchEventLocked(ui.Event{Type: ui.KeyboardEvent, ID: "a"})
	r.model.mu.Unlock()
	if b.isPaused() || b.autopilotEnabled() {
		t.Fatalf("expected unpaused and autopilot toggled off, paused=%v auto=%v", b.isPaused(), b.autopilotEnabled())
	}

	// Simulated user typing into an empty composer must NOT trigger bench hotkeys (q, r, a, etc.).
	b.handlingSim = true
	r.model.mu.Lock()
	for _, ch := range []string{"Q", "u", "i", "c", "k", " ", "r", "e", "a", "d"} {
		h, q := r.handleBenchEventLocked(ui.Event{Type: ui.KeyboardEvent, ID: ch})
		if h || q {
			r.model.mu.Unlock()
			t.Fatalf("handlingSim should bypass bench hotkey %q", ch)
		}
	}
	r.model.mu.Unlock()
	b.handlingSim = false

	// toggleDock must not persist ~/.pollytool/config during bench runs.
	r.model.mu.Lock()
	r.toggleDock(floatChecklist)
	r.model.mu.Unlock()
	if _, err := os.Stat(filepath.Join(configDir, "config")); !os.IsNotExist(err) {
		t.Fatalf("expected no config file written during bench, stat err=%v", err)
	}

	// Human 'q' triggers quit.
	r.model.mu.Lock()
	handled, quit = r.handleBenchEventLocked(ui.Event{Type: ui.KeyboardEvent, ID: "q"})
	r.model.mu.Unlock()
	if !handled || !quit {
		t.Fatalf("q should quit: handled=%v quit=%v", handled, quit)
	}
	if !strings.Contains(b.hudRow(120), "BENCH") {
		t.Fatalf("expected hudRow to include BENCH, got %q", b.hudRow(120))
	}
}

func TestBenchProfileAndOutFlags(t *testing.T) {
	dir := t.TempDir()
	cpuPath := filepath.Join(dir, "cpu.prof")
	memPath := filepath.Join(dir, "mem.prof")
	outPath := filepath.Join(dir, "report.txt")

	cmd := benchCommand()
	if err := cmd.Run(context.Background(), []string{
		"bench",
		"--headless",
		"--turns", "2",
		"--no-autopilot",
		"--cpuprofile", cpuPath,
		"--memprofile", memPath,
		"--out", outPath,
	}); err != nil {
		t.Fatalf("bench command error: %v", err)
	}

	for _, p := range []string{cpuPath, memPath, outPath} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
		if info.Size() == 0 {
			t.Fatalf("expected non-empty output at %s", p)
		}
	}
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read %s: %v", outPath, err)
	}
	if !strings.Contains(string(raw), "polly bench (headless") {
		t.Fatalf("unexpected report file contents: %q", string(raw))
	}
}
