package tui

import (
	"context"
	"errors"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/llm/bench"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/skills"
	"github.com/alexschlessinger/pollytool/swarm"
	"github.com/alexschlessinger/pollytool/tools"
)

// benchTool implements a safe in-memory tool (and tools.OutputTool) for
// benchmark runs so real llm.Agent tool execution, FileChanges diffs, and
// exitCode badges run without touching the repository or spawning subprocesses.
type benchTool struct {
	name     string
	schema   *schema.ToolSchema
	readOnly bool
	run      func(ctx context.Context, args tools.Args) (tools.ToolOutput, error)
}

func (t *benchTool) GetSchema() *schema.ToolSchema { return t.schema }
func (t *benchTool) GetName() string               { return t.name }
func (t *benchTool) GetType() string               { return "native" }
func (t *benchTool) GetSource() string             { return "bench" }
func (t *benchTool) ReadsOnly() bool               { return t.readOnly }

func (t *benchTool) Execute(ctx context.Context, args map[string]any) (string, error) {
	out, err := t.ExecuteOutput(ctx, args)
	return out.Text, err
}

func (t *benchTool) ExecuteOutput(ctx context.Context, args map[string]any) (tools.ToolOutput, error) {
	return t.run(ctx, tools.Args(args))
}

func benchToolSleep(ctx context.Context, ctrl *bench.Controller, _ bool) error {
	if ctrl != nil {
		for ctrl.Paused() {
			if err := sleepBenchContext(ctx, 10*time.Millisecond); err != nil {
				return err
			}
		}
	}
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return nil
}

func sleepBenchContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

func newBenchReadFileTool(ctrl *bench.Controller, headless bool) *benchTool {
	return &benchTool{
		name:     "read_file",
		readOnly: true,
		schema: schema.Tool("read_file", "Read lines from a file in the benchmark workspace", schema.Params{
			"path":   schema.S("File path"),
			"offset": schema.Int("Start line"),
			"limit":  schema.Int("Maximum lines"),
		}, "path"),
		run: func(ctx context.Context, a tools.Args) (tools.ToolOutput, error) {
			if err := benchToolSleep(ctx, ctrl, headless); err != nil {
				return tools.ToolOutput{}, err
			}
			path := a.String("path")
			offset := max(1, a.Int("offset", 1))
			body := fmt.Sprintf("%4d: // %s (benchmark snapshot)\n%4d: func (r *managedREPL) render() {\n%4d: \tr.model.renderPendingMarkdownAt(now)\n%4d: \ttranscriptRows = (conversationView{}).Rows(r.model, mainWidth)\n%4d: }",
				offset, path, offset+1, offset+2, offset+3, offset+4)
			return tools.ToolOutput{Text: body}, nil
		},
	}
}

func newBenchListDirTool(ctrl *bench.Controller, headless bool) *benchTool {
	return &benchTool{
		name:     "list_dir",
		readOnly: true,
		schema: schema.Tool("list_dir", "List files in a directory", schema.Params{
			"path": schema.S("Directory path"),
		}, "path"),
		run: func(ctx context.Context, a tools.Args) (tools.ToolOutput, error) {
			if err := benchToolSleep(ctx, ctrl, headless); err != nil {
				return tools.ToolOutput{}, err
			}
			path := a.String("path")
			return tools.ToolOutput{Text: fmt.Sprintf("%s/\n  interface.go\n  sqlite.go\n  schema.sql\n  config.json", path)}, nil
		},
	}
}

func newBenchEditFileTool(ctrl *bench.Controller, headless bool, root string) *benchTool {
	return &benchTool{
		name: "edit_file",
		schema: schema.Tool("edit_file", "Apply a targeted replacement in a file", schema.Params{
			"path":     schema.S("File path"),
			"old_text": schema.S("Text to replace"),
			"new_text": schema.S("Replacement text"),
		}, "path", "old_text", "new_text"),
		run: func(ctx context.Context, a tools.Args) (tools.ToolOutput, error) {
			if err := benchToolSleep(ctx, ctrl, headless); err != nil {
				return tools.ToolOutput{}, err
			}
			path := a.String("path")
			oldText := a.String("old_text")
			newText := a.String("new_text")
			change := tools.DiffFileChange(path, oldText+"\n", newText+"\n", true, true)
			return tools.ToolOutput{
				Text: fmt.Sprintf("Edited %s (%d additions, %d deletions)", path, change.Additions, change.Deletions),
				Data: tools.FileChanges{
					Root:    root,
					Tracked: true,
					Changes: []tools.FileChange{change},
				},
			}, nil
		},
	}
}

func newBenchWriteFileTool(ctrl *bench.Controller, headless bool, root string) *benchTool {
	return &benchTool{
		name: "write_file",
		schema: schema.Tool("write_file", "Create or overwrite a file", schema.Params{
			"path":    schema.S("File path"),
			"content": schema.S("File contents"),
		}, "path", "content"),
		run: func(ctx context.Context, a tools.Args) (tools.ToolOutput, error) {
			if err := benchToolSleep(ctx, ctrl, headless); err != nil {
				return tools.ToolOutput{}, err
			}
			path := a.String("path")
			content := a.String("content")
			change := tools.DiffFileChange(path, "", content, false, true)
			return tools.ToolOutput{
				Text: fmt.Sprintf("Wrote %s (%d lines)", path, change.Additions),
				Data: tools.FileChanges{
					Root:    root,
					Tracked: true,
					Changes: []tools.FileChange{change},
				},
			}, nil
		},
	}
}

func newBenchBashTool(ctrl *bench.Controller, headless bool) *benchTool {
	return &benchTool{
		name: "bash",
		schema: schema.Tool("bash", "Execute a simulated shell command", schema.Params{
			"command": schema.S("Command string"),
		}, "command"),
		run: func(ctx context.Context, a tools.Args) (tools.ToolOutput, error) {
			if err := benchToolSleep(ctx, ctrl, headless); err != nil {
				return tools.ToolOutput{}, err
			}
			cmd := a.String("command")
			if strings.Contains(cmd, "TestBenchRace") && !strings.Contains(cmd, "-count=1") {
				out := tools.ToolOutput{
					Text: "WARNING: DATA RACE\nRead at 0x00c00018a040 by goroutine 42:\n  repl_bench.go:293\nFAIL\tgithub.com/alexschlessinger/pollytool/cmd/polly\t0.18s",
					Data: tools.CommandResult{ExitCode: 1},
				}
				return out, &tools.CommandError{ExitCode: 1, Cause: errors.New("exit status 1")}
			}
			return tools.ToolOutput{
				Text: fmt.Sprintf("ok  \t%s\t(0.042s)", cmd),
				Data: tools.CommandResult{ExitCode: 0},
			}, nil
		},
	}
}

func newBenchToolRegistry(ctrl *bench.Controller, headless bool, root string) *tools.ToolRegistry {
	reg := tools.NewToolRegistry(nil)
	reg.Register(newBenchReadFileTool(ctrl, headless))
	reg.Register(newBenchListDirTool(ctrl, headless))
	reg.Register(newBenchEditFileTool(ctrl, headless, root))
	reg.Register(newBenchWriteFileTool(ctrl, headless, root))
	reg.Register(newBenchBashTool(ctrl, headless))
	return reg
}

func benchOpenTools(ctrl *bench.Controller, headless bool) tools.OpenTools {
	return func(_ context.Context, scope tools.ToolScope) (tools.ToolBinding, error) {
		reg := tools.NewToolRegistry(nil)
		candidates := []tools.Tool{
			newBenchReadFileTool(ctrl, headless),
			newBenchListDirTool(ctrl, headless),
			newBenchBashTool(ctrl, headless),
		}
		for _, tool := range candidates {
			if scope.AllowedTools != nil && !slices.Contains(scope.AllowedTools, tool.GetName()) {
				continue
			}
			reg.Register(tool)
		}
		return tools.ToolBinding{
			Registry: reg,
			Close:    func() error { return nil },
		}, nil
	}
}

func seedBenchDemoSessions(ctx context.Context, store sessions.SessionStore, model string) error {
	demos := []struct {
		name, title, prompt, reply string
	}{
		{
			name:   "perf-audit",
			title:  "Renderer & cell diff profile",
			prompt: "Measure frame diff overhead at 120x40",
			reply:  "Measured 0.14ms steady-state diff time across cached rows.",
		},
		{
			name:   "sqlite-wal-fix",
			title:  "WAL checkpoint tuning",
			prompt: "Check busy_timeout and wal_autocheckpoint defaults",
			reply:  "Updated wal_autocheckpoint to 2000 pages with 5s busy timeout.",
		},
		{
			name:   "tui-frame-diff",
			title:  "Markdown stream holdback",
			prompt: "Verify holdback slice avoids re-parsing unchanged fences",
			reply:  "Holdback cache hits 98.4% during active streaming.",
		},
	}
	for _, d := range demos {
		sess, err := store.Acquire(ctx, d.name, sessions.AcquireOptions{})
		if err != nil {
			return err
		}
		md := &sessions.Metadata{
			Name:        d.name,
			Title:       d.title,
			TitleSource: sessions.TitleSourceAgent,
			Model:       model,
		}
		if err := sess.SetMetadata(ctx, md); err != nil {
			_ = sess.Close()
			return err
		}
		if err := sess.AddMessage(ctx, messages.ChatMessage{Role: messages.MessageRoleUser, Content: d.prompt}); err != nil {
			_ = sess.Close()
			return err
		}
		reply := messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: d.reply, StopReason: messages.StopReasonEndTurn}
		reply.SetTokenUsage(840, 120)
		if err := sess.AddMessage(ctx, reply); err != nil {
			_ = sess.Close()
			return err
		}
		if err := sess.Close(); err != nil {
			return err
		}
	}
	return nil
}

func openBenchConversation(ctx context.Context, config *appconfig.Config, ctrl *bench.Controller, headless bool) (*engine.ConversationState, func() error, error) {
	tempDir, err := os.MkdirTemp("", "polly-bench-*")
	if err != nil {
		return nil, nil, fmt.Errorf("create bench workspace dir: %w", err)
	}
	cleanupDir := func() { _ = os.RemoveAll(tempDir) }

	store, err := sessions.OpenStore(sessions.StoreConfig{
		Mode: sessions.ModeMemory,
		DefaultMetadata: &sessions.Metadata{
			Model:          config.Launch.Model,
			MaxTokens:      config.Launch.MaxTokens,
			MaxIterations:  config.Launch.MaxIterations,
			ThinkingEffort: config.Launch.ThinkingEffort,
			SystemPrompt:   config.Launch.SystemPrompt,
		},
	})
	if err != nil {
		cleanupDir()
		return nil, nil, fmt.Errorf("open in-memory session store: %w", err)
	}

	if err := seedBenchDemoSessions(ctx, store, config.Launch.Model); err != nil {
		_ = store.Close()
		cleanupDir()
		return nil, nil, fmt.Errorf("seed demo sessions: %w", err)
	}

	session, err := store.Acquire(ctx, "bench", sessions.AcquireOptions{})
	if err != nil {
		_ = store.Close()
		cleanupDir()
		return nil, nil, fmt.Errorf("acquire bench session: %w", err)
	}
	if md, err := session.GetMetadata(ctx); err == nil && md != nil {
		md.Model = config.Launch.Model
		md.MaxTokens = config.Launch.MaxTokens
		md.MaxIterations = config.Launch.MaxIterations
		md.ThinkingEffort = config.Launch.ThinkingEffort
		md.SystemPrompt = config.Launch.SystemPrompt
		if err := session.SetMetadata(ctx, md); err != nil {
			_ = session.Close()
			_ = store.Close()
			cleanupDir()
			return nil, nil, fmt.Errorf("save bench metadata: %w", err)
		}
	}

	client := llm.NewMultiPass(nil)
	registry := newBenchToolRegistry(ctrl, headless, tempDir)
	artifactStore := session.ArtifactStore()
	agentCfg := config.Launch.AgentConfig()
	agentCfg.ArtifactStore = artifactStore
	state := &engine.ConversationState{
		SessionStore:    store,
		Session:         session,
		Settings:        config.Launch.Clone(),
		ArtifactStore:   artifactStore,
		ToolRegistry:    registry,
		SkillCatalog:    new(skills.Catalog),
		Agent:           llm.NewAgent(client, registry, agentCfg),
		DisplayContract: engine.RichTerminalDisplayContract,
	}
	engine.RegisterSessionTitleTool(state)

	runs := engine.NewSwarmMemberRuns()
	swarmCfg := swarm.Config{
		Store:           store,
		Parent:          session,
		Registry:        registry,
		Client:          client,
		OpenTools:       benchOpenTools(ctrl, headless),
		OpenWorktrees:   nil,
		Request:         *engine.CreateCompletionRequest(config, &state.Settings, nil, registry, nil, nil),
		Agent:           state.AgentConfig(state.Settings),
		Directory:       tempDir,
		MaxConcurrent:   4,
		MaxExecutions:   256,
		DurableMessages: engine.DurableTurnMessages,
		Instructions:    engine.SwarmInstructions(state.Settings.SystemPrompt),
		Callbacks:       engine.MemberCallbacksWithRuns(config, state, runs),
		OnEvent: func(e swarm.Event) {
			if e.Member == "" || (e.Kind != "finished" && e.Kind != "paused") {
				return
			}
			run, hasRun := runs.Pop(e.Member)
			agg := state.HostTurnAggregate()
			ui := state.HostTurnUI()
			if hasRun {
				if run.Agg != nil {
					agg = run.Agg
				}
				if run.Ui != nil {
					ui = run.Ui
				}
			}
			agg.MemberEndAttempt(e.Member)
			if host, ok := ui.(turnui.MemberActivityHost); ok {
				status := "done"
				switch e.Kind {
				case "paused":
					status = "paused"
				case "finished":
					switch e.Text {
					case "completed":
						status = "done"
					case "canceled":
						status = "canceled"
					case "failed":
						status = "failed"
					default:
						if hasRun && run.Err != nil {
							status = turnfmt.ToolActivityOutcome(false, run.Err)
						}
					}
				}
				host.FinishMember(e.Member, status)
			}
		},
	}
	rt, err := swarm.New(swarmCfg)
	if err != nil {
		_ = state.Close()
		_ = store.Close()
		cleanupDir()
		return nil, nil, fmt.Errorf("create bench swarm runtime: %w", err)
	}
	rt.RegisterParentTools(registry)
	state.Swarm = rt

	cleanup := func() error {
		err1 := state.Close()
		err2 := store.Close()
		cleanupDir()
		return errors.Join(err1, err2)
	}
	return state, cleanup, nil
}
