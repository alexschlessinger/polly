package swarm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/workflow"
)

const inspectionBytes = 16 << 10

// The rich wrapper keeps full content in a text attachment. The agent stores
// and authorizes its receipt in the caller's own conversation, just like other
// tool artifacts. Direct Go callers retain the complete, readable text.
type inspectionTool struct {
	*tools.Func
}

func (t *inspectionTool) Unwrap() tools.Tool { return t.Func }

func (t *inspectionTool) ExecuteOutput(ctx context.Context, args map[string]any) (tools.ToolOutput, error) {
	text, err := t.Execute(ctx, args)
	return inspectionOutput(t.Name, text), err
}

func inspectionOutput(name, text string) tools.ToolOutput {
	if len(text) <= inspectionBytes {
		return tools.ToolOutput{Text: text}
	}
	return tools.ToolOutput{
		Text:  clipInspection(text, inspectionBytes/2) + "\nFull selected content is attached. Use read_artifact with its receipt ID: offset/limit for lines, query for literal search, or byte_offset for exact byte paging.",
		Media: []tools.ToolMedia{{Data: []byte(text), MIMEType: "text/plain", Name: name + ".json"}},
	}
}

func clipInspection(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	end := limit
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end] + "…"
}

func inspectionParams(extra schema.Params) schema.Params {
	if extra == nil {
		extra = schema.Params{}
	}
	extra["offset"] = schema.Int("1-based listing position (default 1)")
	extra["limit"] = schema.Int("Maximum listing entries (default 50, maximum 100); also bounded to 16 KiB")
	return extra
}

type inspectionPage struct {
	Items []any `json:"items"`
	Total int   `json:"total"`
	Next  int   `json:"next,omitempty"`
}

func pageInspection(items []any, a tools.Args) (inspectionPage, error) {
	offset, limit := a.Int("offset", 1), a.Int("limit", 50)
	if offset < 1 || limit < 1 || limit > 100 {
		return inspectionPage{}, errors.New("offset must be positive and limit between 1 and 100")
	}
	return pageItems(items, offset, limit, inspectionBytes-2048)
}

// pageItems cuts one page of at most limit items whose indented JSON fits in
// room bytes; Next is the 1-based offset that continues the listing.
func pageItems(items []any, offset, limit, room int) (inspectionPage, error) {
	page := inspectionPage{Items: []any{}, Total: len(items)}
	bytes := 128 // envelope and continuation reserve
	for i := min(offset-1, len(items)); i < len(items); i++ {
		data, err := json.MarshalIndent(items[i], "", "  ")
		if err != nil {
			return page, err
		}
		// A single oversized entry must advance the page. The rich tool
		// wrapper attaches it in full instead of returning an empty loop.
		if len(page.Items) >= limit || len(page.Items) > 0 && bytes+len(data)+256 > room {
			page.Next = i + 1
			break
		}
		page.Items = append(page.Items, items[i])
		bytes += len(data) + 256
	}
	return page, nil
}

func sortedInspectionIDs[T any](items map[string]T) []string {
	return slices.Sorted(maps.Keys(items))
}

func taskSummary(s *State, t *Task) any {
	return map[string]any{"id": t.ID, "owner": t.Owner,
		"status": t.Status, "displayStatus": TaskStatusIn(s, t), "revision": t.Revision,
		"requirement": t.Requirement, "deferred": TaskDeferred(s, t),
		"description": clipInspection(t.Description, 512), "read": map[string]any{"view": "tasks", "id": t.ID, "section": "result"}}
}

func (r *Runtime) inspectTasks(ctx context.Context, a tools.Args) (any, error) {
	s, err := r.read(ctx)
	if err != nil {
		return nil, err
	}
	if id := a.String("id"); id != "" {
		t := s.Tasks[id]
		if t == nil {
			for _, m := range s.Members {
				if id == m.ID || id == agentName(m) || "/root/"+id == agentName(m) {
					return nil, fail("task_id_required", fmt.Sprintf("%q identifies worker %s, not a task. Use list_agents({path_prefix:%q,details:true}) for its current task ID, then swarm_read({view:\"tasks\",id:\"TASK_ID\",section:%q})", id, agentName(m), agentName(m), a.String("section")))
				}
			}
			return nil, fail("unknown_task", "unknown task ID; use swarm_read({view:\"tasks\"}) to list task IDs, or list_agents({details:true}) to find a worker's current task")
		}
		var value any
		switch a.String("section") {
		case "", "summary":
			value = taskSummary(s, t)
		case "details":
			copy := PresentTask(s, t)
			copy.Result = nil
			value = copy
		case "result":
			value = t.Result
			if e := s.Executions[t.Execution]; value == nil && e != nil && e.Result != nil {
				value = e.Result.Value
			}
		default:
			return nil, errors.New("task section must be summary, details or result")
		}
		return selectInspection(value, a.String("pointer"))
	}
	if a.String("section") != "" && a.String("section") != "summary" || a.String("pointer") != "" {
		return nil, errors.New("task selection is required for details, result or pointer")
	}
	items := []any{}
	for _, id := range sortedInspectionIDs(s.Tasks) {
		items = append(items, taskSummary(s, s.Tasks[id]))
	}
	return pageInspection(items, a)
}

func (r *Runtime) inspectAgents(ctx context.Context, actor string, a tools.Args) (any, error) {
	s, err := r.read(ctx)
	if err != nil {
		return nil, err
	}
	items := []any{}
	prefix, details := a.String("path_prefix"), a.Bool("details")
	for _, id := range sortedInspectionIDs(s.Members) {
		m := s.Members[id]
		name := agentName(m)
		if prefix != "" && name != prefix && !strings.HasPrefix(name, strings.TrimSuffix(prefix, "/")+"/") {
			continue
		}
		if details {
			items = append(items, map[string]any{"agent_name": name, "agent_status": delegationStatus(s, m), "id": m.ID, "name": m.Name, "label": clipInspection(m.Label, 512), "context": m.Context, "task": m.Task, "execution": m.Execution, "state": MemberState(s, m), "readOnly": m.ReadOnly, "sandboxPresets": m.SandboxPresets})
		} else {
			items = append(items, map[string]any{"agent_name": name, "id": m.ID, "label": clipInspection(m.Label, 512), "state": summarizeAgentState(MemberState(s, m)), "readOnly": m.ReadOnly})
		}
	}
	page, err := pageInspection(items, a)
	if err != nil {
		return nil, err
	}
	ps := r.ParentState(s)
	var parentState any = ps
	if !details {
		parentState = summarizeAgentState(ps)
	}
	return struct {
		inspectionPage
		Self        string `json:"self"`
		Parent      string `json:"parent"`
		ParentState any    `json:"parentState"`
	}{page, actor, r.ID, parentState}, nil
}

func stepSummary(step workflow.Step) any {
	var failure any
	if step.Error != nil {
		failure = map[string]any{"code": step.Error.Code, "message": clipInspection(step.Error.Message, 512)}
	}
	return map[string]any{"id": step.ID, "kind": step.Kind, "status": step.Status, "started": step.Started, "finished": step.Finished, "error": failure}
}

func (r *Runtime) inspectWorkflow(ctx context.Context, a tools.Args) (any, error) {
	s, err := r.read(ctx)
	if err != nil {
		return nil, err
	}
	w := s.Workflows[a.String("id")]
	if w == nil {
		return nil, errors.New("unknown workflow")
	}
	var value any
	switch a.String("section") {
	case "", "summary":
		counts := map[string]int{}
		for _, step := range w.Steps {
			counts[step.Status]++
		}
		agents := []any{}
		var taskByExec map[string]string
		for _, id := range sortedInspectionIDs(s.Executions) {
			e := s.Executions[id]
			if ExecutionWorkflow(s, e) == w.ID {
				task := ""
				if e.Result != nil {
					task = e.Result.Task
				}
				if task == "" {
					if taskByExec == nil {
						taskByExec = make(map[string]string, len(s.Tasks))
						for _, t := range s.Tasks {
							if t.Execution != "" {
								taskByExec[t.Execution] = t.ID
							}
						}
					}
					task = taskByExec[e.ID]
				}
				agents = append(agents, map[string]any{"session": e.Member, "execution": e.ID, "task": task, "status": e.Status, "error": clipInspection(e.Error, 512)})
			}
		}
		page, pageErr := pageInspection(agents, a)
		if pageErr != nil {
			return nil, pageErr
		}
		var failure any
		if w.Error != nil {
			failure = map[string]any{"code": w.Error.Code, "message": clipInspection(w.Error.Message, 512)}
		}
		summary := map[string]any{"id": w.ID, "name": clipInspection(w.Name, 512), "run": w.Run, "status": w.Status, "acknowledged": w.Acknowledged, "steps": len(w.Steps), "stepCounts": counts, "agents": page, "error": failure, "deferred": DeferredCount(s, w.ID), "started": w.Started, "finished": w.Finished, "read": "Use section=steps to list step IDs; section=step with step=<id> to inspect one. Sections source, input and output are also available; pointer selects a JSON Pointer within the selected value."}
		if next := workflowNext(w); next != "" {
			summary["next"] = next
		}
		value = summary
	case "steps":
		items := []any{}
		for _, step := range w.Steps {
			items = append(items, stepSummary(step))
		}
		value, err = pageInspection(items, a)
		if err != nil {
			return nil, err
		}
	case "step":
		found := false
		for _, step := range w.Steps {
			if step.ID == a.String("step") {
				value, found = step, true
				break
			}
		}
		if !found {
			return nil, errors.New("unknown step in this workflow")
		}
	case "source":
		value = w.Source
	case "input":
		value = w.Input
	case "output":
		value = w.Output
	default:
		return nil, errors.New("workflow section must be summary, steps, step, source, input or output")
	}
	return selectInspection(value, a.String("pointer"))
}

// JSON Pointer is a selector, not an expression language. Round-trip with
// UseNumber so large integer results survive selection without float rounding.
func selectInspection(value any, pointer string) (any, error) {
	if pointer == "" {
		return value, nil
	}
	if !strings.HasPrefix(pointer, "/") {
		return nil, errors.New("pointer must be empty or start with /")
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	// An interface containing a pointer would otherwise decode back into that
	// concrete type instead of producing the generic JSON selected below.
	value = nil
	if err = decoder.Decode(&value); err != nil {
		return nil, err
	}
	for _, token := range strings.Split(pointer[1:], "/") {
		for i := 0; i < len(token); i++ {
			if token[i] == '~' {
				if i+1 >= len(token) || token[i+1] != '0' && token[i+1] != '1' {
					return nil, errors.New("invalid JSON Pointer escape")
				}
				i++
			}
		}
		token = strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
		switch v := value.(type) {
		case map[string]any:
			var ok bool
			value, ok = v[token]
			if !ok {
				return nil, fmt.Errorf("pointer key %q is unavailable", token)
			}
		case []any:
			i, e := strconv.Atoi(token)
			if e != nil || i < 0 || i >= len(v) || strconv.Itoa(i) != token {
				return nil, errors.New("pointer array index is unavailable")
			}
			value = v[i]
		default:
			return nil, errors.New("pointer cannot descend into a scalar")
		}
	}
	return value, nil
}

// workflowNext tells the parent what the report asks of it now.
func workflowNext(w *workflow.Report) string {
	switch {
	case w.Status == "running":
		return "Running: continue your own work if you have any; results reach you at each step. Park with wait_agent when you have nothing else to do; do not poll. It wakes you once when the workflow finishes or when mail addresses you."
	case w.Acknowledged:
		return ""
	case w.Status == "completed":
		return "Completed; its output is delivered with the notice. swarm_read({view: \"workflows\", id: \"" + w.ID + "\", section: \"output\"}) shows it again; no acknowledgment is needed."
	default:
		return "Terminal " + w.Status + ": inspect steps and agents, then either recover its work or report the failure and swarm_control({action: \"acknowledge_workflow\", id: \"" + w.ID + "\", defer: true, note: \"...\"}) to retain unresolved work for later. Deferral does not accept, apply, or cancel work."
	}
}

// Model inspection summarizes the existing presentation; Go and UI consumers
// retain AgentPresentation and its full execution and task provenance.
type agentStateSummary struct {
	Lifecycle  Lifecycle  `json:"lifecycle"`
	TaskStatus string     `json:"taskStatus,omitempty"`
	Attention  bool       `json:"attention"`
	Deferred   bool       `json:"deferred"`
	Detail     string     `json:"detail,omitempty"`
	RetryPause RetryPause `json:"retryPause,omitzero"`
}

func summarizeAgentState(p AgentPresentation) agentStateSummary {
	detail := p.Detail
	if detail == p.TaskStatus {
		detail = ""
	}
	pause := p.RetryPause
	pause.Reason = clipInspection(pause.Reason, 512)
	return agentStateSummary{Lifecycle: p.Lifecycle, TaskStatus: p.TaskStatus,
		Attention: p.Attention, Deferred: p.Deferred, Detail: clipInspection(detail, 512), RetryPause: pause}
}

func (r *Runtime) registerReader(registry *tools.ToolRegistry, actor string) {
	views := []string{"status", "tasks", "messages", "publications"}
	desc := "Requests awaiting your reply, teammates still working, and your remaining iteration allowance."
	sections := "status: decisions or working; tasks: summary (default), details (provenance and captured commits) or result"
	selection := "Select a task ID, addressed message ID or publication ID; worker names and member IDs are not task IDs"
	pointer := "JSON Pointer within selected task content"
	workflowDesc := ""
	params := schema.Params{}
	if actor == r.ID {
		views = append(views, "workflows")
		desc = "What needs your decision and what is still working; counts are totals and next names the first action."
		sections += "; workflows: summary (default), steps, step, source, input or output"
		selection += "; required for workflow inspection"
		pointer = "JSON Pointer within selected task or workflow content"
		workflowDesc = " Parents can also inspect workflows by id."
		params["step"] = schema.S("Stable workflow step ID for section=step")
	}
	params["view"] = schema.Enum("View to read (default status)", views...)
	params["id"] = schema.S(selection)
	params["section"] = schema.S(sections)
	params["pointer"] = schema.S(pointer)
	params["query"] = schema.S("publications: literal, case-insensitive text query, exact fact key, or publication ID")
	params["kind"] = schema.Enum("publications: keep only host facts or only findings", PublicationKindHost, PublicationKindFinding)
	desc += " Select view for tasks, messages or publications." + workflowDesc + " Use id and section for saved evidence. Use list_agents to inspect workers. Messages are restricted to your inbox. Page lists using next as offset. Large selections attach full content for read_artifact. Reading never acknowledges delivery, accepts work or changes task state."
	registerCoordinationTool(registry, "swarm_read", desc, inspectionParams(params), nil, func(ctx context.Context, a tools.Args) (any, error) {
		return r.inspect(ctx, actor, a)
	})
}

func (r *Runtime) inspect(ctx context.Context, actor string, a tools.Args) (any, error) {
	switch a.String("view") {
	case "", "status":
		return r.status(ctx, actor, a)
	case "tasks":
		return r.inspectTasks(ctx, a)
	case "messages":
		return r.inspectMessages(ctx, actor, a)
	case "publications":
		return r.inspectPublications(ctx, a)
	case "workflows":
		// Schema visibility alone is not an authority boundary.
		if actor != r.ID {
			return nil, errors.New("workflow inspection requires parent authority")
		}
		if a.String("id") == "" {
			return nil, errors.New("workflow inspection requires an id")
		}
		return r.inspectWorkflow(ctx, a)
	default:
		return nil, errors.New("unknown swarm view")
	}
}

func (r *Runtime) inspectMessages(ctx context.Context, actor string, a tools.Args) (any, error) {
	s, err := r.read(ctx)
	if err != nil {
		return nil, err
	}
	if id := a.String("id"); id != "" {
		m := s.Messages[id]
		if m == nil || m.To != actor {
			return nil, errors.New("unknown addressed message")
		}
		return m, nil
	}
	items := []any{}
	for _, m := range inbox(s, actor, false) {
		copy := *m
		copy.Text = clipInspection(copy.Text, 512)
		items = append(items, copy)
	}
	return pageInspection(items, a)
}

func (r *Runtime) inspectPublications(ctx context.Context, a tools.Args) (any, error) {
	s, err := r.read(ctx)
	if err != nil {
		return nil, err
	}
	items := []any{}
	if len(s.Publications) == 0 {
		return pageInspection(items, a)
	}
	confs := newPublicationConfirmationIndex(s)
	// A digest admitted as a peer message names the publication by ID; the
	// ID selects it exactly, as a query or as the selection argument.
	selected, query := a.String("id"), strings.ToLower(a.String("query"))
	for _, id := range sortedInspectionIDs(s.Publications) {
		p := s.Publications[id]
		if selected != "" && p.ID != selected {
			continue
		}
		if kind := a.String("kind"); kind != "" && publicationKind(p) != kind {
			continue
		}
		if selected == "" && !strings.Contains(strings.ToLower(p.Text), query) && strings.ToLower(p.ID) != query && strings.ToLower(p.Key) != query {
			continue
		}
		items = append(items, presentPublicationWith(s, p, confs.Confirmations(s, p)))
	}
	return pageInspection(items, a)
}

// statusSummary is the swarm_read result:
// totals, the actor's budget, the first thing to do, and the first page of
// each list with the offset that continues it. Counts and next never read a
// truncated page.
type statusSummary struct {
	Counts            Counts         `json:"counts"`
	Budget            *Budget        `json:"budget,omitempty"`
	Next              string         `json:"next"`
	NeedsDecision     []DecisionItem `json:"needs_decision"`
	NeedsDecisionNext int            `json:"needsDecisionNext,omitempty"`
	Working           []WorkingItem  `json:"working"`
	WorkingNext       int            `json:"workingNext,omitempty"`
}

// Room for the summary's two first pages, leaving the envelope, counts and
// next well inside the inspection budget.
const (
	statusDecisionsRoom = 9 << 10
	statusWorkingRoom   = 4 << 10
)

// status answers swarm_read for actor: the summary, or one paged list when
// section names it.
func (r *Runtime) status(ctx context.Context, actor string, a tools.Args) (any, error) {
	s, err := r.read(ctx)
	if err != nil {
		return nil, err
	}
	p := Present(s, actor, r.ID)
	switch a.String("section") {
	case "":
		return summarize(p)
	case "decisions":
		return pageInspection(anyItems(p.Decisions), a)
	case "working":
		return pageInspection(anyItems(p.Working), a)
	}
	return nil, errors.New("status section must be decisions or working")
}

func summarize(p Presentation) (statusSummary, error) {
	decisions, err := pageItems(anyItems(p.Decisions), 1, 50, statusDecisionsRoom)
	if err != nil {
		return statusSummary{}, err
	}
	working, err := pageItems(anyItems(p.Working), 1, 50, statusWorkingRoom)
	if err != nil {
		return statusSummary{}, err
	}
	out := statusSummary{Counts: p.Counts, Budget: p.Budget, Next: p.Next, NeedsDecision: []DecisionItem{}, NeedsDecisionNext: decisions.Next, Working: []WorkingItem{}, WorkingNext: working.Next}
	for _, item := range decisions.Items {
		out.NeedsDecision = append(out.NeedsDecision, item.(DecisionItem))
	}
	for _, item := range working.Items {
		out.Working = append(out.Working, item.(WorkingItem))
	}
	return out, nil
}

func anyItems[T any](items []T) []any {
	out := make([]any, 0, len(items))
	for _, item := range items {
		out = append(out, item)
	}
	return out
}
