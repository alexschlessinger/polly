package tui

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/swarm"
	"github.com/alexschlessinger/pollytool/tools"
)

func registerSwarmCommands(r *replCommandRegistry) {
	r.register(replCommand{name: "/swarm", usage: "/swarm [members|tasks|messages|publications|workflows|integrations|previews|raw|stop ID|resume ID [ADDITIONAL_ITERATIONS]|grant N|cleanup CONTEXT_ID|cleanup all|discard CONTEXT_ID|forget|cancel-workflow ID|acknowledge-workflow ID|defer-workflow ID NOTE]", summary: "inspect and control this parent's shared swarm", busySafe: true, run: func(ctx *ReplCommandContext, args []string) replCommandResult {
		if ctx.state == nil || ctx.state.Swarm == nil {
			return replCommandResult{err: ctx.replyLine("no parent swarm runtime is attached")}
		}
		runtime := ctx.state.Swarm
		opCtx := ctx.operationContext()
		if len(args) == 2 && args[1] == "forget" {
			return replCommandResult{err: ctx.maintainSwarm("swarm forget", "swarm snapshot references forgotten; original snapshots can no longer be restored", runtime.Forget)}
		}
		if len(args) > 2 {
			var err error
			reply := "swarm control recorded"
			switch args[1] {
			case "stop":
				err = runtime.StopMember(opCtx, args[2])
			case "cleanup":
				id := args[2]
				if id == "all" {
					id = ""
				}
				return replCommandResult{err: ctx.maintainSwarm("swarm cleanup", "swarm workspace cleanup complete", func(opCtx context.Context) error { return runtime.Cleanup(opCtx, id) })}
			case "discard":
				id := args[2]
				return replCommandResult{err: ctx.maintainSwarm("swarm discard", "swarm workspace discarded", func(opCtx context.Context) error { return runtime.Discard(opCtx, id) })}
			case "cancel-workflow":
				err = runtime.CancelWorkflow(args[2])
			case "acknowledge-workflow":
				err = runtime.AcknowledgeWorkflow(opCtx, args[2])
			case "defer-workflow":
				err = runtime.DeferWorkflow(opCtx, args[2], strings.Join(args[3:], " "))
			case "resume":
				switch len(args) {
				case 3:
					err = runtime.Resume(opCtx, args[2], 0)
				case 4:
					n, e := strconv.Atoi(args[3])
					if e != nil || n <= 0 {
						err = fmt.Errorf("resume requires a positive count of additional model calls")
					} else {
						err = runtime.ResumeWithIterations(opCtx, args[2], n)
					}
				default:
					err = fmt.Errorf("usage: /swarm resume ID [ADDITIONAL_ITERATIONS]")
				}
			case "grant":
				n, e := strconv.Atoi(args[2])
				if e != nil || n <= 0 {
					err = fmt.Errorf("grant requires a positive execution count")
				} else {
					err = runtime.Resume(opCtx, "", n)
				}
			default:
				err = fmt.Errorf("unknown swarm control")
			}
			if err != nil {
				return replCommandResult{err: err}
			}
			return replCommandResult{err: ctx.replyLine(reply)}
		}
		if ctx.managed != nil {
			section := ""
			if len(args) == 2 {
				section = args[1]
			}
			ctx.managed.openSwarm(section)
			return replCommandResult{}
		}
		state, err := runtime.State(opCtx)
		if err != nil {
			return replCommandResult{err: err}
		}
		var value any = struct {
			Parent swarm.AgentPresentation `json:"parent"`
			*swarm.State
		}{runtime.ParentState(state), state}
		if len(args) == 2 {
			switch args[1] {
			case "members":
				value = map[string]any{"parent": runtime.ParentState(state), "members": state.Members}
			case "tasks":
				value = state.Tasks
			case "messages":
				value = state.Messages
			case "publications":
				value = state.Publications
			case "workflows":
				value = state.Workflows
			case "integrations":
				value = state.Integrations
			case "previews":
				value = state.Previews
			case "raw":
				value = state
			default:
				return replCommandResult{err: fmt.Errorf("unknown swarm view")}
			}
		}
		return replCommandResult{err: ctx.replyLine(tools.Result(value))}
	}})
}

// registerWorkflowCommand registers /workflow separately from /swarm so the
// workflow command stays available while /swarm is disabled.
func registerWorkflowCommand(r *replCommandRegistry) {
	r.register(replCommand{name: "/workflow", usage: "/workflow <script.js> <input.json>", summary: "run a JavaScript workflow on the swarm runtime", run: func(ctx *ReplCommandContext, args []string) replCommandResult {
		if len(args) != 3 || ctx.state == nil || ctx.state.Swarm == nil {
			return replCommandResult{err: fmt.Errorf("usage: /workflow <script.js> <input.json>")}
		}
		// A slash command is explicit user input. Normal model calls use the
		// registry's filesystem tools and submit source to workflow_run.
		source, err := os.ReadFile(args[1])
		if err != nil {
			return replCommandResult{err: err}
		}
		input, err := os.ReadFile(args[2])
		if err != nil {
			return replCommandResult{err: err}
		}
		value, err := schema.DecodeJSON(string(input))
		if err != nil {
			return replCommandResult{err: err}
		}
		id, err := ctx.state.Swarm.StartWorkflow(ctx.operationContext(), string(source), value)
		if err != nil {
			return replCommandResult{err: err}
		}
		return replCommandResult{err: ctx.replyLine("Workflow started: " + id + ".")}
	}})
}
