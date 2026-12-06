package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/worktree"
)

// prepareWorkspaceChanges starts the baseline worker and waits for it, the
// synchronous order a test wants when there is no REPL loop to finish it.
func prepareWorkspaceChanges(t *testing.T, ctx context.Context, state *conversationState, tracker *worktree.ChangeTracker) {
	t.Helper()
	state.startWorkspaceChanges(ctx, tracker)
	if state.workspaceChanges == nil {
		return
	}
	select {
	case <-state.workspaceChanges.startupDone:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	state.finishWorkspaceChanges(ctx)
}

func TestNoteWorkspaceWriter(t *testing.T) {
	registry := tools.NewToolRegistry(nil, tools.WithNativeTools(), tools.WithUnsafeNoSandbox())
	t.Cleanup(func() { registry.Close() })
	for _, name := range []string{"read_file", "list_dir", "bash"} {
		if _, err := registry.LoadToolAuto(name); err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
	}
	turn := &turnExecution{state: &conversationState{toolRegistry: registry}}
	for _, name := range []string{"read_file", "list_dir", "no_such_tool"} {
		turn.noteWorkspaceWriter(name)
		if turn.wroteWorkspace.Load() {
			t.Fatalf("%s marked the turn as a workspace writer", name)
		}
	}
	turn.noteWorkspaceWriter("bash")
	if !turn.wroteWorkspace.Load() {
		t.Fatal("bash did not mark the turn as a workspace writer")
	}
}

func TestWorkspaceChangesOverrideToolHistory(t *testing.T) {
	m := newReplModel()
	call := messages.ChatMessageToolCall{ID: "edit", Name: "edit_file"}
	m.displayCatalog.setResult(call, toolDataResult(t, call, "", editChanges("x.txt")))
	report := tools.FileChanges{Root: "/w", Tracked: true, Changes: []tools.FileChange{tools.DiffFileChange("new.txt", "", "new\n", false, true)}}
	m.setWorkspaceChanges(workspaceChangesPresentation(&report))
	a, d, n := m.changeStats()
	if a != 1 || d != 0 || n != 1 {
		t.Fatalf("net stats: +%d -%d %d files", a, d, n)
	}
	report.Changes = nil
	m.setWorkspaceChanges(workspaceChangesPresentation(&report))
	if a, d, n = m.changeStats(); a != 0 || d != 0 || n != 0 {
		t.Fatalf("reverted stats: %d %d %d", a, d, n)
	}
}

func TestWorkspaceChangesArtifactReload(t *testing.T) {
	ctx := context.Background()
	store := testOpenMemoryStore(t, nil)
	session, err := store.Acquire(ctx, "changes", sessions.AcquireOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	report := tools.FileChanges{Root: "/w", Tracked: true, Changes: []tools.FileChange{tools.DiffFileChange("new.txt", "", "new\n", false, true)}}
	data, _ := json.Marshal(report)
	ref, err := session.ArtifactStore().Put(ctx, artifacts.Blob{Kind: artifacts.KindBinary, Data: data})
	if err != nil {
		t.Fatal(err)
	}
	md, err := session.GetMetadata(ctx)
	if err != nil {
		t.Fatal(err)
	}
	md.WorkspaceChanges = &ref
	if err = session.SetMetadata(ctx, md); err != nil {
		t.Fatal(err)
	}
	md, err = session.GetMetadata(ctx)
	if err != nil {
		t.Fatal(err)
	}
	restored := loadWorkspaceChanges(ctx, md, session.ArtifactStore())
	if restored == nil || !restored.Tracked || len(restored.Changes) != 1 || restored.Changes[0].Path != "new.txt" {
		t.Fatalf("restored: %+v", restored)
	}
	copy := childDisplayCopy(&replModel{replTranscriptState: replTranscriptState{workspaceChanges: restored}})
	if copy.workspaceChanges != restored {
		t.Fatal("display copy lost workspace report")
	}
}

func TestWorkspaceChangesSessionResumeAndClear(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fixture")
	}
	ctx := context.Background()
	root := t.TempDir()
	t.Chdir(root)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	git("config", "user.name", "test")
	git("config", "user.email", "test@example.invalid")
	write("a.txt", "before\n")
	git("add", ".")
	git("commit", "-qm", "base")
	write("new.txt", "untracked\n")
	store := testOpenMemoryStore(t, nil)
	cache := t.TempDir()
	open := func() *conversationState {
		t.Helper()
		session, err := store.Acquire(ctx, "net", sessions.AcquireOptions{})
		if err != nil {
			t.Fatal(err)
		}
		registry := tools.NewToolRegistry(nil, tools.WithUnsafeNoSandbox())
		tracker, err := worktree.NewChangeTracker(registry, cache, nil, worktree.ChangeLimits{})
		if err != nil {
			t.Fatal(err)
		}
		state := &conversationState{session: session, toolRegistry: registry, artifactStore: session.ArtifactStore()}
		prepareWorkspaceChanges(t, ctx, state, tracker)
		if state.workspaceChanges.reason != "" {
			t.Fatal(state.workspaceChanges.reason)
		}
		return state
	}
	first := open()
	write("a.txt", "after\n")
	report := first.refreshWorkspaceChanges(ctx)
	if again := first.refreshWorkspaceChanges(ctx); again != report {
		t.Fatal("unchanged report was persisted again")
	}
	if !report.Tracked || len(report.Changes) != 2 {
		t.Fatalf("first report: %+v", report)
	}
	if err := first.session.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(cache); err != nil {
		t.Fatal(err)
	}
	second := open()
	defer second.Close()
	md, err := second.session.GetMetadata(ctx)
	if err != nil {
		t.Fatal(err)
	}
	restored := loadWorkspaceChanges(ctx, md, second.artifactStore)
	if restored == nil || !restored.Tracked || len(restored.Changes) != 2 || !strings.Contains(restored.Changes[0].Diff, "-before\n+after\n") {
		t.Fatalf("resumed baseline: %+v", restored)
	}
	write("a.txt", "before\n")
	report = second.refreshWorkspaceChanges(ctx)
	if !report.Tracked || len(report.Changes) != 1 || report.Changes[0].Path != "new.txt" {
		t.Fatalf("reverted resumed changes: %+v", report)
	}
}

func TestWorkspaceChangesIgnoreOlderAsyncReport(t *testing.T) {
	m := newReplModel()
	latest := &turnui.FileChanges{Tracked: true, ObservedAt: time.Now()}
	m.setWorkspaceChanges(latest)
	m.setWorkspaceChanges(&turnui.FileChanges{Tracked: true, ObservedAt: latest.ObservedAt.Add(-time.Second)})
	if m.workspaceChanges != latest {
		t.Fatal("older background refresh replaced a newer report")
	}
}

// Block after Git has captured the baseline but before it can be published.
// This keeps the startup ordering tests independent of machine speed.
type startupArtifactBarrier struct {
	artifacts.Store
	entered chan struct{}
	release chan struct{}
}

func (b *startupArtifactBarrier) Put(ctx context.Context, blob artifacts.Blob) (artifacts.Ref, error) {
	if blob.Name == "workspace-baseline.pack" {
		close(b.entered)
		select {
		case <-b.release:
		case <-ctx.Done():
			return artifacts.Ref{}, context.Cause(ctx)
		}
	}
	return b.Store.Put(ctx, blob)
}

func TestWorkspaceStartupAsync(t *testing.T) {
	for _, cancelStartup := range []bool{false, true} {
		t.Run(fmt.Sprint("cancel=", cancelStartup), func(t *testing.T) {
			root := t.TempDir()
			t.Chdir(root)
			for _, args := range [][]string{{"init", "-q"}, {"config", "user.name", "test"}, {"config", "user.email", "test@example.invalid"}} {
				if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
					t.Fatalf("git: %v %s", err, out)
				}
			}
			if err := os.WriteFile("a.txt", []byte("before\n"), 0600); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{{"add", "."}, {"commit", "-qm", "base"}} {
				if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
					t.Fatalf("git: %v %s", err, out)
				}
			}
			store := testOpenMemoryStore(t, nil)
			session, err := store.Acquire(context.Background(), "startup", sessions.AcquireOptions{})
			if err != nil {
				t.Fatal(err)
			}
			registry := tools.NewToolRegistry(nil, tools.WithUnsafeNoSandbox())
			tracker, err := worktree.NewChangeTracker(registry, t.TempDir(), nil, worktree.ChangeLimits{})
			if err != nil {
				t.Fatal(err)
			}
			barrier := &startupArtifactBarrier{Store: session.ArtifactStore(), entered: make(chan struct{}), release: make(chan struct{})}
			state := &conversationState{session: session, toolRegistry: registry, artifactStore: barrier}
			t.Cleanup(func() { _ = state.Close() })
			state.startWorkspaceChanges(session.Context(), tracker)
			select {
			case <-barrier.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("baseline did not reach barrier")
			}
			if !state.workspaceChangesPending() || state.finishWorkspaceChanges(context.Background()) {
				t.Fatal("startup completed before baseline was ready")
			}
			r := newManagedREPL(&appconfig.Config{}, "-", 0, 0)
			t.Cleanup(func() { _ = r.work.close() })
			if err := r.addTab(state); err != nil {
				t.Fatal(err)
			}
			r.model.mu.Lock()
			r.model.ed.SetText("hello")
			r.submitComposerLocked()
			r.model.ed.SetText("/swarm resume member")
			r.submitComposerLocked()
			r.model.mu.Unlock()
			if r.model.busy || len(r.model.queue) != 2 {
				t.Fatal("input was not held during startup")
			}
			runs := make(chan struct{}, 1)
			runTurn := func(context.Context, string, turnui.TurnUI) error { runs <- struct{}{}; return nil }
			r.startQueued(context.Background(), r.visibleTab(), runTurn)
			if len(runs) != 0 || r.visibleTab().turnDone != nil {
				t.Fatal("queued turn ran before baseline")
			}
			waitCtx, cancel := context.WithCancel(context.Background())
			cancel()
			if err := state.waitWorkspaceChanges(waitCtx); !errors.Is(err, context.Canceled) {
				t.Fatalf("wait cancellation: %v", err)
			}
			if cancelStartup {
				state.workspaceChanges.stopStartup()
				if err := state.waitWorkspaceChanges(context.Background()); !errors.Is(err, context.Canceled) {
					t.Fatalf("closed startup did not release waiters: %v", err)
				}
				select {
				case <-state.workspaceChanges.startupDone:
				default:
					t.Fatal("stop did not join worker")
				}
				md, err := session.GetMetadata(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				if md.ChangeBaseline != nil {
					t.Fatal("canceled startup persisted baseline")
				}
				return
			}
			if err := updateMetadata(context.Background(), session, func(md *sessions.Metadata) { md.Description = "edited while loading" }); err != nil {
				t.Fatal(err)
			}
			close(barrier.release)
			select {
			case <-state.workspaceChanges.startupDone:
			case <-time.After(5 * time.Second):
				t.Fatal("worker did not finish")
			}
			if !state.finishWorkspaceChanges(context.Background()) || state.workspaceChangesPending() {
				t.Fatal("completed startup not published")
			}
			md, err := session.GetMetadata(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if md.Description != "edited while loading" || md.ChangeBaseline == nil || md.WorkspaceChanges == nil {
				t.Fatalf("startup lost metadata: %+v", md)
			}
			if report := state.workspaceChanges.currentReport(); report == nil || !report.Tracked || report.Reason != "" {
				t.Fatalf("initial report: %+v", report)
			}
			r.startQueued(context.Background(), r.visibleTab(), runTurn)
			select {
			case <-runs:
			case <-time.After(time.Second):
				t.Fatal("queued turn did not start after baseline")
			}
			<-r.visibleTab().turnDone
			r.visibleTab().turnCancel()
			if err := os.WriteFile("a.txt", []byte("after\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if report := state.refreshWorkspaceChanges(context.Background()); report == nil || len(report.Changes) != 1 {
				t.Fatalf("fresh baseline cannot report edits without reimport: %+v", report)
			}
		})
	}
}

func TestWorkspaceChangesAdoptsInitializedRepository(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fixture")
	}
	ctx := context.Background()
	root := t.TempDir()
	t.Chdir(root)
	store := testOpenMemoryStore(t, nil)
	cache := t.TempDir()
	open := func() *conversationState {
		t.Helper()
		session, err := store.Acquire(ctx, "init", sessions.AcquireOptions{})
		if err != nil {
			t.Fatal(err)
		}
		registry := tools.NewToolRegistry(nil, tools.WithUnsafeNoSandbox())
		tracker, err := worktree.NewChangeTracker(registry, cache, nil, worktree.ChangeLimits{})
		if err != nil {
			t.Fatal(err)
		}
		state := &conversationState{session: session, toolRegistry: registry, artifactStore: session.ArtifactStore()}
		prepareWorkspaceChanges(t, ctx, state, tracker)
		return state
	}
	first := open()
	if first.workspaceChanges.reason != worktree.ChangeReasonNotRepository {
		t.Fatalf("plain directory: %q", first.workspaceChanges.reason)
	}
	if report := first.refreshWorkspaceChanges(ctx); report == nil || report.Tracked || report.Reason != worktree.ChangeReasonNotRepository {
		t.Fatalf("plain directory report: %+v", report)
	}
	git := exec.Command("git", "init", "-q")
	git.Dir = root
	if out, err := git.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(root, "new.txt"), []byte("untracked\n"), 0600); err != nil {
		t.Fatal(err)
	}
	report := first.refreshWorkspaceChanges(ctx)
	if report == nil || !report.Tracked || len(report.Changes) != 1 || report.Changes[0].Path != "new.txt" {
		t.Fatalf("after init: %+v", report)
	}
	md, err := first.session.GetMetadata(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if md.ChangeBaseline == nil {
		t.Fatal("adopted baseline not saved")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second := open()
	defer second.Close()
	if second.workspaceChanges.reason != "" {
		t.Fatal(second.workspaceChanges.reason)
	}
	if report := second.refreshWorkspaceChanges(ctx); report == nil || !report.Tracked || len(report.Changes) != 1 {
		t.Fatalf("resumed adopted baseline: %+v", report)
	}
}
