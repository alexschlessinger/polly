package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
	"github.com/alexschlessinger/pollytool/worktree"
)

// workspaceChangeState owns a session's immutable baseline and serializes
// observations. Tool history stays independent of the latest workspace report.
type workspaceChangeState struct {
	mu            sync.Mutex
	tracker       *worktree.ChangeTracker
	baseline      *sessions.WorkspaceBaseline
	reason        string
	closed        bool
	lastData      []byte
	lastReport    *tools.FileChanges
	startupDone   chan struct{}
	ready         chan struct{}
	cancelStartup context.CancelFunc
	startupErr    error
	initialReport *artifacts.Ref
}

// startWorkspaceChanges publishes only the lifecycle handles. The worker owns
// the result until startupDone closes; metadata is committed by the caller of
// finishWorkspaceChanges, on the UI thread for managed sessions.
func (s *conversationState) startWorkspaceChanges(ctx context.Context, tracker *worktree.ChangeTracker) {
	if tracker == nil {
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	state := &workspaceChangeState{tracker: tracker, startupDone: make(chan struct{}), ready: make(chan struct{}), cancelStartup: cancel}
	s.workspaceChanges = state
	go func() {
		defer cancel()
		defer func() {
			state.mu.Lock()
			state.startupErr = context.Cause(ctx)
			state.mu.Unlock()
			close(state.startupDone)
		}()
		s.prepareWorkspaceBaseline(ctx, tracker)
		if ctx.Err() != nil {
			return
		}
		state.mu.Lock()
		reason, baseline := state.reason, state.baseline
		state.mu.Unlock()
		report := tools.FileChanges{Reason: reason}
		if reason == "" && baseline != nil {
			var err error
			report, err = tracker.WorkspaceChanges(ctx, baseline.Root, baseline.Tree)
			if err != nil {
				report = tools.FileChanges{Root: baseline.Root, Reason: err.Error()}
			}
		}
		lastData, _ := json.Marshal(report)
		report.ObservedAt = time.Now().UTC()
		data, err := json.Marshal(report)
		var initialReport *artifacts.Ref
		if err == nil {
			var ref artifacts.Ref
			ref, err = s.artifactStore.Put(ctx, artifacts.Blob{Kind: artifacts.KindBinary, MIMEType: "application/json", Name: "workspace-changes.json", Data: data})
			if err == nil {
				initialReport = &ref
			}
		}
		if err != nil {
			lastData = nil
			report.Reason = "could not save workspace changes: " + err.Error()
			report.Tracked = false
		}
		state.mu.Lock()
		state.lastData = lastData
		state.initialReport = initialReport
		state.lastReport = &report
		state.mu.Unlock()
	}()
}

func (s *conversationState) workspaceChangesPending() bool {
	if s == nil || s.workspaceChanges == nil || s.workspaceChanges.ready == nil {
		return false
	}
	select {
	case <-s.workspaceChanges.ready:
		return false
	default:
		return true
	}
}

func (s *conversationState) waitWorkspaceChanges(ctx context.Context) error {
	if s == nil || s.workspaceChanges == nil || s.workspaceChanges.ready == nil {
		return nil
	}
	state := s.workspaceChanges
	select {
	case <-state.ready:
		state.mu.Lock()
		defer state.mu.Unlock()
		return state.startupErr
	default:
	}
	select {
	case <-state.ready:
		state.mu.Lock()
		defer state.mu.Unlock()
		return state.startupErr
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// finishWorkspaceChanges never waits for Git. Its caller serializes this
// metadata update with UI commands before releasing queued input.
func (s *conversationState) finishWorkspaceChanges(ctx context.Context) bool {
	if !s.workspaceChangesPending() {
		return false
	}
	state := s.workspaceChanges
	select {
	case <-state.startupDone:
	default:
		return false
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if !s.workspaceChangesPending() {
		return false
	}
	defer close(state.ready)
	if state.startupErr != nil {
		return true
	}
	if err := updateMetadata(ctx, s.session, func(md *sessions.Metadata) {
		if state.baseline != nil {
			md.ChangeBaseline = state.baseline
		}
		if state.initialReport != nil {
			md.WorkspaceChanges = state.initialReport
		}
	}); err != nil {
		state.reason = "could not save workspace baseline: " + err.Error()
		state.lastData = nil
		state.lastReport = &tools.FileChanges{Reason: state.reason}
	}
	return true
}

func (s *conversationState) prepareWorkspaceBaseline(ctx context.Context, tracker *worktree.ChangeTracker) {
	state := s.workspaceChanges
	md, err := s.session.GetMetadata(ctx)
	if err != nil {
		state.reason = err.Error()
		return
	}
	if md.ChangeBaseline != nil {
		state.baseline = md.ChangeBaseline
		root := s.toolRegistry.ExecutionRoot()
		if root == "" {
			root, _ = os.Getwd()
		}
		if resolved, err := filepath.EvalSymlinks(root); err == nil {
			root = resolved
		}
		if !sandbox.PathWithin(root, state.baseline.Root) {
			state.reason = "session baseline belongs to another workspace: " + state.baseline.Root
			return
		}
		reader, err := s.artifactStore.Open(ctx, state.baseline.Pack.ID)
		if err != nil {
			state.reason = "saved baseline unavailable: " + err.Error()
			return
		}
		pack, err := io.ReadAll(io.LimitReader(reader, worktree.ChangeMaxBaselineBytes+1))
		_ = reader.Close()
		if err == nil {
			err = tracker.RestoreBaseline(ctx, worktree.ChangeBaseline{Root: state.baseline.Root, Tree: state.baseline.Tree, Pack: pack})
		}
		if err != nil {
			state.reason = "saved baseline unavailable: " + err.Error()
		}
	} else {
		baseline, reason := s.captureAndStoreBaseline(ctx, tracker)
		if reason != "" {
			state.reason = reason
			return
		}
		state.baseline = baseline
	}
}

// captureAndStoreBaseline snapshots the execution root and persists the pack
// artifact. On failure or untracked root it returns a non-empty reason string.
func (s *conversationState) captureAndStoreBaseline(ctx context.Context, tracker *worktree.ChangeTracker) (*sessions.WorkspaceBaseline, string) {
	baseline, reason, err := tracker.CaptureBaseline(ctx, s.toolRegistry.ExecutionRoot())
	if err != nil {
		return nil, err.Error()
	}
	if reason != "" {
		return nil, reason
	}
	ref, err := s.artifactStore.Put(ctx, artifacts.Blob{Kind: artifacts.KindBinary, MIMEType: "application/x-git-packed-objects", Name: "workspace-baseline.pack", Data: baseline.Pack})
	if err != nil {
		return nil, err.Error()
	}
	return &sessions.WorkspaceBaseline{Root: baseline.Root, Tree: baseline.Tree, Pack: ref}, ""
}

// refreshWorkspaceChanges also runs after cancellation: files written before
// a command failed still belong in the net report. Errors become visible
// coverage information and never turn a successful tool into a failure.
func (s *conversationState) refreshWorkspaceChanges(ctx context.Context) *tools.FileChanges {
	state := s.workspaceChanges
	if state == nil {
		return nil
	}
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if err := s.waitWorkspaceChanges(refreshCtx); err != nil {
		return nil
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.closed {
		return nil
	}
	ctx = refreshCtx
	if state.baseline == nil && state.reason == worktree.ChangeReasonNotRepository {
		s.adoptWorkspaceBaseline(ctx)
	}
	report := tools.FileChanges{Reason: state.reason}
	if state.reason == "" && state.baseline != nil {
		var err error
		report, err = state.tracker.WorkspaceChanges(ctx, state.baseline.Root, state.baseline.Tree)
		if err != nil {
			report = tools.FileChanges{Root: state.baseline.Root, Reason: err.Error()}
		}
	}
	semantic, err := json.Marshal(report)
	if err == nil && state.lastReport != nil && bytes.Equal(semantic, state.lastData) {
		return state.lastReport
	}
	report.ObservedAt = time.Now().UTC()
	data, err := json.Marshal(report)
	if err == nil {
		var ref artifacts.Ref
		ref, err = s.artifactStore.Put(ctx, artifacts.Blob{Kind: artifacts.KindBinary, MIMEType: "application/json", Name: "workspace-changes.json", Data: data})
		if err == nil {
			err = updateMetadata(ctx, s.session, func(md *sessions.Metadata) { md.WorkspaceChanges = &ref })
		}
	}
	if err != nil {
		report.Reason = "could not save workspace changes: " + err.Error()
		report.Tracked = false
	} else {
		state.lastData = semantic
		state.lastReport = &report
	}
	return &report
}

// adoptWorkspaceBaseline retries the baseline for a session that opened
// outside a repository, so a workspace initialized during the session is
// reported from that point on. The caller holds state.mu.
func (s *conversationState) adoptWorkspaceBaseline(ctx context.Context) {
	state := s.workspaceChanges
	saved, reason := s.captureAndStoreBaseline(ctx, state.tracker)
	if reason != "" {
		state.reason = reason
		return
	}
	if err := updateMetadata(ctx, s.session, func(md *sessions.Metadata) { md.ChangeBaseline = saved }); err != nil {
		state.reason = "could not save workspace baseline: " + err.Error()
		return
	}
	state.baseline = saved
	state.reason = ""
}

func loadWorkspaceChanges(ctx context.Context, md *sessions.Metadata, store artifacts.Store) *turnui.FileChanges {
	if md == nil || md.WorkspaceChanges == nil {
		return nil
	}
	unavailable := func(err error) *turnui.FileChanges {
		return &turnui.FileChanges{Reason: "saved workspace changes unavailable: " + err.Error()}
	}
	if store == nil {
		return unavailable(fmt.Errorf("artifact store unavailable"))
	}
	reader, err := store.Open(ctx, md.WorkspaceChanges.ID)
	if err != nil {
		return unavailable(err)
	}
	defer reader.Close()
	var report tools.FileChanges
	if err = json.NewDecoder(io.LimitReader(reader, 4<<20)).Decode(&report); err != nil {
		return unavailable(err)
	}
	return workspaceChangesPresentation(&report)
}

func workspaceChangesPresentation(report *tools.FileChanges) *turnui.FileChanges {
	if report == nil {
		return nil
	}
	changes := &turnui.FileChanges{ObservedAt: report.ObservedAt, Root: report.Root, Tracked: report.Tracked, Reason: report.Reason, Truncated: report.Truncated, Omitted: report.Omitted}
	for _, c := range report.Changes {
		changes.Changes = append(changes.Changes, turnui.FileChange{Path: c.Path, Kind: c.Kind, Additions: c.Additions, Deletions: c.Deletions, Diff: c.Diff, Truncated: c.Truncated, Binary: c.Binary, CountsUnknown: c.CountsUnknown})
	}
	return changes
}

// workspaceChangesUI is the optional TurnUI capability for receiving net
// workspace change reports at turn boundaries.
type workspaceChangesUI interface {
	RecordWorkspaceChanges(*tools.FileChanges)
}

// noteWorkspaceWriter records a call that may change the workspace. A tool
// that does not declare ReadsOnly counts, so an unknown tool never suppresses
// the turn's report. Calls run concurrently, so the flag is atomic.
func (t *turnExecution) noteWorkspaceWriter(name string) {
	if t.wroteWorkspace.Load() {
		return
	}
	if tool, ok := t.state.toolRegistry.Get(name); ok && !tools.ReadsOnly(tool) {
		t.wroteWorkspace.Store(true)
	}
}

func (t *turnExecution) refreshWorkspaceChanges() {
	if !t.turnUI.TurnPersistenceAllowed() {
		return
	}
	report := t.state.refreshWorkspaceChanges(t.ctx)
	if ui, ok := t.turnUI.(workspaceChangesUI); ok && report != nil {
		ui.RecordWorkspaceChanges(report)
	}
}

func (state *workspaceChangeState) stopStartup() {
	if state.cancelStartup != nil {
		state.cancelStartup()
		<-state.startupDone
		state.mu.Lock()
		defer state.mu.Unlock()
		select {
		case <-state.ready:
		default:
			state.startupErr = context.Canceled
			close(state.ready)
		}
	}
}

func (state *workspaceChangeState) close() error {
	state.stopStartup()
	state.mu.Lock()
	defer state.mu.Unlock()
	state.closed = true
	return state.tracker.Close()
}

func (state *workspaceChangeState) currentReport() *tools.FileChanges {
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.lastReport
}

// installChangeTracker builds the session's workspace observer: Git snapshots
// kept under ~/.pollytool/changes. The tracker is deliberately not attached to
// the registry, so no tool takes a before/after snapshot of its own; the
// conversation reports the net workspace state once per turn instead. A
// tracker that cannot be built only costs the report, so failures are logged
// and the conversation opens without one.
func installChangeTracker(registry *tools.ToolRegistry, privatePaths []string) *worktree.ChangeTracker {
	home, err := os.UserHomeDir()
	if err != nil {
		slog.Debug("change tracking disabled", "error", err)
		return nil
	}
	tracker, err := worktree.NewChangeTracker(registry, filepath.Join(home, ".pollytool", "changes"), privatePaths, worktree.ChangeLimits{})
	if err != nil {
		slog.Debug("change tracking disabled", "error", err)
		return nil
	}
	return tracker
}
