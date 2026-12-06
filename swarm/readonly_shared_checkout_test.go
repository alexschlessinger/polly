package swarm

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/internal/ids"
	"github.com/alexschlessinger/pollytool/internal/scratch"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/subagent"
	swarmstate "github.com/alexschlessinger/pollytool/swarm/internal/state"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

func initSharedGitRepo(t *testing.T, root string, files map[string]string) {
	t.Helper()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	runGit("init", "-q")
	if err := os.WriteFile(filepath.Join(root, "base.txt"), []byte("committed base\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "base.txt")
	runGit("-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "-qm", "base")
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func occupiedWorktreeSlots(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var dirs []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		tree := filepath.Join(dir, entry.Name(), "tree")
		if _, err := os.Lstat(tree); err == nil {
			dirs = append(dirs, tree)
		}
	}
	return dirs
}

func TestSharedReadOnlyCheckoutAndPrivateScratchIsolation(t *testing.T) {
	t.Parallel()
	skipIfWindows(t)

	const workers = 8
	entered := make(chan struct{}, workers)
	release := make(chan struct{})
	var once sync.Once
	model := modelFunc(func(ctx context.Context, _ *llm.CompletionRequest) messages.ChatMessage {
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			return answer("canceled")
		}
		return answer("done")
	})

	r := runtimeTest(t, model, workers+2, workers+2)
	sandboxRuntime(t, r)
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	suspendAutoRelease(t, r)
	initSharedGitRepo(t, r.config.Root, map[string]string{"dirty.txt": "shared snapshot input\n"})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Launch all read-only workers concurrently so they coalesce capture and
	// share one immutable read-only Git checkout.
	results := make([]subagent.Result, workers)
	errs := make([]error, workers)
	// One batch, as a parent's parallel spawn calls are: its spawns share a
	// capture, where unrelated concurrent spawns may each take their own.
	batch := withCaptureBatch(ctx, newCaptureBatch())
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			results[i], errs[i] = r.Spawn(batch, subagent.Request{
				Label:      fmt.Sprintf("reader %d", i),
				Task:       "inspect repository",
				ReadOnly:   true,
				Background: true,
			})
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("spawn %d: %v", i, err)
		}
	}
	for range workers {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("read-only workers did not run concurrently")
		}
	}

	s, err := r.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Contexts) != workers {
		t.Fatalf("contexts = %d, want %d", len(s.Contexts), workers)
	}
	if slots := occupiedWorktreeSlots(t, r.config.Directory); len(slots) != 1 {
		t.Fatalf("occupied worktree slots = %d (%v), want 1 shared read-only slot", len(slots), slots)
	}

	var sharedRoot, sharedCheckoutID string
	scratches := map[string]string{}
	roContexts := make([]*ExecutionContext, 0, workers)
	for _, c := range s.Contexts {
		if c.Checkout == nil || c.Root == r.config.Root {
			t.Fatalf("read-only context did not use isolated checkout: %+v", c)
		}
		if sharedRoot == "" {
			sharedRoot = c.Root
			sharedCheckoutID = c.Checkout.ID
		} else if c.Root != sharedRoot || c.Checkout.ID != sharedCheckoutID {
			t.Fatalf("read-only context %s did not share checkout: root=%s id=%s want root=%s id=%s", c.ID, c.Root, c.Checkout.ID, sharedRoot, sharedCheckoutID)
		}
		if c.Scratch == "" || c.Scratch != c.Checkout.ScratchDir() {
			t.Fatalf("context %s scratch mismatch: c.Scratch=%q checkout=%q", c.ID, c.Scratch, c.Checkout.ScratchDir())
		}
		if prev, dup := scratches[c.Scratch]; dup {
			t.Fatalf("contexts %s and %s shared scratch %s", prev, c.ID, c.Scratch)
		}
		scratches[c.Scratch] = c.ID
		roContexts = append(roContexts, c)
	}

	// Verify sandbox policy isolation between siblings sharing the same Root.
	for _, member := range roContexts {
		ec, err := r.contextPolicy(ctx, s, member)
		if err != nil {
			t.Fatal(err)
		}
		if !ec.ReadOnly || ec.Sandbox.DenyWrite {
			t.Fatalf("unexpected read-only policy: %+v", ec)
		}
		if err := sandbox.ReadAllowed(ec.Sandbox, filepath.Join(member.Root, "dirty.txt")); err != nil {
			t.Fatalf("member cannot read shared checkout: %v", err)
		}
		if err := sandbox.WriteAllowed(ec.Sandbox, filepath.Join(member.Root, "dirty.txt")); err == nil {
			t.Fatal("read-only member can write shared checkout")
		}
		if err := sandbox.WriteAllowed(ec.Sandbox, filepath.Join(member.Scratch, "note.txt")); err != nil {
			t.Fatalf("member cannot write its own scratch: %v", err)
		}
		if err := sandbox.ReadAllowed(ec.Sandbox, filepath.Join(r.config.Root, "dirty.txt")); err == nil {
			t.Fatal("read-only member can read live parent checkout")
		}
		if err := sandbox.WriteAllowed(ec.Sandbox, filepath.Join(member.Root, ".git")); err == nil {
			t.Fatal("read-only member can write checkout .git")
		}
		for _, sibling := range roContexts {
			if sibling.ID == member.ID {
				continue
			}
			if err := sandbox.ReadAllowed(ec.Sandbox, filepath.Join(sibling.Scratch, "note.txt")); err == nil {
				t.Fatalf("member %s can read sibling %s scratch %s", member.ID, sibling.ID, sibling.Scratch)
			}
			if err := sandbox.WriteAllowed(ec.Sandbox, filepath.Join(sibling.Scratch, "note.txt")); err == nil {
				t.Fatalf("member %s can write sibling %s scratch %s", member.ID, sibling.ID, sibling.Scratch)
			}
		}
	}

	once.Do(func() { close(release) })
	for _, child := range results {
		select {
		case <-child.Done:
		case <-ctx.Done():
			t.Fatal("read-only workers did not finish")
		}
	}
}

func TestSharedReadOnlyCheckoutProcessSandboxIsolation(t *testing.T) {
	if os.Getenv("POLLYTOOL_REQUIRE_SANDBOX_TESTS") != "1" {
		t.Skip("opt-in process sandbox")
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("sandbox platform")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	entered := make(chan struct{}, 3)
	release := make(chan struct{})
	var once sync.Once
	model := modelFunc(func(ctx context.Context, _ *llm.CompletionRequest) messages.ChatMessage {
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return answer("done")
	})

	r := runtimeTest(t, model, 3, 3)
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	suspendAutoRelease(t, r)
	initSharedGitRepo(t, r.config.Root, map[string]string{"dirty.txt": "parent secret\n"})
	t.Chdir(r.config.Root)

	cfg, err := sandbox.ParsePreset("workspace+git")
	if err != nil {
		t.Fatal(err)
	}
	registry := tools.NewToolRegistry(nil, tools.WithNativeTools(), tools.WithSandboxFactory(sandbox.New, cfg))
	defer registry.Close()
	for _, name := range []string{"read_file", "bash"} {
		if _, err := registry.LoadToolAuto(name); err != nil {
			t.Fatal(err)
		}
	}
	useRegistry(&r.config, registry)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// Launch 2 concurrent read-only workers and 1 exclusive editing worker.
	children := make([]subagent.Result, 3)
	errs := make([]error, 3)
	// One batch, as a parent's parallel spawn calls are: its spawns share a
	// capture, where unrelated concurrent spawns may each take their own.
	batch := withCaptureBatch(ctx, newCaptureBatch())
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Go(func() {
			children[i], errs[i] = r.Spawn(batch, subagent.Request{Label: fmt.Sprintf("reader %d", i), Task: "inspect", ReadOnly: true, Background: true})
		})
	}
	wg.Go(func() {
		children[2], errs[2] = r.Spawn(ctx, subagent.Request{Label: "editor", Task: "edit", ReadOnly: false, Background: true})
	})
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("spawn %d: %v", i, err)
		}
	}
	for range children {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("members did not start concurrently")
		}
	}

	s, err := r.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ro0 := s.Contexts[s.Members[children[0].Session].Context]
	ro1 := s.Contexts[s.Members[children[1].Session].Context]
	ed := s.Contexts[s.Members[children[2].Session].Context]
	if ro0.Root != ro1.Root || ro0.Checkout.ID != ro1.Checkout.ID {
		t.Fatalf("read-only peers did not share checkout: %+v vs %+v", ro0.Checkout, ro1.Checkout)
	}
	if ro0.Scratch == ro1.Scratch {
		t.Fatalf("read-only peers shared scratch %s", ro0.Scratch)
	}
	if ed.Root == ro0.Root || ed.Checkout.ID == ro0.Checkout.ID {
		t.Fatalf("editor shared read-only checkout: %s", ed.Root)
	}

	// Seed a private file in ro0's scratch and prove ro1 cannot read or write it.
	secret := filepath.Join(ro0.Scratch, "private.txt")
	if err := os.WriteFile(secret, []byte("ro0 only\n"), 0600); err != nil {
		t.Fatal(err)
	}
	assertGitInspectionIsolation(t, ctx, r, s, ro0, filepath.Join(r.config.Root, ".git"))
	assertGitInspectionIsolation(t, ctx, r, s, ro1, filepath.Join(r.config.Root, ".git"))

	ec1, err := r.contextPolicy(ctx, s, ro1)
	if err != nil {
		t.Fatal(err)
	}
	bound1, _, err := registry.BindExecutionContext(ec1, []string{"bash", "read_file"})
	if err != nil {
		t.Fatal(err)
	}
	defer bound1.Close()
	bash1, _ := bound1.Get("bash")
	read1, _ := bound1.Get("read_file")
	quote := func(path string) string { return "'" + strings.ReplaceAll(path, "'", "'\"'\"'") + "'" }
	for _, cmd := range []string{
		"cat " + quote(secret),
		"touch " + quote(filepath.Join(ro0.Scratch, "intrude")),
		"cat " + quote(filepath.Join(ed.Root, "dirty.txt")),
		"touch " + quote(filepath.Join(ed.Scratch, "intrude")),
		"touch dirty.txt",
	} {
		if out, err := bash1.Execute(ctx, map[string]any{"command": cmd}); err == nil {
			t.Errorf("read-only peer executed forbidden command %s: %s", cmd, out)
		}
	}
	if _, err := read1.Execute(ctx, map[string]any{"path": secret}); err == nil {
		t.Error("read-only peer read sibling scratch via read_file")
	}
	if out, err := read1.Execute(ctx, map[string]any{"path": "dirty.txt"}); err != nil || !strings.Contains(out, "parent secret") {
		t.Errorf("read-only peer failed to read shared checkout: %q %v", out, err)
	}

	once.Do(func() { close(release) })
	for _, child := range children {
		select {
		case <-child.Done:
		case <-ctx.Done():
			t.Fatal("members did not finish")
		}
	}
}

func TestSharedReadOnlyRefCountedReleaseAndConcurrentRelease(t *testing.T) {
	t.Parallel()
	skipIfWindows(t)

	r := scratchRuntime(t, doneModel(), true)
	sandboxRuntime(t, r)
	suspendAutoRelease(t, r)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := os.WriteFile(filepath.Join(r.config.Root, "data.txt"), []byte("shared\n"), 0600); err != nil {
		t.Fatal(err)
	}
	m, err := r.manager(ctx)
	if err != nil {
		t.Fatal(err)
	}
	base, err := m.Capture(ctx, r.config.Root)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.pinSnapshot(ctx, base); err != nil {
		t.Fatal(err)
	}

	// Create 3 read-only contexts explicitly pinned to the same snapshot so all
	// 3 share one checkout with 3 distinct private scratches.
	var ctxs []*ExecutionContext
	for range 3 {
		c, err := r.makeContext(ctx, r.ID, AgentRequest{ReadOnly: true, Snapshot: base.ID})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(c.Scratch, "marker"), []byte(c.ID), 0600); err != nil {
			t.Fatal(err)
		}
		ctxs = append(ctxs, c)
	}
	c1, c2, c3 := ctxs[0], ctxs[1], ctxs[2]
	if c1.Root != c2.Root || c2.Root != c3.Root || c1.Checkout.ID != c2.Checkout.ID || c2.Checkout.ID != c3.Checkout.ID {
		t.Fatalf("contexts did not share checkout: %+v %+v %+v", c1.Checkout, c2.Checkout, c3.Checkout)
	}
	if slots := occupiedWorktreeSlots(t, r.config.Directory); len(slots) != 1 {
		t.Fatalf("occupied slots = %d, want 1", len(slots))
	}

	// Release c1: c1's private scratch must disappear immediately, while the
	// shared checkout and c2/c3's scratches remain intact.
	if err := r.Cleanup(ctx, c1.ID); err != nil {
		t.Fatalf("cleanup c1: %v", err)
	}
	for _, path := range []string{c1.Scratch, c1.Scratch + ".owner"} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("c1 scratch retained %s: %v", path, err)
		}
	}
	if data, err := os.ReadFile(filepath.Join(c1.Root, "data.txt")); err != nil || string(data) != "shared\n" {
		t.Fatalf("shared checkout disturbed after releasing c1: %q %v", data, err)
	}
	for _, peer := range []*ExecutionContext{c2, c3} {
		if data, err := os.ReadFile(filepath.Join(peer.Scratch, "marker")); err != nil || string(data) != peer.ID {
			t.Fatalf("peer %s scratch disturbed: %q %v", peer.ID, data, err)
		}
	}

	// Assign c2 and c3 to two workflow controllers and release them CONCURRENTLY
	// to exercise ref-counted checkout teardown under parallel finishRelease.
	if err := r.edit(ctx, func(s *State) error {
		ownContext(s, c2.ID).Owner = "wf-2"
		ownContext(s, c3.ID).Owner = "wf-3"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h2 := &workflowHost{runtime: r, controller: "wf-2"}
	h3 := &workflowHost{runtime: r, controller: "wf-3"}
	defer h2.close()
	defer h3.close()

	var relWG sync.WaitGroup
	relErrs := make([]error, 2)
	relWG.Go(func() { _, relErrs[0] = h2.release(ctx, c2.ID) })
	relWG.Go(func() { _, relErrs[1] = h3.release(ctx, c3.ID) })
	relWG.Wait()
	for i, err := range relErrs {
		if err != nil {
			t.Fatalf("concurrent release %d: %v", i, err)
		}
	}

	// After the last peer releases, every scratch and the shared worktree slot
	// must be completely removed.
	after, err := r.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Contexts) != 0 {
		t.Fatalf("contexts remaining after last release: %+v", after.Contexts)
	}
	for _, path := range []string{
		c2.Scratch, c2.Scratch + ".owner",
		c3.Scratch, c3.Scratch + ".owner",
		c1.Root,
		filepath.Join(filepath.Dir(c1.Root), "owner"),
		filepath.Join(r.config.Directory, c1.Checkout.ID+".json"),
	} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("last release left %s behind: %v", path, err)
		}
	}
}

func TestSharedReadOnlyRefreshPreservesSiblingCheckoutAndScratch(t *testing.T) {
	t.Parallel()
	skipIfWindows(t)

	r := scratchRuntime(t, doneModel(), true)
	r = rebuildRuntime(t, r, func(c *Config) {
		c.MaxConcurrent = 4
		c.MaxExecutions = 8
	})
	sandboxRuntime(t, r)
	suspendAutoRelease(t, r)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := os.WriteFile(filepath.Join(r.config.Root, "version.txt"), []byte("v1\n"), 0600); err != nil {
		t.Fatal(err)
	}

	// Spawn 2 concurrent read-only workers sharing one checkout.
	children := make([]subagent.Result, 2)
	errs := make([]error, 2)
	// One batch, as a parent's parallel spawn calls are: its spawns share a
	// capture, where unrelated concurrent spawns may each take their own.
	batch := withCaptureBatch(ctx, newCaptureBatch())
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Go(func() {
			children[i], errs[i] = r.Spawn(batch, subagent.Request{Label: fmt.Sprintf("reader %d", i), Task: "inspect", ReadOnly: true, Background: true})
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("spawn %d: %v", i, err)
		}
	}
	for _, child := range children {
		<-child.Done
	}
	admitParent(t, r)

	before, err := r.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	c0 := before.Contexts[before.Members[children[0].Session].Context]
	c1 := before.Contexts[before.Members[children[1].Session].Context]
	if c0.Root != c1.Root || c0.Checkout.ID != c1.Checkout.ID {
		t.Fatalf("workers did not share checkout: %+v vs %+v", c0.Checkout, c1.Checkout)
	}
	if err := os.WriteFile(filepath.Join(c0.Scratch, "cache"), []byte("worker0"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c1.Scratch, "cache"), []byte("worker1"), 0600); err != nil {
		t.Fatal(err)
	}

	// Edit parent file and refresh worker 0 only.
	if err := os.WriteFile(filepath.Join(r.config.Root, "version.txt"), []byte("v2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.followupTask(ctx, children[0].Session, "re-inspect", "refresh-call", true); err != nil {
		t.Fatalf("refresh followup: %v", err)
	}
	awaitIdle(t, r, ctx)

	mid, err := r.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	refreshed := mid.Contexts[mid.Members[children[0].Session].Context]
	if refreshed == nil || refreshed.Root == c1.Root {
		t.Fatalf("refreshed worker did not get updated checkout: %+v", refreshed)
	}
	if data, err := os.ReadFile(filepath.Join(refreshed.Root, "version.txt")); err != nil || string(data) != "v2\n" {
		t.Fatalf("refreshed checkout contents = %q %v, want v2", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(refreshed.Scratch, "cache")); err != nil || string(data) != "worker0" {
		t.Fatalf("refreshed worker lost carried scratch: %q %v", data, err)
	}
	// Sibling c1's shared checkout (at v1) and private scratch must be untouched.
	if data, err := os.ReadFile(filepath.Join(c1.Root, "version.txt")); err != nil || string(data) != "v1\n" {
		t.Fatalf("sibling checkout disturbed: %q %v", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(c1.Scratch, "cache")); err != nil || string(data) != "worker1" {
		t.Fatalf("sibling scratch disturbed: %q %v", data, err)
	}

	// Releasing sibling c1 now removes the old shared checkout slot cleanly.
	if err := r.Cleanup(ctx, c1.ID); err != nil {
		t.Fatalf("cleanup sibling c1: %v", err)
	}
	if _, err := os.Lstat(c1.Root); !os.IsNotExist(err) {
		t.Fatalf("old shared checkout survived sibling cleanup: %v", err)
	}
}

func TestParentBatchCoalescesCaptureAndSequentialSpawnHasZeroStaleness(t *testing.T) {
	t.Parallel()
	skipIfWindows(t)

	const batchSize = 6
	var parentTurn atomic.Int32
	model := modelFunc(func(_ context.Context, req *llm.CompletionRequest) messages.ChatMessage {
		// Parent requests have no swarm member system prompt; members answer directly.
		for _, m := range req.Messages {
			if m.Role == messages.MessageRoleSystem && strings.Contains(m.Content, "You are a member of Polly swarm") {
				return answer("member done")
			}
		}
		switch parentTurn.Add(1) {
		case 1:
			calls := make([]messages.ChatMessageToolCall, batchSize)
			for i := range batchSize {
				calls[i] = messages.ChatMessageToolCall{
					ID:        fmt.Sprintf("spawn-%d", i),
					Name:      "spawn_agent",
					Arguments: tools.Result(map[string]any{"task_name": fmt.Sprintf("reader_%d", i), "message": "inspect file.txt", "read_only": true}),
				}
			}
			return messages.ChatMessage{Role: messages.MessageRoleAssistant, StopReason: messages.StopReasonToolUse, ToolCalls: calls}
		default:
			return answer("parent complete")
		}
	})

	r := runtimeTest(t, model, batchSize+2, batchSize+4)
	sandboxRuntime(t, r)
	suspendAutoRelease(t, r)
	initSharedGitRepo(t, r.config.Root, map[string]string{"file.txt": "version-1\n"})
	r.RegisterParentTools(r.config.Registry)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Run parent turn with MaxParallelTools=1 to prove batch capture memo
	// coalesces all 6 spawn_agent calls in the non-mutating batch even without
	// goroutine overlap.
	agent := llm.NewAgent(model, r.config.Registry, llm.AgentConfig{MaxIterations: 6, MaxParallelTools: 1})
	defer agent.Close()
	if _, err := r.RunParent(ctx, agent, &llm.CompletionRequest{Messages: messages.User("fan out")}, nil, nil); err != nil {
		t.Fatalf("RunParent: %v", err)
	}
	awaitIdle(t, r, ctx)

	s, err := r.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Snapshots) != 1 {
		t.Fatalf("batch of %d spawn_agent calls created %d snapshots, want 1", batchSize, len(s.Snapshots))
	}
	if len(s.Contexts) != batchSize {
		t.Fatalf("contexts = %d, want %d", len(s.Contexts), batchSize)
	}
	if slots := occupiedWorktreeSlots(t, r.config.Directory); len(slots) != 1 {
		t.Fatalf("occupied slots = %d, want 1", len(slots))
	}
	var batchRoot string
	for _, c := range s.Contexts {
		if batchRoot == "" {
			batchRoot = c.Root
		} else if c.Root != batchRoot {
			t.Fatalf("batch member used distinct root %s vs %s", c.Root, batchRoot)
		}
		if data, err := os.ReadFile(filepath.Join(c.Root, "file.txt")); err != nil || string(data) != "version-1\n" {
			t.Fatalf("batch member saw %q, want version-1", data)
		}
	}

	// Edit the file on disk and spawn sequentially: MUST capture fresh files
	// immediately with zero staleness!
	if err := os.WriteFile(filepath.Join(r.config.Root, "file.txt"), []byte("version-2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fresh, err := r.Spawn(ctx, subagent.Request{Label: "fresh reader", Task: "inspect updated file", ReadOnly: true})
	if err != nil {
		t.Fatalf("sequential spawn after edit: %v", err)
	}
	after, err := r.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	freshCtx := after.Contexts[after.Members[fresh.Session].Context]
	if freshCtx == nil || freshCtx.Root == batchRoot {
		t.Fatalf("sequential spawn after edit reused stale checkout: %+v", freshCtx)
	}
	if data, err := os.ReadFile(filepath.Join(freshCtx.Root, "file.txt")); err != nil || string(data) != "version-2\n" {
		t.Fatalf("sequential spawn saw stale file %q, want version-2", data)
	}
}

func TestMixedMutatingParentBatchDoesNotShareStaleCapture(t *testing.T) {
	t.Parallel()
	skipIfWindows(t)

	var parentTurn atomic.Int32
	model := modelFunc(func(_ context.Context, req *llm.CompletionRequest) messages.ChatMessage {
		for _, m := range req.Messages {
			if m.Role == messages.MessageRoleSystem && strings.Contains(m.Content, "You are a member of Polly swarm") {
				return answer("member done")
			}
		}
		if parentTurn.Add(1) == 1 {
			return messages.ChatMessage{
				Role:       messages.MessageRoleAssistant,
				StopReason: messages.StopReasonToolUse,
				ToolCalls: []messages.ChatMessageToolCall{
					{ID: "s1", Name: "spawn_agent", Arguments: tools.Result(map[string]any{"task_name": "before_edit", "message": "read", "read_only": true})},
					{ID: "w1", Name: "mutate_file", Arguments: tools.Result(map[string]any{"path": "file.txt", "content": "after-write\n"})},
					{ID: "s2", Name: "spawn_agent", Arguments: tools.Result(map[string]any{"task_name": "after_edit", "message": "read", "read_only": true})},
				},
			}
		}
		return answer("done")
	})

	r := runtimeTest(t, model, 4, 4)
	suspendAutoRelease(t, r)
	initSharedGitRepo(t, r.config.Root, map[string]string{"file.txt": "before-write\n"})
	r.config.Registry.Register(&tools.Func{
		Name: "mutate_file",
		Run: func(_ context.Context, args tools.Args) (string, error) {
			path := filepath.Join(r.config.Root, args.String("path"))
			return "ok", os.WriteFile(path, []byte(args.String("content")), 0600)
		},
	})
	r.RegisterParentTools(r.config.Registry)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	agent := llm.NewAgent(model, r.config.Registry, llm.AgentConfig{MaxIterations: 6, MaxParallelTools: 1})
	defer agent.Close()
	if _, err := r.RunParent(ctx, agent, &llm.CompletionRequest{Messages: messages.User("mixed batch")}, nil, nil); err != nil {
		t.Fatalf("RunParent: %v", err)
	}
	awaitIdle(t, r, ctx)

	s, err := r.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*ExecutionContext{}
	for _, m := range s.Members {
		byName[m.AgentName] = s.Contexts[m.Context]
	}
	beforeCtx := byName["/root/before_edit"]
	afterCtx := byName["/root/after_edit"]
	if beforeCtx == nil || afterCtx == nil {
		t.Fatalf("missing expected member contexts: %+v", byName)
	}
	if data, err := os.ReadFile(filepath.Join(beforeCtx.Root, "file.txt")); err != nil || string(data) != "before-write\n" {
		t.Fatalf("before_edit saw %q, want before-write", data)
	}
	if data, err := os.ReadFile(filepath.Join(afterCtx.Root, "file.txt")); err != nil || string(data) != "after-write\n" {
		t.Fatalf("after_edit saw %q, want after-write (stale memo leaked across mutating tool)", data)
	}
}

func TestEditingWorkersAlwaysGetExclusiveWorktrees(t *testing.T) {
	t.Parallel()
	skipIfWindows(t)

	r := runtimeTest(t, doneModel(), 8, 8)
	sandboxRuntime(t, r)
	suspendAutoRelease(t, r)
	initSharedGitRepo(t, r.config.Root, map[string]string{"file.txt": "initial\n"})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	const editors = 3
	const readers = 2
	results := make([]subagent.Result, editors+readers)
	errs := make([]error, editors+readers)
	// One batch, as a parent's parallel spawn calls are: its spawns share a
	// capture, where unrelated concurrent spawns may each take their own.
	batch := withCaptureBatch(ctx, newCaptureBatch())
	var wg sync.WaitGroup
	for i := range editors {
		wg.Go(func() {
			results[i], errs[i] = r.Spawn(ctx, subagent.Request{Label: fmt.Sprintf("editor %d", i), Task: "edit", ReadOnly: false, Background: true})
		})
	}
	for i := range readers {
		wg.Go(func() {
			results[editors+i], errs[editors+i] = r.Spawn(batch, subagent.Request{Label: fmt.Sprintf("reader %d", i), Task: "read", ReadOnly: true, Background: true})
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("spawn %d: %v", i, err)
		}
	}
	for _, res := range results {
		<-res.Done
	}

	s, err := r.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	edRoots := map[string]bool{}
	edIDs := map[string]bool{}
	for i := range editors {
		c := s.Contexts[s.Members[results[i].Session].Context]
		if c == nil || c.Checkout == nil || c.ReadOnly {
			t.Fatalf("editor %d invalid context: %+v", i, c)
		}
		if edRoots[c.Root] || edIDs[c.Checkout.ID] {
			t.Fatalf("editor %d shared a worktree: root=%s id=%s", i, c.Root, c.Checkout.ID)
		}
		edRoots[c.Root] = true
		edIDs[c.Checkout.ID] = true
	}
	ro0 := s.Contexts[s.Members[results[editors].Session].Context]
	ro1 := s.Contexts[s.Members[results[editors+1].Session].Context]
	if ro0.Root != ro1.Root || ro0.Checkout.ID != ro1.Checkout.ID {
		t.Fatalf("read-only workers did not share checkout: %+v vs %+v", ro0.Checkout, ro1.Checkout)
	}
	if edRoots[ro0.Root] || edIDs[ro0.Checkout.ID] {
		t.Fatalf("read-only checkout overlapped with editor worktree: %s", ro0.Root)
	}
	// 3 exclusive editor slots + 1 shared read-only slot = 4 slots total.
	if slots := occupiedWorktreeSlots(t, r.config.Directory); len(slots) != editors+1 {
		t.Fatalf("occupied slots = %d, want %d", len(slots), editors+1)
	}
}

func TestReadOnlyScratchScalesPast512AndPreservesExplicitCap(t *testing.T) {
	t.Parallel()

	t.Run("git_shared_600", func(t *testing.T) {
		t.Parallel()
		skipIfWindows(t)
		const count = 600
		r := scratchRuntime(t, doneModel(), true)
		sandboxRuntime(t, r)
		suspendAutoRelease(t, r)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		m, err := r.manager(ctx)
		if err != nil {
			t.Fatal(err)
		}
		base, err := m.Capture(ctx, r.config.Root)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.pinSnapshot(ctx, base); err != nil {
			t.Fatal(err)
		}

		var sharedRoot string
		scratches := make(map[string]struct{}, count)
		for i := range count {
			c, err := r.makeContext(ctx, r.ID, AgentRequest{ReadOnly: true, Snapshot: base.ID})
			if err != nil {
				t.Fatalf("makeContext %d: %v", i, err)
			}
			if sharedRoot == "" {
				sharedRoot = c.Root
			} else if c.Root != sharedRoot {
				t.Fatalf("context %d did not share read-only checkout", i)
			}
			if c.Scratch == "" {
				t.Fatalf("context %d missing scratch", i)
			}
			if _, dup := scratches[c.Scratch]; dup {
				t.Fatalf("context %d reused scratch %s", i, c.Scratch)
			}
			scratches[c.Scratch] = struct{}{}
		}
		if slots := occupiedWorktreeSlots(t, r.config.Directory); len(slots) != 1 {
			t.Fatalf("occupied slots = %d, want 1", len(slots))
		}
		if err := r.Cleanup(ctx, ""); err != nil {
			t.Fatalf("Cleanup all %d shared contexts: %v", count, err)
		}
		if slots := occupiedWorktreeSlots(t, r.config.Directory); len(slots) != 0 {
			t.Fatalf("occupied slots after cleanup = %d, want 0", len(slots))
		}
		for dir := range scratches {
			if _, err := os.Lstat(dir); !os.IsNotExist(err) {
				t.Fatalf("scratch survived cleanup: %s (%v)", dir, err)
			}
		}
	})

	t.Run("live_600", func(t *testing.T) {
		t.Parallel()
		const count = 600
		r := scratchRuntime(t, doneModel(), false)
		suspendAutoRelease(t, r)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		scratches := make(map[string]struct{}, count)
		for i := range count {
			c, err := r.makeContext(ctx, r.ID, AgentRequest{ReadOnly: true})
			if err != nil {
				t.Fatalf("live makeContext %d: %v", i, err)
			}
			if c.Scratch == "" || filepath.Dir(c.Scratch) != scratch.Root() || !strings.HasPrefix(filepath.Base(c.Scratch), "live-") {
				t.Fatalf("live context %d unexpected scratch %q", i, c.Scratch)
			}
			if _, dup := scratches[c.Scratch]; dup {
				t.Fatalf("live context %d reused scratch %s", i, c.Scratch)
			}
			scratches[c.Scratch] = struct{}{}
		}
		if err := r.Cleanup(ctx, ""); err != nil {
			t.Fatalf("Cleanup all %d live contexts: %v", count, err)
		}
		for dir := range scratches {
			if _, err := os.Lstat(dir); !os.IsNotExist(err) {
				t.Fatalf("live scratch survived cleanup: %s (%v)", dir, err)
			}
		}
	})

	t.Run("explicit_max_worktrees_cap", func(t *testing.T) {
		t.Parallel()
		r := rebuildRuntime(t, scratchRuntime(t, doneModel(), false), func(c *Config) { c.MaxWorktrees = 3 })
		suspendAutoRelease(t, r)
		ctx := context.Background()
		for i := range 3 {
			if _, err := r.makeContext(ctx, r.ID, AgentRequest{ReadOnly: true}); err != nil {
				t.Fatalf("live makeContext %d within explicit cap: %v", i, err)
			}
		}
		if _, err := r.makeContext(ctx, r.ID, AgentRequest{ReadOnly: true}); err == nil || !strings.Contains(err.Error(), "scratch capacity exhausted") {
			t.Fatalf("4th live context with MaxWorktrees=3: got %v, want scratch capacity exhausted", err)
		}
	})
}

func TestPreparePrunesOrphanReadOnlyScratchAndPreservesLive(t *testing.T) {
	t.Parallel()
	skipIfWindows(t)

	r := scratchRuntime(t, doneModel(), true)
	suspendAutoRelease(t, r)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if _, err := r.Agent(ctx, "", AgentRequest{Label: "Reader", Task: "inspect", ReadOnly: true, Tools: []string{}}); err != nil {
		t.Fatal(err)
	}
	s, err := r.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	liveScratch := onlyContext(t, s).Scratch

	dir, err := r.runtimeDirectory()
	if err != nil {
		t.Fatal(err)
	}
	orphan, err := scratch.Reserve(readOnlyScratchOwner(dir, ids.New()))
	if err != nil {
		t.Fatal(err)
	}
	seedReadOnlyScratchCache(t, orphan)

	foreignDir := canonicalPath(t, t.TempDir())
	foreign, err := scratch.Reserve(readOnlyScratchOwner(foreignDir, ids.New()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = scratch.Release(foreign) })

	cfg := r.config
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, _, err := newRuntime(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	suspendAutoRelease(t, reopened)

	if _, err := os.Lstat(orphan); !os.IsNotExist(err) {
		t.Fatalf("orphan ro scratch survived prepare: %v", err)
	}
	if _, err := os.Lstat(orphan + ".owner"); !os.IsNotExist(err) {
		t.Fatalf("orphan ro scratch owner survived prepare: %v", err)
	}
	if _, err := os.Stat(liveScratch); err != nil {
		t.Fatalf("live ro scratch removed by prepare: %v", err)
	}
	if _, err := os.Stat(foreign); err != nil {
		t.Fatalf("foreign runtime ro scratch removed by prepare: %v", err)
	}
}

func TestSharedReadOnlyConcurrent64Spawns(t *testing.T) {
	t.Parallel()
	skipIfWindows(t)

	const workers = 64
	r := runtimeTest(t, doneModel(), workers, workers)
	sandboxRuntime(t, r)
	suspendAutoRelease(t, r)
	initSharedGitRepo(t, r.config.Root, map[string]string{"dirty.txt": "fleet snapshot\n"})

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	start := time.Now()
	results := make([]subagent.Result, workers)
	errs := make([]error, workers)
	// One batch, as a parent's parallel spawn calls are: its spawns share a
	// capture, where unrelated concurrent spawns may each take their own.
	batch := withCaptureBatch(ctx, newCaptureBatch())
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			results[i], errs[i] = r.Spawn(batch, subagent.Request{
				Label:      fmt.Sprintf("worker %d", i),
				Task:       "inspect",
				ReadOnly:   true,
				Background: true,
			})
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("spawn %d: %v", i, err)
		}
	}
	spawnElapsed := time.Since(start)
	for _, res := range results {
		select {
		case <-res.Done:
		case <-ctx.Done():
			t.Fatal("workers did not finish")
		}
	}
	totalElapsed := time.Since(start)
	t.Logf("%d concurrent Git read-only workers: spawn=%s total=%s", workers, spawnElapsed.Round(time.Millisecond), totalElapsed.Round(time.Millisecond))

	s, err := r.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Contexts) != workers {
		t.Fatalf("contexts = %d, want %d", len(s.Contexts), workers)
	}
	if slots := occupiedWorktreeSlots(t, r.config.Directory); len(slots) != 1 {
		t.Fatalf("occupied slots = %d, want 1", len(slots))
	}
	if err := r.Cleanup(ctx, ""); err != nil {
		t.Fatalf("cleanup %d workers: %v", workers, err)
	}
	if slots := occupiedWorktreeSlots(t, r.config.Directory); len(slots) != 0 {
		t.Fatalf("occupied slots after cleanup = %d, want 0", len(slots))
	}
}

func BenchmarkSharedReadOnlyGitSpawn(b *testing.B) {
	if runtime.GOOS == "windows" {
		b.Skip("POSIX Git fixture")
	}
	swarmstate.FailOnSharedChange = false
	b.Cleanup(func() { swarmstate.FailOnSharedChange = true })
	for _, workers := range []int{200} {
		b.Run(fmt.Sprintf("workers=%d", workers), func(b *testing.B) {
			for b.Loop() {
				b.StopTimer()
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				store, err := sessions.OpenStore(sessions.StoreConfig{Mode: sessions.ModeDisk, Path: filepath.Join(b.TempDir(), "polly.db")})
				if err != nil {
					b.Fatal(err)
				}
				parent, err := store.Acquire(ctx, "parent", sessions.AcquireOptions{})
				if err != nil {
					b.Fatal(err)
				}
				registry := tools.NewToolRegistry(nil, tools.WithNativeTools(), tools.WithUnsafeNoSandbox())
				root := b.TempDir()
				for _, args := range [][]string{{"init", "-q"}, {"-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "--allow-empty", "-qm", "base"}} {
					cmd := exec.Command("git", args...)
					cmd.Dir = root
					if out, err := cmd.CombinedOutput(); err != nil {
						b.Fatalf("git %v: %v %s", args, err, out)
					}
				}
				if err := os.WriteFile(filepath.Join(root, "dirty.txt"), []byte("bench\n"), 0600); err != nil {
					b.Fatal(err)
				}
				r, err := New(Config{
					Store: store, Parent: parent, Registry: registry,
					OpenTools: tools.NativeOpenTools(registry), OpenWorktrees: testOpenWorktrees(registry),
					Client: doneModel(), Root: root, Directory: filepath.Join(b.TempDir(), "runtime"),
					MaxConcurrent: workers, MaxExecutions: workers,
				})
				if err != nil {
					b.Fatal(err)
				}

				b.StartTimer()
				spawning := time.Now()
				done := make([]<-chan struct{}, workers)
				errs := make([]error, workers)
				var wg sync.WaitGroup
				for i := range workers {
					wg.Go(func() {
						res, err := r.Spawn(ctx, subagent.Request{
							Label:      fmt.Sprintf("worker %d", i),
							Task:       "inspect",
							ReadOnly:   true,
							Background: true,
						})
						errs[i] = err
						done[i] = res.Done
					})
				}
				wg.Wait()
				spawnElapsed := time.Since(spawning)
				for i, err := range errs {
					if err != nil {
						b.Fatalf("spawn %d: %v", i, err)
					}
				}
				for _, ch := range done {
					<-ch
				}
				totalElapsed := time.Since(spawning)
				b.StopTimer()
				b.ReportMetric(float64(spawnElapsed.Milliseconds()), "spawn-ms")
				b.ReportMetric(float64(totalElapsed.Milliseconds()), "total-ms")
				_ = r.Close()
				registry.Close()
				_ = parent.Close()
				_ = store.Close()
				cancel()
				b.StartTimer()
			}
		})
	}
}
