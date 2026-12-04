package bench

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"github.com/alexschlessinger/pollytool/llm/streaming"
	"github.com/alexschlessinger/pollytool/messages"
)

func (c *Controller) chunkDelay() time.Duration {
	return 0
}

func (c *Controller) emitReasoning(ctx context.Context, core *streaming.StreamingCore, text string) error {
	delay := c.chunkDelay()
	for _, chunk := range splitChunks(text, 28) {
		if err := c.waitStep(ctx, delay); err != nil {
			return err
		}
		core.EmitReasoning(chunk)
		c.reasoningChunks.Add(1)
	}
	return nil
}

func (c *Controller) emitContent(ctx context.Context, core *streaming.StreamingCore, text string) error {
	delay := c.chunkDelay()
	for _, chunk := range splitChunks(text, 26) {
		if err := c.waitStep(ctx, delay); err != nil {
			return err
		}
		core.EmitContent(chunk)
		c.contentChunks.Add(1)
	}
	return nil
}

func splitChunks(s string, target int) []string {
	if s == "" {
		return nil
	}
	if len(s) <= target {
		return []string{s}
	}
	var out []string
	for len(s) > 0 {
		if len(s) <= target {
			out = append(out, s)
			break
		}
		cut := target
		// Prefer breaking on a space or newline near target.
		for i := target; i < len(s) && i < target+12; i++ {
			if s[i] == ' ' || s[i] == '\n' {
				cut = i + 1
				break
			}
		}
		out = append(out, s[:cut])
		s = s[cut:]
	}
	return out
}

func (c *Controller) emitToolCall(core *streaming.StreamingCore, name string, args any) {
	raw, _ := json.Marshal(args)
	id := fmt.Sprintf("bench_tc_%d", c.toolCalls.Add(1))
	core.GetState().AddToolCall(messages.ChatMessageToolCall{
		ID:        id,
		Name:      name,
		Arguments: string(raw),
	})
}

func (c *Controller) playCompaction(ctx context.Context, req *contract.CompletionRequest, core *streaming.StreamingCore) {
	c.compactions.Add(1)
	summary := "## Compacted Benchmark Context\n\n" +
		"- **Completed work**: profiled transcript wrap cache, patched frame diff hotpath, resolved `-race` failure with `-count=1` verification, and coordinated read-only audit workers.\n" +
		"- **Modified files**: `cmd/polly/repl_transcript.go`, `cmd/polly/repl_frame.go`, `cmd/polly/repl_bench.go`, `migrations/004_bench_index.sql`.\n" +
		"- **Current state**: ready for next verification or optimization turn."
	if err := c.emitContent(ctx, core, summary); err != nil {
		core.EmitError(err)
		return
	}
	c.finishUsage(req, core, len(summary), true)
	core.SetStopReason(messages.StopReasonEndTurn)
	core.Complete()
}

func (c *Controller) playChild(ctx context.Context, req *contract.CompletionRequest, core *streaming.StreamingCore) {
	toolRounds := countToolResultsSinceLastUser(req.Messages)
	if toolRounds == 0 {
		thought := "Inspecting assigned module files and running targeted unit verification before reporting findings back to the parent session."
		if err := c.emitReasoning(ctx, core, thought); err != nil {
			core.EmitError(err)
			return
		}
		c.emitToolCall(core, "read_file", map[string]any{
			"path":   "cmd/polly/repl_transcript.go",
			"offset": 120,
			"limit":  65,
		})
		c.emitToolCall(core, "bash", map[string]any{
			"command": "go test ./cmd/polly -run TestTranscriptVisualRows -count=1",
		})
		c.finishUsage(req, core, len(thought)+64, false)
		core.SetStopReason(messages.StopReasonToolUse)
		core.Complete()
		return
	}

	c.childTurns.Add(1)
	thought := "Synthesizing read_file metrics and test output into a concise handoff note."
	if err := c.emitReasoning(ctx, core, thought); err != nil {
		core.EmitError(err)
		return
	}
	report := "### Worker Audit Findings\n\n" +
		"- `visual.rows` cache hits **98.4%** across steady-state frames when `markdownWidth` is unchanged.\n" +
		"- `go test ./cmd/polly -run TestTranscriptVisualRows -count=1` passed cleanly.\n\n" +
		"| Metric | Observed |\n| --- | --- |\n| Cache hit ratio | 98.4% |\n| Alloc / frame | 1.2 KiB |\n\n" +
		"**Recommendation**: keep `visual.invalidateStream(m.currentAssistant)` scoped to the active streaming entry."
	if err := c.emitContent(ctx, core, report); err != nil {
		core.EmitError(err)
		return
	}
	c.finishUsage(req, core, len(thought)+len(report), false)
	core.SetStopReason(messages.StopReasonEndTurn)
	core.Complete()
}

func (c *Controller) playParent(ctx context.Context, req *contract.CompletionRequest, core *streaming.StreamingCore) {
	// Handle synthetic swarm delivery or settlement nudge messages cleanly.
	if last, ok := lastMessage(req.Messages); ok && last.Role == messages.MessageRoleUser && isSyntheticMsg(last) {
		if strings.Contains(last.GetContent(), "Coordination is still outstanding") && countToolCallsSinceLastRealUser(req.Messages, "wait_agent") < 4 {
			thought := "Waiting for remaining background workers to finish before settling."
			if err := c.emitReasoning(ctx, core, thought); err != nil {
				core.EmitError(err)
				return
			}
			c.emitToolCall(core, "wait_agent", map[string]any{})
			c.finishUsage(req, core, len(thought)+24, false)
			core.SetStopReason(messages.StopReasonToolUse)
			core.Complete()
			return
		}
		thought := "Incorporating delivered worker findings into the final summary."
		if err := c.emitReasoning(ctx, core, thought); err != nil {
			core.EmitError(err)
			return
		}
		reply := "All delegated worker results have been received and integrated into the session summary."
		if err := c.emitContent(ctx, core, reply); err != nil {
			core.EmitError(err)
			return
		}
		c.parentTurns.Add(1)
		c.finishUsage(req, core, len(thought)+len(reply), false)
		core.SetStopReason(messages.StopReasonEndTurn)
		core.Complete()
		return
	}

	realUsers, stepTools, waits, workersIdle, hasTodoUpdate := inspectParentHistory(req.Messages)
	turnNum := max(1, realUsers)
	arch := int((int64(turnNum-1) + absModSeed(c.cfg.Seed)) % 7)

	switch arch {
	case 0:
		c.playParentHotpath(ctx, req, core, turnNum, stepTools)
	case 1:
		c.playParentRaceRecovery(ctx, req, core, turnNum, stepTools)
	case 2:
		c.playParentSwarmParallel(ctx, req, core, turnNum, stepTools, waits, workersIdle, hasTodoUpdate)
	case 3:
		c.playParentLongCode(ctx, req, core, turnNum, stepTools)
	case 4:
		c.playParentSQLAndTable(ctx, req, core, turnNum, stepTools)
	case 5:
		c.playParentInterleavedSwarm(ctx, req, core, turnNum, stepTools, waits, workersIdle)
	default:
		c.playParentDeepDive(ctx, req, core, turnNum, stepTools)
	}
}

func (c *Controller) maybeAddSessionTitle(req *contract.CompletionRequest, core *streaming.StreamingCore, turnNum, stepTools int) {
	if turnNum == 1 && stepTools == 0 && hasTool(req.Tools, "set_session_title") {
		c.emitToolCall(core, "set_session_title", map[string]any{
			"title": "TUI hotpath & swarm benchmark",
		})
	}
}

func (c *Controller) playParentHotpath(ctx context.Context, req *contract.CompletionRequest, core *streaming.StreamingCore, turnNum, stepTools int) {
	if stepTools == 0 {
		thought := "Reading the visual row cache and patching the redundant full-transcript invalidation before adding a todo item."
		if err := c.emitReasoning(ctx, core, thought); err != nil {
			core.EmitError(err)
			return
		}
		c.maybeAddSessionTitle(req, core, turnNum, stepTools)
		c.emitToolCall(core, "read_file", map[string]any{"path": "cmd/polly/repl_frame.go", "offset": 335, "limit": 65})
		c.emitToolCall(core, "edit_file", map[string]any{
			"path":     "cmd/polly/repl_frame.go",
			"old_text": "m.visual.invalidate()",
			"new_text": "m.visual.invalidateStream(m.currentAssistant)",
		})
		if hasTool(req.Tools, "update_todos") {
			c.emitToolCall(core, "update_todos", map[string]any{
				"operation": "add",
				"text":      fmt.Sprintf("Verify frame diff cache on turn %d", turnNum),
			})
		}
		c.finishUsage(req, core, len(thought)+96, false)
		core.SetStopReason(messages.StopReasonToolUse)
		core.Complete()
		return
	}

	c.parentTurns.Add(1)
	thought := "Patch applied cleanly; summarizing the measured frame-time improvement."
	if err := c.emitReasoning(ctx, core, thought); err != nil {
		core.EmitError(err)
		return
	}
	reply := fmt.Sprintf("### Frame Diff & Visual Cache (Turn %d)\n\n"+
		"Scoped invalidation to `m.currentAssistant` so settled transcript blocks reuse cached `ui.Cell` rows:\n\n"+
		"| Stage | Before | After | Delta |\n| --- | --- | --- | --- |\n"+
		"| Markdown wrap | 1.84 ms | 0.21 ms | -88.6%% |\n"+
		"| Screen diff | 0.62 ms | 0.14 ms | -77.4%% |\n\n"+
		"- Reduced per-frame allocations during active streaming.\n"+
		"- Preserved scroll anchor stability when `followBottom` is false.\n\n"+
		"```go\nif m.currentAssistant >= 0 {\n\tm.visual.invalidateStream(m.currentAssistant)\n}\n```", turnNum)
	if err := c.emitContent(ctx, core, reply); err != nil {
		core.EmitError(err)
		return
	}
	c.finishUsage(req, core, len(thought)+len(reply), false)
	core.SetStopReason(messages.StopReasonEndTurn)
	core.Complete()
}

func (c *Controller) playParentRaceRecovery(ctx context.Context, req *contract.CompletionRequest, core *streaming.StreamingCore, turnNum, stepTools int) {
	switch {
	case stepTools == 0:
		thought := "Running the race detector on TestBenchRace first to reproduce the synchronization report."
		if err := c.emitReasoning(ctx, core, thought); err != nil {
			core.EmitError(err)
			return
		}
		c.maybeAddSessionTitle(req, core, turnNum, stepTools)
		c.emitToolCall(core, "bash", map[string]any{"command": "go test -race ./cmd/polly -run TestBenchRace"})
		c.emitToolCall(core, "read_file", map[string]any{"path": "cmd/polly/repl_bench.go", "offset": 210, "limit": 50})
		c.finishUsage(req, core, len(thought)+80, false)
		core.SetStopReason(messages.StopReasonToolUse)
		core.Complete()
	case stepTools <= 2:
		thought := "The -race run caught an unsynchronized read; switching the counter to atomic and re-running with -count=1."
		if err := c.emitReasoning(ctx, core, thought); err != nil {
			core.EmitError(err)
			return
		}
		c.emitToolCall(core, "edit_file", map[string]any{
			"path":     "cmd/polly/repl_bench.go",
			"old_text": "turnsCompleted int",
			"new_text": "turnsCompleted atomic.Int64",
		})
		c.emitToolCall(core, "bash", map[string]any{"command": "go test -race ./cmd/polly -run TestBenchRace -count=1"})
		c.finishUsage(req, core, len(thought)+90, false)
		core.SetStopReason(messages.StopReasonToolUse)
		core.Complete()
	default:
		c.parentTurns.Add(1)
		reply := fmt.Sprintf("### Race Fix Verified (Turn %d)\n\n"+
			"1. Initial `go test -race ./cmd/polly -run TestBenchRace` failed with `exit 1` on a concurrent read.\n"+
			"2. Replaced the plain integer counter with `atomic.Int64` in `cmd/polly/repl_bench.go`.\n"+
			"3. Re-ran with `-count=1`; all cases passed under `-race`.", turnNum)
		if err := c.emitContent(ctx, core, reply); err != nil {
			core.EmitError(err)
			return
		}
		c.finishUsage(req, core, len(reply), false)
		core.SetStopReason(messages.StopReasonEndTurn)
		core.Complete()
	}
}

func (c *Controller) playParentSwarmParallel(ctx context.Context, req *contract.CompletionRequest, core *streaming.StreamingCore, turnNum, stepTools, waits int, workersIdle, hasTodoUpdate bool) {
	switch {
	case stepTools == 0:
		thought := "Delegating two parallel read-only audit workers while tracking progress in the todo checklist."
		if err := c.emitReasoning(ctx, core, thought); err != nil {
			core.EmitError(err)
			return
		}
		c.maybeAddSessionTitle(req, core, turnNum, stepTools)
		if hasTool(req.Tools, "update_todos") {
			c.emitToolCall(core, "update_todos", map[string]any{
				"operation": "add",
				"text":      "Consolidate parallel worker findings",
			})
		}
		w1 := fmt.Sprintf("bench_w%d", c.swarmSpawns.Add(1))
		w2 := fmt.Sprintf("bench_w%d", c.swarmSpawns.Add(1))
		c.emitToolCall(core, "spawn_agent", map[string]any{
			"task_name": w1,
			"label":     "Audit visual row cache",
			"message":   "Inspect cmd/polly/repl_transcript.go and verify TestTranscriptVisualRows.",
			"read_only": true,
		})
		c.emitToolCall(core, "spawn_agent", map[string]any{
			"task_name": w2,
			"label":     "Profile markdown streaming",
			"message":   "Inspect markdown streaming allocation behavior and run targeted tests.",
			"read_only": true,
		})
		c.finishUsage(req, core, len(thought)+160, false)
		core.SetStopReason(messages.StopReasonToolUse)
		core.Complete()
	case !workersIdle && waits < 4:
		thought := "Parking with wait_agent until both delegated workers finish."
		if err := c.emitReasoning(ctx, core, thought); err != nil {
			core.EmitError(err)
			return
		}
		c.emitToolCall(core, "wait_agent", map[string]any{})
		c.finishUsage(req, core, len(thought)+24, false)
		core.SetStopReason(messages.StopReasonToolUse)
		core.Complete()
	case !hasTodoUpdate && hasTool(req.Tools, "update_todos"):
		thought := "Workers completed; marking the checklist item done before summarizing."
		if err := c.emitReasoning(ctx, core, thought); err != nil {
			core.EmitError(err)
			return
		}
		c.emitToolCall(core, "update_todos", map[string]any{
			"operation": "status",
			"number":    1,
			"state":     "done",
		})
		c.finishUsage(req, core, len(thought)+36, false)
		core.SetStopReason(messages.StopReasonToolUse)
		core.Complete()
	default:
		c.parentTurns.Add(1)
		thought := "Merging findings from both read-only workers."
		if err := c.emitReasoning(ctx, core, thought); err != nil {
			core.EmitError(err)
			return
		}
		reply := fmt.Sprintf("### Multi-Agent Audit Complete (Turn %d)\n\n"+
			"Both read-only workers completed and reported back:\n\n"+
			"- **Audit visual row cache**: `98.4%%` cache hit ratio on steady-state frames.\n"+
			"- **Profile markdown streaming**: zero redundant re-parses when holdback prefix is unchanged.\n\n"+
			"> Checklist updated to `done` after full worker convergence.", turnNum)
		if err := c.emitContent(ctx, core, reply); err != nil {
			core.EmitError(err)
			return
		}
		c.finishUsage(req, core, len(thought)+len(reply), false)
		core.SetStopReason(messages.StopReasonEndTurn)
		core.Complete()
	}
}

func (c *Controller) playParentLongCode(ctx context.Context, req *contract.CompletionRequest, core *streaming.StreamingCore, turnNum, stepTools int) {
	if stepTools == 0 {
		thought := "Drafting a benchmark ring buffer implementation to exercise long-block syntax highlighting."
		if err := c.emitReasoning(ctx, core, thought); err != nil {
			core.EmitError(err)
			return
		}
		c.maybeAddSessionTitle(req, core, turnNum, stepTools)
		c.emitToolCall(core, "read_file", map[string]any{"path": "cmd/polly/internal/markdown/code.go", "offset": 1, "limit": 80})
		c.emitToolCall(core, "write_file", map[string]any{
			"path":    "cmd/polly/internal/benchbuf/ring.go",
			"content": "package benchbuf\n\ntype Ring[T any] struct {\n\tbuf []T\n\thead int\n\tcount int\n}\n",
		})
		c.finishUsage(req, core, len(thought)+90, false)
		core.SetStopReason(messages.StopReasonToolUse)
		core.Complete()
		return
	}

	c.parentTurns.Add(1)
	reply := fmt.Sprintf("### Streaming Highlighter Stress Block (Turn %d)\n\n", turnNum) +
		"Here is the full bounded ring implementation:\n\n```go\npackage benchbuf\n\nimport \"sync\"\n\n// Ring stores up to cap elements in FIFO order without heap churn.\ntype Ring[T any] struct {\n\tmu    sync.Mutex\n\titems []T\n\thead  int\n\tsize  int\n}\n\nfunc NewRing[T any](capacity int) *Ring[T] {\n\tif capacity < 1 {\n\t\tcapacity = 1\n\t}\n\treturn &Ring[T]{items: make([]T, capacity)}\n}\n\nfunc (r *Ring[T]) Push(v T) {\n\tr.mu.Lock()\n\tdefer r.mu.Unlock()\n\tif len(r.items) == 0 {\n\t\treturn\n\t}\n\tif r.size < len(r.items) {\n\t\tidx := (r.head + r.size) % len(r.items)\n\t\tr.items[idx] = v\n\t\tr.size++\n\t\treturn\n\t}\n\tr.items[r.head] = v\n\tr.head = (r.head + 1) % len(r.items)\n}\n\nfunc (r *Ring[T]) Snapshot() []T {\n\tr.mu.Lock()\n\tdefer r.mu.Unlock()\n\tout := make([]T, r.size)\n\tfor i := 0; i < r.size; i++ {\n\t\tout[i] = r.items[(r.head+i)%len(r.items)]\n\t}\n\treturn out\n}\n\nfunc (r *Ring[T]) Len() int {\n\tr.mu.Lock()\n\tdefer r.mu.Unlock()\n\treturn r.size\n}\n\nfunc (r *Ring[T]) Cap() int {\n\treturn len(r.items)\n}\n\nfunc (r *Ring[T]) Reset() {\n\tr.mu.Lock()\n\tdefer r.mu.Unlock()\n\tvar zero T\n\tfor i := range r.items {\n\t\tr.items[i] = zero\n\t}\n\tr.head = 0\n\tr.size = 0\n}\n```\n\nThe 66-line Go block above exercises background Chroma lexing and `landCodeHighlight`."
	if err := c.emitContent(ctx, core, reply); err != nil {
		core.EmitError(err)
		return
	}
	c.finishUsage(req, core, len(reply), false)
	core.SetStopReason(messages.StopReasonEndTurn)
	core.Complete()
}

func (c *Controller) playParentSQLAndTable(ctx context.Context, req *contract.CompletionRequest, core *streaming.StreamingCore, turnNum, stepTools int) {
	if stepTools == 0 {
		thought := "Checking migration files and updating schema + telemetry config."
		if err := c.emitReasoning(ctx, core, thought); err != nil {
			core.EmitError(err)
			return
		}
		c.maybeAddSessionTitle(req, core, turnNum, stepTools)
		c.emitToolCall(core, "list_dir", map[string]any{"path": "sessions"})
		c.emitToolCall(core, "edit_file", map[string]any{
			"path":     "sessions/schema.sql",
			"old_text": "CREATE INDEX IF NOT EXISTS idx_messages_session ON messages(session_id);",
			"new_text": "CREATE INDEX IF NOT EXISTS idx_messages_session_seq ON messages(session_id, seq);",
		})
		c.emitToolCall(core, "edit_file", map[string]any{
			"path":     "sessions/config.json",
			"old_text": `"wal_autocheckpoint": 1000`,
			"new_text": `"wal_autocheckpoint": 2000`,
		})
		c.finishUsage(req, core, len(thought)+110, false)
		core.SetStopReason(messages.StopReasonToolUse)
		core.Complete()
		return
	}

	c.parentTurns.Add(1)
	reply := fmt.Sprintf("### SQLite Index & Config Migration (Turn %d)\n\n"+
		"```sql\nCREATE INDEX IF NOT EXISTS idx_messages_session_seq\n  ON messages(session_id, seq);\n```\n\n"+
		"```json\n{\n  \"journal_mode\": \"WAL\",\n  \"wal_autocheckpoint\": 2000,\n  \"busy_timeout_ms\": 5000\n}\n```\n\n"+
		"| Table | Index | Rows | Read p50 | Read p95 |\n| --- | --- | --- | --- | --- |\n"+
		"| `messages` | `idx_messages_session_seq` | 12,400 | 0.11 ms | 0.29 ms |\n"+
		"| `sessions` | `pk_sessions_name` | 48 | 0.04 ms | 0.09 ms |", turnNum)
	if err := c.emitContent(ctx, core, reply); err != nil {
		core.EmitError(err)
		return
	}
	c.finishUsage(req, core, len(reply), false)
	core.SetStopReason(messages.StopReasonEndTurn)
	core.Complete()
}

func (c *Controller) playParentInterleavedSwarm(ctx context.Context, req *contract.CompletionRequest, core *streaming.StreamingCore, turnNum, stepTools, waits int, workersIdle bool) {
	switch {
	case stepTools == 0:
		intro := fmt.Sprintf("Starting interleaved verification for turn %d: launching one read-only worker while checking local frame layout.\n\n", turnNum)
		if err := c.emitContent(ctx, core, intro); err != nil {
			core.EmitError(err)
			return
		}
		c.maybeAddSessionTitle(req, core, turnNum, stepTools)
		w := fmt.Sprintf("bench_w%d", c.swarmSpawns.Add(1))
		c.emitToolCall(core, "spawn_agent", map[string]any{
			"task_name": w,
			"label":     "Verify layout geometry",
			"message":   "Check frameLayoutFor and transcriptViewport invariants.",
			"read_only": true,
		})
		c.emitToolCall(core, "read_file", map[string]any{"path": "cmd/polly/repl_frame.go", "offset": 165, "limit": 45})
		c.finishUsage(req, core, len(intro)+90, false)
		core.SetStopReason(messages.StopReasonToolUse)
		core.Complete()
	case !workersIdle && waits < 4:
		c.emitToolCall(core, "wait_agent", map[string]any{})
		c.finishUsage(req, core, 24, false)
		core.SetStopReason(messages.StopReasonToolUse)
		core.Complete()
	case stepTools <= 3:
		c.emitToolCall(core, "edit_file", map[string]any{
			"path":     "cmd/polly/repl_frame.go",
			"old_text": "l.transcriptHeight = max(0, content)",
			"new_text": "l.transcriptHeight = max(1, content)",
		})
		c.emitToolCall(core, "bash", map[string]any{"command": "go test ./cmd/polly -run TestFrameLayout -count=1"})
		c.finishUsage(req, core, 72, false)
		core.SetStopReason(messages.StopReasonToolUse)
		core.Complete()
	default:
		c.parentTurns.Add(1)
		reply := fmt.Sprintf("Interleaved prose, worker verification, and `edit_file` patch completed for turn %d.", turnNum)
		if err := c.emitContent(ctx, core, reply); err != nil {
			core.EmitError(err)
			return
		}
		c.finishUsage(req, core, len(reply), false)
		core.SetStopReason(messages.StopReasonEndTurn)
		core.Complete()
	}
}

func (c *Controller) playParentDeepDive(ctx context.Context, req *contract.CompletionRequest, core *streaming.StreamingCore, turnNum, stepTools int) {
	if stepTools == 0 {
		thought := "Gathering multiple slices across transcript and context budget modules for a deep-dive summary."
		if err := c.emitReasoning(ctx, core, thought); err != nil {
			core.EmitError(err)
			return
		}
		c.maybeAddSessionTitle(req, core, turnNum, stepTools)
		c.emitToolCall(core, "read_file", map[string]any{"path": "cmd/polly/context_budget.go", "offset": 1, "limit": 70})
		c.emitToolCall(core, "read_file", map[string]any{"path": "llm/compaction.go", "offset": 1, "limit": 70})
		c.emitToolCall(core, "bash", map[string]any{"command": "go test ./llm -run TestCompaction -count=1"})
		if hasTool(req.Tools, "update_todos") {
			c.emitToolCall(core, "update_todos", map[string]any{
				"operation": "add",
				"text":      fmt.Sprintf("Review compaction thresholds (turn %d)", turnNum),
			})
		}
		c.finishUsage(req, core, len(thought)+110, false)
		core.SetStopReason(messages.StopReasonToolUse)
		core.Complete()
		return
	}

	c.parentTurns.Add(1)
	thought := "Cross-checking token thresholds, clear-through markers, and prompt-cache reuse."
	if err := c.emitReasoning(ctx, core, thought); err != nil {
		core.EmitError(err)
		return
	}
	reply := fmt.Sprintf("### Context Budget & Compaction Deep Dive (Turn %d)\n\n"+
		"- **Clear phase**: replaces old tool results with compact stubs while preserving user/assistant turns.\n"+
		"- **Summary phase**: invokes the model with zero tools and `<transcript>` framing when history exceeds `CompactionPoint`.\n"+
		"  - Keeps prompt-cache prefix alignment intact across steady-state turns.\n"+
		"  - Updates the `/context` meter sparkline with actual provider-counted input tokens.\n\n"+
		"> Note: in-memory SQLite stores persist every compaction record and tool artifact identically to disk sessions.", turnNum)
	if err := c.emitContent(ctx, core, reply); err != nil {
		core.EmitError(err)
		return
	}
	c.finishUsage(req, core, len(thought)+len(reply), false)
	core.SetStopReason(messages.StopReasonEndTurn)
	core.Complete()
}

func absModSeed(seed int64) int64 {
	s := seed - 1
	if s < 0 {
		s = -s
	}
	return s
}

func lastMessage(msgs []messages.ChatMessage) (messages.ChatMessage, bool) {
	if len(msgs) == 0 {
		return messages.ChatMessage{}, false
	}
	return msgs[len(msgs)-1], true
}

func isSyntheticMsg(m messages.ChatMessage) bool {
	if m.Metadata == nil {
		return false
	}
	v, _ := m.Metadata[messages.MetadataKeyAgentSynthetic].(bool)
	return v
}

func countToolResultsSinceLastUser(msgs []messages.ChatMessage) int {
	n := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == messages.MessageRoleUser {
			break
		}
		if msgs[i].Role == messages.MessageRoleTool {
			n++
		}
	}
	return n
}

func countToolCallsSinceLastRealUser(msgs []messages.ChatMessage, toolName string) int {
	n := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == messages.MessageRoleUser && !isSyntheticMsg(msgs[i]) {
			break
		}
		if msgs[i].Role == messages.MessageRoleAssistant {
			for _, tc := range msgs[i].ToolCalls {
				if tc.Name == toolName {
					n++
				}
			}
		}
	}
	return n
}

func inspectParentHistory(msgs []messages.ChatMessage) (realUsers, stepTools, waits int, workersIdle, hasTodoUpdate bool) {
	lastRealIdx := -1
	for i, m := range msgs {
		if m.Role == messages.MessageRoleUser && !isSyntheticMsg(m) {
			realUsers++
			lastRealIdx = i
		}
	}
	waitCallIDs := make(map[string]bool)
	for i := lastRealIdx + 1; i < len(msgs); i++ {
		m := msgs[i]
		if m.Role == messages.MessageRoleAssistant {
			for _, tc := range m.ToolCalls {
				if tc.Name == "wait_agent" {
					waits++
					waitCallIDs[tc.ID] = true
				}
				if tc.Name == "update_todos" && strings.Contains(tc.Arguments, `"status"`) {
					hasTodoUpdate = true
				}
			}
		}
		if m.Role == messages.MessageRoleTool {
			stepTools++
			if waitCallIDs[m.ToolCallID] && strings.Contains(strings.ToLower(m.GetContent()), "no workers remain active") {
				workersIdle = true
			}
		}
	}
	return realUsers, stepTools, waits, workersIdle, hasTodoUpdate
}
