package swarm

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/worktree"
)

func TestGoGitHostedConflictAndRecovery(t *testing.T) {
	t.Setenv("PATH", "")
	ctx := t.Context()
	store, err := sessions.OpenStore(sessions.StoreConfig{Mode: sessions.ModeMemory})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	parent, err := store.Acquire(ctx, "parent", sessions.AcquireOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	registry := tools.NewToolRegistry(nil)
	defer registry.Close()
	root := t.TempDir()
	target := filepath.Join(root, "main.lua")
	if err = os.WriteFile(target, []byte("initial"), 0600); err != nil {
		t.Fatal(err)
	}
	set := &independentToolset{}
	var edits atomic.Int32
	model := modelFunc(func(_ context.Context, req *llm.CompletionRequest) messages.ChatMessage {
		if req.Messages[len(req.Messages)-1].Role == messages.MessageRoleTool {
			return answer("done")
		}
		if names := toolNames(req); !slices.Equal(names, []string{"write_root"}) {
			t.Errorf("worker tools = %v", names)
		}
		system := req.Messages[0].Content
		if strings.Contains(system, "git log") || strings.Contains(system, "$TMPDIR") || strings.Contains(system, "swarm_publish") {
			t.Error("member instructed to run local commands")
		}
		if !strings.Contains(system, "file changes are captured") {
			t.Error("editing worker missing capture instructions")
		}
		next := edits.Add(1)
		if next > 3 {
			return answer("unexpected worker")
		}
		content := []string{"left", "right", "resolved"}[next-1]
		return iterationTool("edit", "write_root", fmt.Sprintf(`{"name":"main.lua","content":%q}`, content))
	})
	cfg := Config{
		Store: store, Parent: parent, Registry: registry, Client: model,
		OpenTools: set.open, OpenWorktrees: worktree.NewGoGit, Root: root, Directory: t.TempDir(),
		Agent: llm.AgentConfig{Builtins: []string{}, MaxIterations: 4},
		PrepareMember: func(_ context.Context, _ sessions.Session, reg *tools.ToolRegistry) (string, error) {
			if reg.HasSandbox() || reg.UnsafeNoSandbox() {
				return "", fmt.Errorf("worker has process authority")
			}
			for _, tool := range reg.All() {
				if tool.GetName() != "write_root" {
					reg.Remove(tool.GetName())
				}
			}
			return "", nil
		},
	}
	r, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if r != nil {
			r.Close()
		}
	}()
	restart := func() {
		t.Helper()
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
		r, err = New(cfg)
		if err != nil {
			t.Fatal(err)
		}
	}
	run := func(label, snapshot string) TaskReference {
		t.Helper()
		result, err := r.Agent(ctx, "", AgentRequest{Label: label, Task: "edit", Snapshot: snapshot, CallID: label})
		if err != nil || result.Value != "done" {
			t.Fatalf("agent %s: %+v %v", label, result, err)
		}
		return TaskReference{Task: result.Task, Revision: result.Revision}
	}
	refs := []TaskReference{run("left", ""), run("right", "")}
	c, err := r.PrepareIntegration(ctx, refs, "tree")
	if err != nil || c.Status != "conflicted" || len(c.Conflicts) != 1 {
		t.Fatalf("candidate: %+v %v", c, err)
	}
	if _, err = r.AcceptIntegration(ctx, c.ID); err == nil {
		t.Fatal("accepted conflicts")
	}
	if err = r.Close(); err != nil {
		t.Fatal(err)
	}
	wrong := cfg
	wrong.Directory = t.TempDir()
	if recovered, err := New(wrong); err == nil {
		recovered.Close()
		t.Fatal("accepted an unrelated private store")
	}
	r, err = New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	repair := run("repair", c.Merged.ID)
	revised, err := r.ReviseIntegration(ctx, c.ID, repair)
	if err != nil || revised.Status != "ready" || len(revised.Repairs) != 1 {
		t.Fatalf("revised: %+v %v", revised, err)
	}
	if _, err = r.AcceptIntegration(ctx, revised.ID); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "initial" {
		t.Fatalf("parent changed before apply: %q %v", data, err)
	}
	if len(set.scopes) != 3 {
		t.Fatalf("worker scopes: %v", set.scopes)
	}
	seen := map[string]bool{}
	for _, scope := range set.scopes {
		if seen[scope.Root] || scope.Root == r.config.Root || len(scope.ReadPaths) != 0 || len(scope.Grant.DeniedWrites) != 0 || !slices.Contains(scope.Grant.DeniedReads, r.config.Root) {
			t.Fatalf("invalid private scope %+v", scope)
		}
		seen[scope.Root] = true
	}
	// Simulate a crash on each side of the write boundary. Recovery observes
	// files. Only an explicit retry may write them.
	applying := func() {
		t.Helper()
		if err := r.update(ctx, func(s *State) error {
			s.Applies[revised.ID] = &ApplyRecord{ID: revised.ID, Plan: revised.Plan, Tasks: candidateReferences(revised), Status: "applying"}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	applying()
	restart()
	assertRecovery := func(want string) *State {
		t.Helper()
		state, err := r.State(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if record := state.Applies[revised.ID]; record == nil || record.Status != want {
			t.Fatalf("recovered receipt = %+v, want %s", record, want)
		}
		return state
	}
	assertRecovery("not_applied")
	applying()
	manager, err := r.manager(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = manager.WriteApply(ctx, revised.Plan); err != nil {
		t.Fatal(err)
	}
	restart()
	state := assertRecovery("applied")
	for _, task := range state.Tasks {
		if task.Status != "done" {
			t.Fatal(task.Status)
		}
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "resolved" {
		t.Fatalf("parent: %q %v", data, err)
	}
	if err = os.WriteFile(target, []byte("user"), 0600); err != nil {
		t.Fatal(err)
	}
	if receipt, err := r.ApplyIntegration(ctx, revised.ID); err != nil || receipt.Status != "applied" {
		t.Fatalf("receipt: %+v %v", receipt, err)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "user" {
		t.Fatalf("replayed write: %q %v", data, err)
	}
}

func TestGoGitRejectsNativeSandbox(t *testing.T) {
	t.Parallel()
	r := runtimeTest(t, doneModel(), 1, 1)
	sandboxRuntime(t, r)
	r.config.OpenWorktrees = worktree.NewGoGit
	if _, err := r.manager(t.Context()); err == nil || !strings.Contains(err.Error(), "native sandbox policy") {
		t.Fatalf("opened a private workspace with a native sandbox policy: %v", err)
	}
	if r.worktreesReady.Load() != nil {
		t.Fatal("published the rejected workspace manager")
	}
}

func TestGoGitReadOnlyInstructions(t *testing.T) {
	t.Parallel()
	model := modelFunc(func(_ context.Context, req *llm.CompletionRequest) messages.ChatMessage {
		system := req.Messages[0].Content
		if !strings.Contains(system, "private copy") || !strings.Contains(system, "read-only") || strings.Contains(system, "file changes are captured") {
			t.Error("expected read-only directions without automatic edit capture")
		}
		return answer("inspected")
	})
	r := runtimeWithToolset(t, runtimeTest(t, model, 1, 1), &independentToolset{}, func(c *Config) {
		c.OpenWorktrees = worktree.NewGoGit
	})
	result, err := r.Agent(t.Context(), "", AgentRequest{Label: "Inspect", Task: "inspect", Tools: []string{"read_mem"}, ReadOnly: true})
	if err != nil || result.Value != "inspected" {
		t.Fatalf("read-only worker: %+v %v", result, err)
	}
}
