package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"os"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/control"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
)

type RemoteTurnViewConfig struct {
	Root          control.ID
	Settings      appconfig.Settings
	Session       sessions.Session
	ArtifactStore artifacts.Store
	Budget        engine.RemoteTurnBudget
	Ui            turnui.TurnUI
	Settled       bool
	Schema        bool
}

// remoteTurnView tells a turn's UI what a backend's events say of the root
// it watches, as the agent's callbacks tell it of a turn run here. It runs on
// the one goroutine that follows the turn.
type RemoteTurnView struct {
	Settings         appconfig.Settings
	Session          sessions.Session
	ArtifactStore    artifacts.Store
	Budget           engine.RemoteTurnBudget
	Ui               turnui.TurnUI
	agg              *turnfmt.Aggregate
	Settled, Schema  bool
	Root             control.ID
	onChild          func(control.Event)
	Children         *remoteChildren
	Committed        uint64
	toldSince        int
	seen             map[string]uint64
	afterReasoning   bool
	Calls            map[string]messages.ChatMessageToolCall
	ends             map[string]remoteToolEnd
	started          map[string]bool
	startedOrder     []string
	peakIn, totalOut int
	totalIn          int
	liveOutBytes     int
	cacheRead        int
	cacheWrite       int
	summaryIn        int
	summaryOut       int
	ToolCalls        int
	toolErrors       int
	LastTool         string
	LastAnswer       string
	Ended            bool
	EndReply         *control.Reply
	EndRefused       *control.Refusal
	Interrupted      bool
}

type remoteToolEnd struct {
	took   time.Duration
	failed bool
}

func NewRemoteTurnView(cfg RemoteTurnViewConfig) *RemoteTurnView {
	agg := turnfmt.NewAggregate()
	turnui.SetTurnAggregate(cfg.Ui, agg)
	return &RemoteTurnView{
		Root:          cfg.Root,
		Settings:      cfg.Settings.Clone(),
		Session:       cfg.Session,
		ArtifactStore: cfg.ArtifactStore,
		Budget:        cfg.Budget,
		Ui:            cfg.Ui,
		agg:           agg,
		Settled:       cfg.Settled,
		Schema:        cfg.Schema,
		seen:          map[string]uint64{},
		Calls:         map[string]messages.ChatMessageToolCall{},
		ends:          map[string]remoteToolEnd{},
		started:       map[string]bool{},
		Children:      NewRemoteChildren(),
	}
}

func (v *RemoteTurnView) syncParentAggregate(outEst bool) {
	if v.agg == nil {
		return
	}
	liveOut := turnfmt.EstimatedStreamedTokens(v.liveOutBytes)
	in := v.totalIn + v.summaryIn
	out := v.totalOut + v.summaryOut + liveOut
	genOut := v.totalOut + liveOut
	v.agg.SetParent(in, out, genOut, false, outEst && liveOut > 0, turnfmt.Cost{})
}

// watched takes the committed count a watch found.
func (v *RemoteTurnView) watched(w control.Watched) {
	if w.Row != nil {
		v.Committed = max(v.Committed, w.Lines, w.Row.At)
	}
}

// over ends the turn by the answer the backend kept of it: its reply or its
// refusal, or neither where none was kept. An answer once told stays.
func (v *RemoteTurnView) over(reply *control.Reply, refused *control.Refusal) {
	if v.EndReply != nil || v.EndRefused != nil {
		return
	}
	v.Ended, v.EndReply, v.EndRefused = true, reply, refused
}

func (v *RemoteTurnView) refs() control.OutputRefs {
	if refs, ok := v.ArtifactStore.(control.OutputRefs); ok {
		return refs
	}
	return nil
}

// event tells one event.
func (v *RemoteTurnView) event(ev control.Event) {
	if ev.Agent != v.Root {
		v.Children.event(v.Ui, v.agg, ev)
		if v.onChild != nil {
			v.onChild(ev)
		}
		return
	}
	switch {
	case ev.Delta != nil:
		v.delta(*ev.Delta)
	case ev.Message != nil:
		v.toldSince++
		v.message(ev.Message.Line, ev.Message.Usage)
	case ev.Tool != nil:
		v.Tool(*ev.Tool)
	case ev.Notice != nil:
		v.notice(*ev.Notice)
	case ev.Checkpoint != nil:
		if ev.Checkpoint.Lines != nil {
			v.Committed = max(v.Committed, *ev.Checkpoint.Lines)
		}
		v.toldSince = 0
	case ev.End != nil:
		v.over(ev.End.Reply, ev.End.Refused)
	}
}

// freshDeltaText returns the portion of d.Text beyond what seen[d.Kind] has
// already observed, advancing seen[d.Kind]. It returns ok=false when the
// entire delta was already covered by earlier offsets.
func freshDeltaText(seen map[string]uint64, d control.Delta) (string, bool) {
	text := d.Text
	if at := seen[d.Kind]; d.At < at {
		skip := at - d.At
		if skip >= uint64(len(text)) {
			return "", false
		}
		text = text[skip:]
	}
	seen[d.Kind] = max(seen[d.Kind], d.At+uint64(len(d.Text)))
	return text, true
}

func (v *RemoteTurnView) delta(d control.Delta) {
	if d.Last {
		// The reply's text has ended: the next reply's text starts at 0.
		v.seen = map[string]uint64{}
		v.agg.ParentGeneratingPause()
		return
	}
	text, ok := freshDeltaText(v.seen, d)
	if !ok {
		return
	}
	if text != "" {
		v.liveOutBytes += len(text)
		v.agg.ParentGeneratingStart()
		v.syncParentAggregate(true)
	}
	switch d.Kind {
	case control.TextReasoning:
		if text != "" {
			v.afterReasoning = true
			v.Ui.ShowThinking(text)
		}
	case control.TextAnswer:
		v.Ui.ThinkingEnded()
		if v.Schema {
			return
		}
		if v.Settled {
			if text != "" {
				turnui.NotifyAssistantWriting(v.Ui)
			}
			return
		}
		if v.afterReasoning {
			text = turnui.TrimLeadingResponseNewlines(text)
			if text == "" {
				return
			}
			v.afterReasoning = false
		}
		v.Ui.AppendAssistantText(text)
	case control.TextCommentary:
		v.Ui.ThinkingEnded()
	}
}

func (v *RemoteTurnView) message(raw json.RawMessage, usage *control.LineUsage) {
	msg, err := control.LineToMessage(raw, v.Root, v.refs())
	if err != nil {
		v.Ui.AppendWarning("a transcript line could not be read: " + err.Error())
		return
	}
	v.applyMessage(msg, usage)
}

func (v *RemoteTurnView) applyMessage(msg messages.ChatMessage, usage *control.LineUsage) {
	switch msg.Role {
	case messages.MessageRoleAssistant:
		v.Ui.ThinkingEnded()
		v.agg.ParentGeneratingPause()
		v.liveOutBytes = 0
		for _, call := range msg.ToolCalls {
			v.Calls[call.ID] = call
		}
		if answer := messages.AnswerText(msg.TextBlocks); answer != "" {
			v.LastAnswer = answer
		} else if msg.Content != "" {
			v.LastAnswer = msg.Content
		}
		if usage != nil && usage.TokensReported {
			v.peakIn = max(v.peakIn, int(usage.InputTokens))
			v.totalIn += int(usage.InputTokens)
			v.totalOut += int(usage.OutputTokens)
			v.syncParentAggregate(false)
			v.Ui.RecordTurnTokens(v.peakIn, v.totalOut+v.summaryOut, false)
			if usage.InputTokens > 0 {
				v.Ui.RecordContextUsage(int(usage.InputTokens), false, v.BudgetDetails())
			}
		}
		if usage != nil && usage.CacheReported {
			v.cacheRead += int(usage.CacheReadTokens)
			v.cacheWrite += int(usage.CacheWriteTokens)
		}
		// A reply that came whole ends its text, mark or no mark.
		v.seen = map[string]uint64{}
		v.afterReasoning = false
	case messages.MessageRoleTool:
		v.toolResult(msg)
	}
}

func (v *RemoteTurnView) BudgetDetails() turnfmt.BudgetDetails {
	if v.Budget != nil {
		if b := v.Budget.CurrentBudget(&v.Settings); b != nil {
			return *b
		}
	}
	return turnfmt.BudgetDetails{Input: v.Settings.MaxHistoryTokens}
}

func (v *RemoteTurnView) callOf(id, name string) messages.ChatMessageToolCall {
	if call, ok := v.Calls[id]; ok {
		return call
	}
	return messages.ChatMessageToolCall{ID: id, Name: name, Arguments: "{}"}
}

func (v *RemoteTurnView) startToolCall(call messages.ChatMessageToolCall) {
	v.Calls[call.ID] = call
	if !v.started[call.ID] {
		v.started[call.ID] = true
		v.startedOrder = append(v.startedOrder, call.ID)
	}
	v.ToolCalls++
	v.LastTool = call.Name
	v.Ui.AppendToolStart([]messages.ChatMessageToolCall{call})
	v.Children.spawned(call)
}

func (v *RemoteTurnView) Tool(t control.ToolEvent) {
	switch t.State {
	case "start":
		v.agg.ParentGeneratingPause()
		call := v.callOf(t.ID, t.Name)
		if call.DisplayID == "" {
			call.DisplayID = t.Display
		}
		v.startToolCall(call)
	case "end":
		v.ends[t.ID] = remoteToolEnd{took: time.Duration(t.Ns), failed: t.Failed}
	}
}

// toolResult ends a call with what it answered: the backend tells a call's
// end before its result's line, and polly's UI takes the two together.
func (v *RemoteTurnView) toolResult(msg messages.ChatMessage) {
	call := v.callOf(msg.ToolCallID, msg.ToolName)
	end := v.ends[msg.ToolCallID]
	content := msg.GetContent()
	var err error
	if ok, present := msg.Metadata[messages.MetadataKeyToolSucceeded].(bool); end.failed || (present && !ok) {
		err = errors.New(firstLine(content, "the tool failed"))
		v.toolErrors++
	}
	if !v.started[msg.ToolCallID] {
		v.Ui.AppendToolStart([]messages.ChatMessageToolCall{call})
	}
	delete(v.started, msg.ToolCallID)
	delete(v.ends, msg.ToolCallID)
	v.Ui.AppendToolEnd(call, content, end.took, err)
	v.Ui.AppendToolResult(call, msg)
	v.Children.result(v.Ui, call, content)
	if images := turnui.InspectionTranscriptImages(msg, v.ArtifactStore); len(images) > 0 {
		v.Ui.AppendToolMedia(call, images)
	}
}

func firstLine(text, otherwise string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	if line == "" {
		return otherwise
	}
	return line
}

func (v *RemoteTurnView) notice(n control.Notice) {
	switch n.Kind {
	case "note":
		if n.Text == "" {
			return
		}
		if n.Feature == "compaction" {
			v.Ui.AppendNotice(n.Text)
			return
		}
		v.Ui.AppendWarning(n.Text)
	case "retry":
		if n.Waiting {
			v.agg.ParentGeneratingPause()
		}
		ui, ok := v.Ui.(turnui.RetryStatusUI)
		if !ok {
			return
		}
		event := llm.RetryEvent{Waiting: n.Waiting, RetryCount: int(n.Attempt), Delay: time.Duration(n.DelayNs), Canceled: n.Cancelled}
		if n.Waiting {
			event.NextRetryAt = time.Now().Add(event.Delay)
		}
		if n.Cause != "" {
			event.Err = errors.New(n.Cause)
		}
		if n.WaitError != "" {
			event.WaitError = errors.New(n.WaitError)
		}
		ui.ModelRetry(event)
	case "summary":
		if n.Usage != nil {
			v.summaryIn += int(n.Usage.InputTokens)
			v.summaryOut += int(n.Usage.OutputTokens)
			v.syncParentAggregate(false)
			v.Ui.RecordTurnTokens(v.peakIn, v.totalOut+v.summaryOut, false)
		}
	}
}

// catchUp tells the committed lines a connection that ended missed: those
// past the ones it was told, starting from line index from.
func (v *RemoteTurnView) CatchUp(from uint64, lines []json.RawMessage) {
	skip := min(v.toldSince, len(lines))
	for _, raw := range lines[skip:] {
		msg, err := control.LineToMessage(raw, v.Root, v.refs())
		if err != nil {
			continue
		}
		switch msg.Role {
		case messages.MessageRoleAssistant:
			if text := messages.AnswerText(msg.TextBlocks); text != "" && !v.Settled && !v.Schema {
				v.Ui.AppendAssistantText(text)
			} else if msg.Content != "" && !v.Settled && !v.Schema {
				v.Ui.AppendAssistantText(msg.Content)
			}
			for _, call := range msg.ToolCalls {
				v.Calls[call.ID] = call
				if !v.started[call.ID] {
					v.startToolCall(call)
				}
			}
			v.applyMessage(msg, nil)
		case messages.MessageRoleTool:
			v.toolResult(msg)
		}
	}
	v.Committed = from + uint64(len(lines))
	v.toldSince = 0
}

// endAnswer is how the turn ended, as its end event said.
func (v *RemoteTurnView) EndAnswer() (control.Reply, error) {
	switch {
	case v.EndReply != nil:
		return *v.EndReply, nil
	case v.EndRefused != nil:
		return control.Reply{}, fmt.Errorf("the turn failed: %s", v.EndRefused.Text)
	}
	return control.Reply{}, errors.New("the turn ended and its answer was not kept")
}

// finish settles the turn's UI from how the turn ended, and returns the exit
// code its outcome maps to.
func (v *RemoteTurnView) Finish(ctx context.Context, config *appconfig.Config, schema *llm.Schema, reply control.Reply, complete func(messages.StopReason, error), model string, started time.Time) (int, error) {
	for _, id := range v.startedOrder {
		if !v.started[id] {
			continue
		}
		end := v.ends[id]
		var toolErr error
		switch {
		case end.failed:
			toolErr = errors.New("the tool failed")
		case reply.Stop == control.StopCancelled:
			if v.Interrupted && context.Cause(ctx) != nil {
				toolErr = context.Cause(ctx)
			} else {
				toolErr = context.Canceled
			}
		case reply.Stop != control.StopEndTurn && reply.Stop != control.StopContentFilter && reply.Stop != control.StopMaxTokens && reply.Stop != control.StopMaxIterations:
			toolErr = errors.New(firstLine(reply.Failure, "the tool did not finish"))
		}
		v.Ui.AppendToolEnd(v.callOf(id, ""), "", end.took, toolErr)
	}
	v.started = map[string]bool{}
	v.startedOrder = nil
	in := v.peakIn
	if in == 0 {
		in = int(reply.Usage.InputTokens)
	}
	out := int(reply.Usage.OutputTokens)
	v.totalIn = max(v.totalIn, int(reply.Usage.InputTokens))
	v.totalOut = max(v.totalOut, out)
	v.liveOutBytes = 0
	v.syncParentAggregate(false)
	// The agents' totals so far came from their live events alone, and
	// catching up reads only the root's lines. The reply counts them all.
	v.agg.ReconcileMembers(int(reply.Agents.InputTokens), int(reply.Agents.OutputTokens))
	v.agg.Finish()
	v.Ui.RecordTurnTokens(in, out, false)
	if reply.Context.Used > 0 {
		budget := v.BudgetDetails()
		if reply.Context.Size > 0 {
			budget.Input = int(reply.Context.Size)
		}
		if v.Budget != nil {
			v.Budget.RecordBudget(&v.Settings, budget)
		}
		v.Ui.RecordContextUsage(int(reply.Context.Used), false, budget)
	}
	reason := messages.StopReasonEndTurn
	code := 0
	var err error
	switch reply.Stop {
	case control.StopEndTurn:
	case control.StopContentFilter:
		reason = messages.StopReasonContentFilter
	case control.StopMaxTokens:
		reason, code = messages.StopReasonMaxTokens, 2
		v.Ui.AppendWarning("response truncated " + engine.TruncationCause(0, v.Settings.MaxTokens))
	case control.StopMaxIterations:
		reason, code = messages.StopReasonMaxIterations, 3
		err = fmt.Errorf("%w (%d model calls)", llm.ErrMaxIterations, reply.ModelCalls)
	case control.StopCancelled:
		reason, code = messages.StopReasonError, 130
		if v.Interrupted && context.Cause(ctx) != nil {
			err = context.Cause(ctx)
		} else {
			err = ErrStoppedElsewhere
		}
	default:
		reason, code = messages.StopReasonError, 1
		err = errors.New(firstLine(reply.Failure, "the turn failed in the backend"))
	}
	if err == nil && config.SchemaPath != "" {
		turnui.PauseTurnActivity(v.Ui)
		output := ""
		if reply.Output != nil {
			output = *reply.Output
		}
		if serr := turnui.OutputStructured(output, schema); serr != nil {
			err, code, reason = serr, 1, messages.StopReasonError
		}
	}
	if v.Settled && config.SchemaPath == "" {
		if err == nil && v.LastAnswer != "" {
			v.Ui.AppendAssistantText(v.LastAnswer)
		} else if err != nil {
			var name string
			if v.Session != nil {
				name, _ = v.Session.GetName(context.WithoutCancel(ctx))
			}
			text := v.LastAnswer
			if text == "" {
				text = "Blocked: " + err.Error() + "\n\nSession: " + name + "\n"
			}
			v.Ui.AppendAssistantText(text)
		}
	}
	v.Ui.FinishTextTurn()
	if outputErr := turnui.FlushTurnOutputError(v.Ui); outputErr != nil {
		err, code = errors.Join(err, outputErr), 1
	}
	complete(reason, err)
	if config.Metadata {
		aggSnap := v.agg.Snapshot()
		metaIn, metaOut, metaCost := int(reply.Usage.InputTokens), int(reply.Usage.OutputTokens), turnfmt.Cost{}
		if aggSnap.In > 0 || aggSnap.Out > 0 || aggSnap.Cost.Known {
			metaIn, metaOut, metaCost = aggSnap.In, aggSnap.Out, aggSnap.Cost
		}
		meta := turnui.MetadataFields{
			StopReason: reason, Model: model, Iterations: int(reply.ModelCalls), ToolCalls: int(reply.ToolCalls), ToolErrors: int(reply.ToolFails),
			LastTool: v.LastTool, InputTokens: metaIn, OutputTokens: metaOut,
			CacheReadTokens: int(reply.Usage.CacheReadTokens), CacheWriteTokens: int(reply.Usage.CacheWriteTokens),
			Throughput: aggSnap.Throughput, Cost: metaCost, DurationMS: time.Since(started).Milliseconds(),
		}
		if err != nil {
			meta.Err = err.Error()
		}
		turnui.WriteMetadata(os.Stderr, meta)
	}
	return code, err
}
