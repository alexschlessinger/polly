package commands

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

func RegisterSwarmCommands(r *replCommandRegistry) {
	r.Register(ReplCommand{Name: "/swarm", Usage: "/swarm [members|tasks|messages|publications|workflows|integrations|previews|raw|stop ID|resume ID [ADDITIONAL_ITERATIONS]|grant N|cleanup CONTEXT_ID|cleanup all|discard CONTEXT_ID|forget|cancel-workflow ID|acknowledge-workflow ID|defer-workflow ID NOTE]", Summary: "inspect and control this parent's shared swarm", busySafe: true, Run: func(ctx *ReplCommandContext, args []string) ReplCommandResult {
		if ctx.State == nil || ctx.State.Swarm == nil {
			return ReplCommandResult{Err: ctx.replyLine("no parent swarm runtime is attached")}
		}
		runtime := ctx.State.Swarm
		opCtx := ctx.operationContext()
		if len(args) == 2 && args[1] == "forget" {
			return ReplCommandResult{Err: ctx.maintainSwarm("swarm forget", "swarm snapshot references forgotten; original snapshots can no longer be restored", runtime.Forget)}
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
				return ReplCommandResult{Err: ctx.maintainSwarm("swarm cleanup", "swarm workspace cleanup complete", func(opCtx context.Context) error { return runtime.Cleanup(opCtx, id) })}
			case "discard":
				id := args[2]
				return ReplCommandResult{Err: ctx.maintainSwarm("swarm discard", "swarm workspace discarded", func(opCtx context.Context) error { return runtime.Discard(opCtx, id) })}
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
				return ReplCommandResult{Err: err}
			}
			return ReplCommandResult{Err: ctx.replyLine(reply)}
		}
		if ctx.Managed != nil {
			section := ""
			if len(args) == 2 {
				section = args[1]
			}
			ctx.Managed.OpenSwarm(section)
			return ReplCommandResult{}
		}
		state, err := runtime.State(opCtx)
		if err != nil {
			return ReplCommandResult{Err: err}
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
				return ReplCommandResult{Err: fmt.Errorf("unknown swarm view")}
			}
		}
		return ReplCommandResult{Err: ctx.replyLine(tools.Result(value))}
	}})
}

// registerWorkflowCommand registers /workflow separately from /swarm so the
// workflow command stays available while /swarm is disabled.
func registerWorkflowCommand(r *replCommandRegistry) {
	r.Register(ReplCommand{Name: "/workflow", Usage: "/workflow <script.js> <input.json>", Summary: "run a JavaScript workflow on the swarm runtime", Run: func(ctx *ReplCommandContext, args []string) ReplCommandResult {
		if len(args) != 3 || ctx.State == nil || ctx.State.Swarm == nil {
			return ReplCommandResult{Err: fmt.Errorf("usage: /workflow <script.js> <input.json>")}
		}
		// A slash command is explicit user input. Normal model calls use the
		// registry's filesystem tools and submit source to workflow_run.
		source, err := os.ReadFile(args[1])
		if err != nil {
			return ReplCommandResult{Err: err}
		}
		input, err := os.ReadFile(args[2])
		if err != nil {
			return ReplCommandResult{Err: err}
		}
		value, err := schema.DecodeJSON(string(input))
		if err != nil {
			return ReplCommandResult{Err: err}
		}
		id, err := ctx.State.Swarm.StartWorkflow(ctx.operationContext(), string(source), value)
		if err != nil {
			return ReplCommandResult{Err: err}
		}
		return ReplCommandResult{Err: ctx.replyLine("Workflow started: " + id + ".")}
	}})
}

func (c *ReplCommandContext) maintainSwarm(label, success string, run func(context.Context) error) error {
	if c.Managed != nil {
		return c.Managed.StartSwarmMaintenance(label, success, run)
	}
	if err := run(c.operationContext()); err != nil {
		return err
	}
	return c.replyLine(success)
}
