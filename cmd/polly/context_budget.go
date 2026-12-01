package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/swarm"
	"github.com/alexschlessinger/pollytool/tools"
)

const contextWindowDiscoveryTimeout = 5 * time.Second
const defaultContextBudget = 256_000

// contextWindowFor asks the model metadata service for the model's context
// window each turn; freshness and identity belong to that service, and legacy
// session ContextWindows are not consulted. 0 means unknown.
func (s *conversationState) contextWindowFor(ctx context.Context, model string) int {
	info, host, ok := s.modelInfoFor(ctx, model, s.settings.ModelHost)
	if !ok {
		return 0
	}
	return info.EffectiveCapabilities(host).ContextWindow()
}

// modelInfoFor looks up the model's catalog entry for a route, with the host
// its capabilities and prices are read for.
func (s *conversationState) modelInfoFor(ctx context.Context, model, modelHost string) (llm.ModelInfo, string, bool) {
	if s.agent == nil {
		return llm.ModelInfo{}, "", false
	}
	bounded, cancel := context.WithTimeout(ctx, contextWindowDiscoveryTimeout)
	defer cancel()
	target := modelMetadataTarget(model, modelHost, s.metadataBaseURL)
	cat, _ := s.agent.LookupModel(bounded, target, false)
	if len(cat.Models) == 0 {
		return llm.ModelInfo{}, "", false
	}
	return cat.Models[0], llm.RouteHost(target), true
}

// modelMetadataTarget is the lookup a turn makes for model's context window.
// A prefetch must build the same target, or it warms a different cache entry.
func modelMetadataTarget(model, host, baseURL string) llm.ModelTarget {
	provider, name, _ := strings.Cut(model, "/")
	return llm.ModelTarget{Provider: provider, Model: name, Host: host, BaseURL: modelMetadataBaseURL(provider, baseURL)}
}

// The global base URL configures compatible endpoints, not native provider APIs.
func modelMetadataBaseURL(provider, baseURL string) string {
	if provider == "anthropic" || provider == "gemini" {
		return ""
	}
	return baseURL
}

// contextLimit resolves the configured limit before the room a request keeps
// for its reply: the agent clamps it to the model's window.
func (s *Settings) contextLimit(window int) int {
	if !s.AutoMaxContext {
		return s.MaxHistoryTokens
	}
	if window > 0 {
		return window
	}
	return defaultContextBudget
}

// contextSnapshot describes the request view beside the stored transcript.
// Role tokens are estimates; trend tokens are provider-reported input counts.
type contextSnapshot struct {
	roles                                           []contextRoleUsage
	summaries, clears, storedMessages, storedTokens int
	cache                                           string
	cacheFraction                                   float64
	cacheKnown                                      bool
	trend                                           []contextTrendPoint
	usage                                           contextSessionUsage
}

type contextRoleUsage struct {
	role          string
	count, tokens int
}

// contextTrendPoint is one reported assistant request, in chronological order.
// Tokens are absolute input counts, never percentages of the current model's
// budget. Compacted marks the first reported request after any compaction.
type contextTrendPoint struct {
	tokens    int
	compacted bool
}

// collectContextSnapshot uses history as the agent sends it, compaction markers
// applied, with the same generated system guidance as a request. It does not
// project, hydrate media, or persist.
func collectContextSnapshot(ctx context.Context, config *Config, state *conversationState, history []messages.ChatMessage) (contextSnapshot, error) {
	const trendLimit = 32
	snapshot := contextSnapshot{storedMessages: len(history), cache: "unknown"}
	var cache turnCacheUsage
	compacted := false
	for _, msg := range history {
		cache.add(msg)
		snapshot.usage.parent.addMessage(msg)
		snapshot.storedTokens += sessions.EstimateTokens(msg)
		if c, ok := msg.Compaction(); ok {
			if c.Summary != "" {
				snapshot.summaries++
			} else {
				snapshot.clears++
			}
			compacted = true
		}
		if input := msg.GetInputTokens(); msg.Role == messages.MessageRoleAssistant && input > 0 {
			if len(snapshot.trend) == trendLimit {
				copy(snapshot.trend, snapshot.trend[1:])
				snapshot.trend = snapshot.trend[:trendLimit-1]
			}
			snapshot.trend = append(snapshot.trend, contextTrendPoint{tokens: input, compacted: compacted})
			compacted = false
		}
	}
	if field, ok := turnCacheField(cache); ok {
		snapshot.cache = field.raw
		snapshot.cacheFraction = float64(cache.read) / float64(cache.input)
		snapshot.cacheKnown = true
	}
	if state.swarm != nil {
		coordination, err := state.swarm.State(ctx)
		if err != nil {
			snapshot.usage.err = err
			snapshot.usage.subagents.input.missing = true
			snapshot.usage.subagents.output.missing = true
		} else {
			snapshot.usage.addExecutions(coordination)
		}
	}
	view := llm.RequestView(history, state.viewTools())
	var err error
	if config == nil || config.SchemaPath == "" {
		view, _, err = composeSessionContracts(ctx, state, &state.settings, view)
		if err != nil {
			return contextSnapshot{}, err
		}
	}
	req := llm.CompletionRequest{Messages: view, Skills: state.skillCatalog}
	view = llm.WithModelContext(req.ResolvedMessages(), state.settings.Model)
	view, err = llm.WithSandboxContext(view, state.toolRegistry)
	if err != nil {
		return contextSnapshot{}, err
	}
	counts, tokens := map[string]int{}, map[string]int{}
	for _, msg := range view {
		counts[msg.Role]++
		tokens[msg.Role] += llm.EstimateMessageTokens(msg)
	}
	for _, role := range []string{messages.MessageRoleUser, messages.MessageRoleAssistant, messages.MessageRoleTool, messages.MessageRoleSystem} {
		snapshot.roles = append(snapshot.roles, contextRoleUsage{role: role, count: counts[role], tokens: tokens[role]})
	}
	return snapshot, nil
}

// details preserves the text inspector's request and transcript accounting.
func (s contextSnapshot) details() []string {
	details := []string{"requests carry:"}
	for _, usage := range s.roles {
		details = append(details, fmt.Sprintf("%-10s %d · ~%s tokens", usage.role, usage.count, humanizeTokens(usage.tokens)))
	}
	details = append(details,
		fmt.Sprintf("compactions: %d %s · %d %s", s.summaries, pluralWord(s.summaries, "summary", "summaries"), s.clears, pluralWord(s.clears, "clear", "clears")),
		fmt.Sprintf("transcript: %d %s · ~%s tokens stored", s.storedMessages, pluralWord(s.storedMessages, "msg", "msgs"), humanizeTokens(s.storedTokens)))
	details = append(details, "", "session cache: "+s.cache, "")
	return append(details, s.usage.details()...)
}

func contextStats(ctx context.Context, config *Config, state *conversationState, history []messages.ChatMessage) ([]string, error) {
	snapshot, err := collectContextSnapshot(ctx, config, state, history)
	if err != nil {
		return nil, err
	}
	return snapshot.details(), nil
}

// contextBudgetDetails is how a request is sized: the model's window, the
// input budget and the output limit, and whether a provider's rejection set
// the budget.
type contextBudgetDetails struct {
	window, input, response int
	learned                 bool
}

// details are the rows that say how the next request is sized, where
// compaction starts, and which model summarizes.
func (b *contextBudgetDetails) details(compactModel string) []string {
	if b == nil {
		return nil
	}
	var rows []string
	if b.window > 0 {
		rows = append(rows, "window: "+humanizeTokens(b.window))
	}
	if b.input > 0 {
		budget := humanizeTokens(b.input)
		if b.learned {
			budget += " (provider limit)"
		}
		rows = append(rows, "input budget: "+budget,
			fmt.Sprintf("compacts at: %s (%d%%)", humanizeTokens(llm.CompactionPoint(b.input)), llm.CompactionPoint(100)))
	} else {
		rows = append(rows, "input budget: unlimited", "compacts: on a provider rejection")
	}
	output := "provider default"
	if b.response > 0 {
		output = humanizeTokens(b.response)
	}
	model := "session model"
	if compactModel != "" {
		model = llm.ModelName(compactModel)
	}
	return append(rows, "output limit: "+output, "compaction model: "+model, "")
}

// requestBudget is how a request on a model with caps is sized, as the
// agent clamps it.
func (s *Settings) requestBudget(caps llm.ModelCapabilities) contextBudgetDetails {
	window := caps.ContextWindow()
	req := &llm.CompletionRequest{Model: s.Model, MaxTokens: s.MaxTokens, MaxContextTokens: s.contextLimit(window)}
	if prepared, _, err := llm.PrepareCapabilities(req, caps, false); err == nil {
		req = prepared
	}
	return contextBudgetDetails{window: window, input: req.MaxContextTokens, response: req.MaxTokens}
}

// sizedBudget is how a request was sized, and under which settings (see
// budgetKey).
type sizedBudget struct {
	key    string
	budget contextBudgetDetails
}

// budgetKey names the settings that decide how requests are sized.
func budgetKey(s *Settings) string {
	return fmt.Sprint(s.Model, "\x00", s.ModelHost, "\x00", s.AutoMaxContext, s.MaxHistoryTokens, "\x00", s.MaxTokens)
}

// recordBudget keeps how a request under settings was sized.
func (s *conversationState) recordBudget(settings *Settings, budget contextBudgetDetails) {
	if s == nil || settings == nil {
		return
	}
	s.sized.Store(&sizedBudget{key: budgetKey(settings), budget: budget})
}

// currentBudget is how the session's next request under settings is sized:
// as its last one was, which carries what a provider's rejection taught,
// when settings have not changed since; else from model metadata already
// cached. It makes no network request, so the UI may ask on its goroutine,
// and is nil when nothing is known.
func (s *conversationState) currentBudget(settings *Settings) *contextBudgetDetails {
	if s == nil || settings == nil {
		return nil
	}
	if sized := s.sized.Load(); sized != nil && sized.key == budgetKey(settings) {
		budget := sized.budget
		return &budget
	}
	if s.agent == nil || settings.Model == "" {
		return nil
	}
	target := modelMetadataTarget(settings.Model, settings.ModelHost, s.metadataBaseURL)
	info := s.agent.CachedModelInfo(target)
	if info == nil {
		return nil
	}
	budget := settings.requestBudget(info.EffectiveCapabilities(llm.RouteHost(target)))
	return &budget
}

// viewTools are the tools the session's requests offer, which decide how
// compaction markers leave history in them.
func (s *conversationState) viewTools() []tools.Tool {
	if registry := s.effectiveTools(); registry != nil {
		return registry.All()
	}
	return nil
}

// estimatedRequestSize estimates the messages a request over history
// carries, as an agent with tools sends them.
func estimatedRequestSize(history []messages.ChatMessage, tools []tools.Tool) int {
	size := 0
	for _, msg := range llm.RequestView(history, tools) {
		size += llm.EstimateMessageTokens(msg)
	}
	return size
}

// lastCountedSize is about the size of the conversation's next request in
// the provider's count: what the last reply's request came to, and the
// reply itself. ok is false unless the last reply reported a count and
// nothing a request would carry differently followed it: input, tool
// results, a compaction.
func lastCountedSize(history []messages.ChatMessage) (int, bool) {
	for i := len(history) - 1; i >= 0; i-- {
		msg := history[i]
		if _, compaction := msg.Compaction(); msg.Role == messages.MessageRoleInternal && !compaction {
			continue
		}
		if in := msg.GetInputTokens(); msg.Role == messages.MessageRoleAssistant && in > 0 {
			return in + msg.GetOutputTokens(), true
		}
		return 0, false
	}
	return 0, false
}

// contextTokenTotal is a sum of recorded request counts, not context occupancy.
// Missing reports leave a lower bound rather than turning unknown usage into zero.
type contextTokenTotal struct {
	tokens  int
	missing bool
}

func (t *contextTokenTotal) add(tokens int, reported bool) {
	if reported {
		t.tokens += tokens
	} else {
		t.missing = true
	}
}

func (t contextTokenTotal) plus(other contextTokenTotal) contextTokenTotal {
	return contextTokenTotal{tokens: t.tokens + other.tokens, missing: t.missing || other.missing}
}

func (t contextTokenTotal) text() string {
	if t.missing {
		if t.tokens == 0 {
			return "—"
		}
		return "≥" + humanizeTokens(t.tokens)
	}
	return humanizeTokens(t.tokens)
}

type contextTokenUsage struct {
	input, output contextTokenTotal
}

func (u *contextTokenUsage) addMessage(msg messages.ChatMessage) {
	if !msg.ReportsUsage() {
		return
	}
	_, inputReported := msg.Metadata[messages.MetadataKeyInputTokens]
	_, outputReported := msg.Metadata[messages.MetadataKeyOutputTokens]
	u.input.add(msg.GetInputTokens(), inputReported)
	u.output.add(msg.GetOutputTokens(), outputReported)
}

func (u contextTokenUsage) plus(other contextTokenUsage) contextTokenUsage {
	return contextTokenUsage{input: u.input.plus(other.input), output: u.output.plus(other.output)}
}

type contextSessionUsage struct {
	parent, subagents contextTokenUsage
	agents            []contextAgentUsage
	err               error
}

// These display projections own their slices and retain only primitive values,
// never member, execution, or usage pointers from the coordination snapshot.
type contextAgentUsage struct {
	id, label string
	usage     contextTokenUsage
}

func contextUsageFromExecution(usage swarm.Usage) contextTokenUsage {
	var total contextTokenUsage
	if usage.Samples == 0 && usage.InputTokens == nil && usage.OutputTokens == nil {
		return total // No recorded responses yet, not a missing provider report.
	}
	if usage.InputTokens != nil {
		total.input.add(*usage.InputTokens, true)
	} else {
		total.input.missing = true
	}
	if usage.OutputTokens != nil {
		total.output.add(*usage.OutputTokens, true)
	} else {
		total.output.missing = true
	}
	return total
}

// Every execution belongs to this root, including workflow agents. Sum all of
// them, not each member's latest execution or the visible roster: follow-ups get
// new executions, resumes accumulate on the existing one, and workspace release
// preserves the records. Result receipts and child transcripts are not added again.
func (u *contextSessionUsage) addExecutions(state *swarm.State) {
	totals := make(map[string]contextTokenUsage)
	for _, execution := range state.Executions {
		totals[execution.Member] = totals[execution.Member].plus(contextUsageFromExecution(execution.Usage))
	}
	// Only the final member order matters; execution sums are order-independent.
	for _, id := range swarmRecordIDs(totals) {
		label := ""
		if member := state.Members[id]; member != nil {
			label = strings.Join(strings.Fields(style.SanitizeImageText(swarmMemberLabel(state, member))), " ")
		}
		if label == "" {
			label = strings.Join(strings.Fields(style.SanitizeImageText(id)), " ")
		}
		usage := totals[id]
		u.agents = append(u.agents, contextAgentUsage{id: id, label: label, usage: usage})
		u.subagents = u.subagents.plus(usage)
	}
}

// contextUsageWidth is the session usage table as plain text reports it: a
// label and two columns of counts.
const contextUsageWidth = 43

// contextUsageRow is one row of that table, width columns wide: the label,
// then the two counts at the right of the halves of what is left, so the
// table fills a window however wide it is.
func contextUsageRow(label, input, output string, width int) string {
	const labelWidth = 13
	room := max(contextUsageWidth, width) - labelWidth
	return fmt.Sprintf("%-*s%*s%*s", labelWidth, label, room/2, input, room-room/2, output)
}

func (u contextSessionUsage) details() []string { return u.detailsAt(contextUsageWidth) }

// detailsAt is the table's rows, and the notes under it, for a reader width
// columns wide.
func (u contextSessionUsage) detailsAt(width int) []string {
	total := u.parent.plus(u.subagents)
	rows := []string{contextUsageRow("Session usage", "↑ input", "↓ output", width)}
	for _, entry := range []struct {
		label string
		usage contextTokenUsage
	}{{"Parent", u.parent}, {"Subagents", u.subagents}, {"Total", total}} {
		rows = append(rows, contextUsageRow(entry.label, entry.usage.input.text(), entry.usage.output.text(), width))
	}
	if total.input.missing || total.output.missing {
		rows = append(rows, "≥ partial · — not reported")
	}
	if u.err != nil {
		rows = append(rows, "Subagent usage unavailable: "+u.err.Error())
	}
	return rows
}
