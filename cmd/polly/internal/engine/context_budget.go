package engine

import (
	"context"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/swarm"
	"github.com/alexschlessinger/pollytool/tools"
)

const contextWindowDiscoveryTimeout = 5 * time.Second

// contextWindowFor asks the model metadata service for the model's context
// window each turn; freshness and identity belong to that service, and legacy
// session ContextWindows are not consulted. 0 means unknown.
func (s *ConversationState) ContextWindowFor(ctx context.Context, model string) int {
	info, host, ok := s.ModelInfoFor(ctx, model, s.Settings.ModelHost)
	if !ok {
		return 0
	}
	return info.EffectiveCapabilities(host).ContextWindow()
}

// modelInfoFor looks up the model's catalog entry for a route, with the host
// its capabilities and prices are read for.
func (s *ConversationState) ModelInfoFor(ctx context.Context, model, modelHost string) (llm.ModelInfo, string, bool) {
	if s.Agent == nil {
		return llm.ModelInfo{}, "", false
	}
	bounded, cancel := context.WithTimeout(ctx, contextWindowDiscoveryTimeout)
	defer cancel()
	target := modelMetadataTarget(model, modelHost, s.MetadataBaseURL)
	cat, _ := s.Agent.LookupModel(bounded, target, false)
	if len(cat.Models) == 0 {
		return llm.ModelInfo{}, "", false
	}
	return cat.Models[0], llm.RouteHost(target), true
}

// modelMetadataTarget is the lookup a turn makes for model's context window.
// A prefetch must build the same target, or it warms a different cache entry.
func modelMetadataTarget(model, host, baseURL string) llm.ModelTarget {
	provider, name, _ := strings.Cut(model, "/")
	return llm.ModelTarget{Provider: provider, Model: name, Host: host, BaseURL: ModelMetadataBaseURL(provider, baseURL)}
}

// The global base URL configures compatible endpoints, not native provider APIs.
func ModelMetadataBaseURL(provider, baseURL string) string {
	if provider == "anthropic" || provider == "gemini" {
		return ""
	}
	return baseURL
}

// contextSnapshot describes the request view beside the stored transcript.
// Role tokens are estimates; trend tokens are provider-reported input counts.
type ContextSnapshot struct {
	Roles                                           []ContextRoleUsage
	Summaries, Clears, StoredMessages, StoredTokens int
	Cache                                           string
	CacheFraction                                   float64
	CacheKnown                                      bool
	Trend                                           []ContextTrendPoint
	Usage                                           ContextSessionUsage
}

type ContextRoleUsage struct {
	Role          string
	Count, Tokens int
}

// contextTrendPoint is one reported assistant request, in chronological order.
// Tokens are absolute input counts, never percentages of the current model's
// budget. Compacted marks the first reported request after any compaction.
type ContextTrendPoint struct {
	Tokens    int
	Compacted bool
}

// collectContextSnapshot uses history as the agent sends it, compaction markers
// applied, with the same generated system guidance as a request. It does not
// project, hydrate media, or persist.
func CollectContextSnapshot(ctx context.Context, config *appconfig.Config, state *ConversationState, history []messages.ChatMessage) (ContextSnapshot, error) {
	const trendLimit = 32
	snapshot := ContextSnapshot{StoredMessages: len(history), Cache: "unknown"}
	var cache turnfmt.CacheUsage
	compacted := false
	for _, msg := range history {
		cache.Add(msg)
		snapshot.Usage.Parent.AddMessage(msg)
		snapshot.StoredTokens += sessions.EstimateTokens(msg)
		if c, ok := msg.Compaction(); ok {
			if c.Summary != "" {
				snapshot.Summaries++
			} else {
				snapshot.Clears++
			}
			compacted = true
		}
		if input := msg.GetInputTokens(); msg.Role == messages.MessageRoleAssistant && input > 0 {
			if len(snapshot.Trend) == trendLimit {
				copy(snapshot.Trend, snapshot.Trend[1:])
				snapshot.Trend = snapshot.Trend[:trendLimit-1]
			}
			snapshot.Trend = append(snapshot.Trend, ContextTrendPoint{Tokens: input, Compacted: compacted})
			compacted = false
		}
	}
	if field, ok := turnfmt.CacheField(cache); ok {
		snapshot.Cache = field.Raw
		snapshot.CacheFraction = float64(cache.Read) / float64(cache.Input)
		snapshot.CacheKnown = true
	}
	if state.Swarm != nil {
		coordination, err := state.Swarm.State(ctx)
		if err != nil {
			snapshot.Usage.Err = err
			snapshot.Usage.Subagents.Input.Missing = true
			snapshot.Usage.Subagents.Output.Missing = true
		} else {
			snapshot.Usage.AddExecutions(coordination)
		}
	}
	view := llm.RequestView(history, state.ViewTools())
	var err error
	if config == nil || config.SchemaPath == "" {
		view, _, err = composeSessionContractsOwned(ctx, state, &state.Settings, view, true)
		if err != nil {
			return ContextSnapshot{}, err
		}
	}
	req := llm.CompletionRequest{Messages: view, Skills: state.SkillCatalog}
	view = llm.WithModelContext(req.ResolvedMessages(), state.Settings.Model)
	view, err = llm.WithSandboxContext(view, state.ToolRegistry)
	if err != nil {
		return ContextSnapshot{}, err
	}
	counts, tokens := map[string]int{}, map[string]int{}
	for _, msg := range view {
		counts[msg.Role]++
		tokens[msg.Role] += llm.EstimateMessageTokens(msg)
	}
	for _, role := range []string{messages.MessageRoleUser, messages.MessageRoleAssistant, messages.MessageRoleTool, messages.MessageRoleSystem} {
		snapshot.Roles = append(snapshot.Roles, ContextRoleUsage{Role: role, Count: counts[role], Tokens: tokens[role]})
	}
	return snapshot, nil
}

// details preserves the text inspector's request and transcript accounting.
func (s ContextSnapshot) Details() []string {
	details := []string{"requests carry:"}
	for _, usage := range s.Roles {
		details = append(details, fmt.Sprintf("%-10s %d · ~%s tokens", usage.Role, usage.Count, turnfmt.HumanizeTokens(usage.Tokens)))
	}
	details = append(details,
		fmt.Sprintf("compactions: %d %s · %d %s", s.Summaries, turnui.PluralWord(s.Summaries, "summary", "summaries"), s.Clears, turnui.PluralWord(s.Clears, "clear", "clears")),
		fmt.Sprintf("transcript: %d %s · ~%s tokens stored", s.StoredMessages, turnui.PluralWord(s.StoredMessages, "msg", "msgs"), turnfmt.HumanizeTokens(s.StoredTokens)))
	details = append(details, "", "session cache: "+s.Cache, "")
	return append(details, s.Usage.Details()...)
}

func ContextStats(ctx context.Context, config *appconfig.Config, state *ConversationState, history []messages.ChatMessage) ([]string, error) {
	snapshot, err := CollectContextSnapshot(ctx, config, state, history)
	if err != nil {
		return nil, err
	}
	return snapshot.Details(), nil
}

// sizedBudget is how a request was sized, and under which settings (see
// budgetKey).
type sizedBudget struct {
	key    string
	budget turnfmt.BudgetDetails
}

// budgetKey names the settings that decide how requests are sized.
func budgetKey(s *appconfig.Settings) string {
	return fmt.Sprint(s.Model, "\x00", s.ModelHost, "\x00", s.AutoMaxContext, s.MaxHistoryTokens, "\x00", s.MaxTokens)
}

// recordBudget keeps how a request under settings was sized.
func (s *ConversationState) RecordBudget(settings *appconfig.Settings, budget turnfmt.BudgetDetails) {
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
func (s *ConversationState) CurrentBudget(settings *appconfig.Settings) *turnfmt.BudgetDetails {
	if s == nil || settings == nil {
		return nil
	}
	if sized := s.sized.Load(); sized != nil && sized.key == budgetKey(settings) {
		budget := sized.budget
		return &budget
	}
	if s.Agent == nil || settings.Model == "" {
		return nil
	}
	target := modelMetadataTarget(settings.Model, settings.ModelHost, s.MetadataBaseURL)
	info := s.Agent.CachedModelInfo(target)
	if info == nil {
		return nil
	}
	budget := settings.RequestBudget(info.EffectiveCapabilities(llm.RouteHost(target)))
	return &budget
}

// viewTools are the tools the session's requests offer, which decide how
// compaction markers leave history in them.
func (s *ConversationState) ViewTools() []tools.Tool {
	if registry := s.EffectiveTools(); registry != nil {
		return registry.All()
	}
	return nil
}

// estimatedRequestSize estimates the messages a request over history
// carries, as an agent with tools sends them.
func EstimatedRequestSize(history []messages.ChatMessage, tools []tools.Tool) int {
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
func LastCountedSize(history []messages.ChatMessage) (int, bool) {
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
type ContextTokenTotal struct {
	Tokens  int
	Missing bool
}

func (t *ContextTokenTotal) add(tokens int, reported bool) {
	if reported {
		t.Tokens += tokens
	} else {
		t.Missing = true
	}
}

func (t ContextTokenTotal) Plus(other ContextTokenTotal) ContextTokenTotal {
	return ContextTokenTotal{Tokens: t.Tokens + other.Tokens, Missing: t.Missing || other.Missing}
}

func (t ContextTokenTotal) Text() string {
	if t.Missing {
		if t.Tokens == 0 {
			return "—"
		}
		return "≥" + turnfmt.HumanizeTokens(t.Tokens)
	}
	return turnfmt.HumanizeTokens(t.Tokens)
}

type ContextTokenUsage struct {
	Input, Output ContextTokenTotal
}

func (u *ContextTokenUsage) AddMessage(msg messages.ChatMessage) {
	if !msg.ReportsUsage() {
		return
	}
	_, inputReported := msg.Metadata[messages.MetadataKeyInputTokens]
	_, outputReported := msg.Metadata[messages.MetadataKeyOutputTokens]
	u.Input.add(msg.GetInputTokens(), inputReported)
	u.Output.add(msg.GetOutputTokens(), outputReported)
}

func (u ContextTokenUsage) Plus(other ContextTokenUsage) ContextTokenUsage {
	return ContextTokenUsage{Input: u.Input.Plus(other.Input), Output: u.Output.Plus(other.Output)}
}

type ContextSessionUsage struct {
	Parent, Subagents ContextTokenUsage
	Agents            []ContextAgentUsage
	Err               error
}

// These display projections own their slices and retain only primitive values,
// never member, execution, or usage pointers from the coordination snapshot.
type ContextAgentUsage struct {
	Id, Label string
	Usage     ContextTokenUsage
}

func contextUsageFromExecution(usage swarm.Usage) ContextTokenUsage {
	var total ContextTokenUsage
	if usage.Samples == 0 && usage.InputTokens == nil && usage.OutputTokens == nil {
		return total // No recorded responses yet, not a missing provider report.
	}
	if usage.InputTokens != nil {
		total.Input.add(*usage.InputTokens, true)
	} else {
		total.Input.Missing = true
	}
	if usage.OutputTokens != nil {
		total.Output.add(*usage.OutputTokens, true)
	} else {
		total.Output.Missing = true
	}
	return total
}

// Every execution belongs to this root, including workflow agents. Sum all of
// them, not each member's latest execution or the visible roster: follow-ups get
// new executions, resumes accumulate on the existing one, and workspace release
// preserves the records. Result receipts and child transcripts are not added again.
func (u *ContextSessionUsage) AddExecutions(state *swarm.State) {
	totals := make(map[string]ContextTokenUsage)
	for _, execution := range state.Executions {
		totals[execution.Member] = totals[execution.Member].Plus(contextUsageFromExecution(execution.Usage))
	}
	// Only the final member order matters; execution sums are order-independent.
	for _, id := range SwarmRecordIDs(totals) {
		label := ""
		if member := state.Members[id]; member != nil {
			label = strings.Join(strings.Fields(style.SanitizeImageText(SwarmMemberLabel(state, member))), " ")
		}
		if label == "" {
			label = strings.Join(strings.Fields(style.SanitizeImageText(id)), " ")
		}
		usage := totals[id]
		u.Agents = append(u.Agents, ContextAgentUsage{Id: id, Label: label, Usage: usage})
		u.Subagents = u.Subagents.Plus(usage)
	}
}

// contextUsageWidth is the session usage table as plain text reports it: a
// label and two columns of counts.
const ContextUsageWidth = 43

// contextUsageRow is one row of that table, width columns wide: the label,
// then the two counts at the right of the halves of what is left, so the
// table fills a window however wide it is.
func ContextUsageRow(label, input, output string, width int) string {
	const labelWidth = 13
	room := max(ContextUsageWidth, width) - labelWidth
	return fmt.Sprintf("%-*s%*s%*s", labelWidth, label, room/2, input, room-room/2, output)
}

func (u ContextSessionUsage) Details() []string { return u.DetailsAt(ContextUsageWidth) }

// detailsAt is the table's rows, and the notes under it, for a reader width
// columns wide.
func (u ContextSessionUsage) DetailsAt(width int) []string {
	total := u.Parent.Plus(u.Subagents)
	rows := []string{ContextUsageRow("Session usage", "↑ input", "↓ output", width)}
	for _, entry := range []struct {
		label string
		usage ContextTokenUsage
	}{{"Parent", u.Parent}, {"Subagents", u.Subagents}, {"Total", total}} {
		rows = append(rows, ContextUsageRow(entry.label, entry.usage.Input.Text(), entry.usage.Output.Text(), width))
	}
	if total.Input.Missing || total.Output.Missing {
		rows = append(rows, "≥ partial · — not reported")
	}
	if u.Err != nil {
		rows = append(rows, "Subagent usage unavailable: "+u.Err.Error())
	}
	return rows
}
