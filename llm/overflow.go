package llm

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// ContextOverflowError is a provider's refusal of a request too long for the
// model's context window, with what the provider said about the request.
// A zero count is one the provider did not state.
type ContextOverflowError struct {
	// Window is the context window the provider enforces.
	Window int
	// Input is the request's input tokens as the provider counted them.
	Input int
	// Output is the output tokens the provider counted against the window.
	Output int
	Err    error
}

func (e *ContextOverflowError) Error() string {
	if e.Err == nil {
		return "request exceeds the model's context window"
	}
	return e.Err.Error()
}
func (e *ContextOverflowError) Unwrap() error { return e.Err }

// overflowSigns are how providers word a context overflow: OpenAI's code
// (which OpenRouter reuses as its error_type), and the messages of OpenAI,
// OpenRouter, DeepSeek, vLLM, Anthropic, Bedrock, Gemini, xAI, Mistral,
// llama.cpp, Ollama and LM Studio (which names the window in the phrase:
// "exceeds the 64256-token context window").
var overflowSigns = regexp.MustCompile(`(?i)context_length_exceeded|maximum context length|prompt is too long|input is too long|exceeds the (?:[\d,]+-token )?context window|exceeds the maximum number of tokens|maximum prompt length is|exceed_context_size_error|exceeds the available context size|exceeded max context length|exceed context limit`)

// rateLimitSigns veto an overflow: a per-minute token limit is not a window.
var rateLimitSigns = regexp.MustCompile(`(?i)rate.?limit|tokens per min|\bTPM\b|quota`)

var (
	overflowWindow = []*regexp.Regexp{
		regexp.MustCompile(`(?i)maximum context length is (\d[\d,]*)`),
		regexp.MustCompile(`(?i)tokens > (\d[\d,]*) maximum`),
		regexp.MustCompile(`(?i)maximum number of tokens allowed \(?(\d[\d,]*)`),
		regexp.MustCompile(`(?i)maximum prompt length is (\d[\d,]*)`),
		regexp.MustCompile(`(?i)(\d[\d,]*) maximum context length`),
		regexp.MustCompile(`"n_ctx"\s*:\s*(\d[\d,]*)`),
		regexp.MustCompile(`(?i)context limit: [\d,]+ \+ [\d,]+ > (\d[\d,]*)`),
		regexp.MustCompile(`(?i)(\d[\d,]*)-token context window`),
	}
	overflowInput = []*regexp.Regexp{
		regexp.MustCompile(`(?i)prompt is too long: (\d[\d,]*) tokens`),
		regexp.MustCompile(`(?i)(\d[\d,]*) in the messages`),
		regexp.MustCompile(`(?i)your messages resulted in (\d[\d,]*) tokens`),
		regexp.MustCompile(`(?i)prompt contains (\d[\d,]*)(?: input)? tokens`),
		regexp.MustCompile(`(?i)input token count \((\d[\d,]*)\)`),
		regexp.MustCompile(`(?i)request contains (\d[\d,]*) tokens`),
		regexp.MustCompile(`"n_prompt_tokens"\s*:\s*(\d[\d,]*)`),
		regexp.MustCompile(`(?i)context limit: (\d[\d,]*) \+`),
		regexp.MustCompile(`(?i)too long: (\d[\d,]*) tokens`),
	}
	overflowOutput = []*regexp.Regexp{
		regexp.MustCompile(`(?i)(\d[\d,]*) (?:in the output|in the completion)`),
		regexp.MustCompile(`(?i)requested (\d[\d,]*) output tokens`),
		regexp.MustCompile(`(?i)context limit: [\d,]+ \+ (\d[\d,]*) >`),
	}
	// overflowRequested is a total of input and output, as OpenRouter states
	// it: "(A of text input, B of tool input, C in the output)".
	overflowRequested = regexp.MustCompile(`(?i)you requested (?:about )?(\d[\d,]*) tokens`)
)

// contextOverflow reports whether err is a provider's refusal of a request
// too long for the context window, and what the provider said about it.
func contextOverflow(err error) (*ContextOverflowError, bool) {
	if err == nil {
		return nil, false
	}
	if typed, ok := errors.AsType[*ContextOverflowError](err); ok {
		return typed, true
	}
	text := err.Error()
	if !overflowSigns.MatchString(text) || rateLimitSigns.MatchString(text) {
		return nil, false
	}
	overflow := &ContextOverflowError{
		Err:    err,
		Window: firstCount(text, overflowWindow),
		Input:  firstCount(text, overflowInput),
		Output: firstCount(text, overflowOutput),
	}
	if overflow.Input == 0 {
		if requested := firstCount(text, []*regexp.Regexp{overflowRequested}); requested > overflow.Output {
			overflow.Input = requested - overflow.Output
		}
	}
	return overflow, true
}

// firstCount is the first count patterns find in text, read whether or not
// its digits are grouped with commas.
func firstCount(text string, patterns []*regexp.Regexp) int {
	for _, pattern := range patterns {
		if match := pattern.FindStringSubmatch(text); match != nil {
			if n, err := strconv.Atoi(strings.ReplaceAll(match[1], ",", "")); err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

// contextLimit is what a provider's rejection showed a route's requests must
// keep within: an input budget and an output reserve, 0 for none.
type contextLimit struct{ budget, output int }

// routeOf is the route req goes to, whose limits a rejection shows.
func routeOf(req *CompletionRequest) ModelTarget {
	route := targetForRequest(req)
	route.APIKey = ""
	return route
}

// routeLimits stores learned context limits per route across turns and agents.
type routeLimits struct {
	mu     sync.Mutex
	limits map[ModelTarget]contextLimit
}

func (l *routeLimits) get(route ModelTarget) contextLimit {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.limits[route]
}

func (l *routeLimits) merge(route ModelTarget, learned contextLimit) contextLimit {
	l.mu.Lock()
	defer l.mu.Unlock()
	known := l.limits[route]
	if known.budget == 0 || learned.budget < known.budget {
		known.budget = learned.budget
	}
	if learned.output > 0 && (known.output == 0 || learned.output < known.output) {
		known.output = learned.output
	}
	if l.limits == nil {
		l.limits = map[ModelTarget]contextLimit{}
	}
	l.limits[route] = known
	return known
}

func (a *Agent) routeLimitStore() *routeLimits {
	if r := a.router(); r != nil {
		if s := r.routeLimits(); s != nil {
			return s
		}
	}
	if a.sharedLimits != nil {
		return a.sharedLimits
	}
	return &a.limits
}

// limit is what the agent has learned route's requests must keep within.
func (a *Agent) limit(route ModelTarget) contextLimit {
	return a.routeLimitStore().get(route)
}

// learnOverflow keeps what a provider's rejection of req showed, for every
// later request to req's route: requests must keep within the window it
// stated, less the room their reply keeps (see ContextReserve), or, when it
// stated none, within three quarters of what it counted; an output reserve
// larger than that room is cut to it. The request sent again in
// req's place comes to at least what it counted. It returns the output
// reserve the request goes again with when cutting it is answer enough, the
// input having fit, else 0: the conversation must compact.
func (r *agentRun) learnOverflow(overflow *ContextOverflowError, req *CompletionRequest) int {
	r.rejected = max(r.lastProjection.CountedTokens, overflow.Input)
	r.rejectedEstimate, r.rejectedAt = r.lastProjection.RequestEstimatedTokens, len(r.msgs)
	learned := contextLimit{budget: r.rejected * 3 / 4}
	if window := overflow.Window; window > 0 {
		reserve := req.MaxTokens
		if overflow.Output > 0 {
			reserve = overflow.Output
		}
		var output int
		if learned.budget, output = windowFit(routeOf(req).Provider, window, reserve); output < reserve {
			learned.output = output
		}
	}
	known := r.agent.routeLimitStore().merge(routeOf(req), learned)
	if learned.output > 0 && r.rejected <= known.budget {
		return known.output
	}
	return 0
}

// overflowNote tells the caller how a rejection is being answered: by
// sending the request again with its output reserve cut to output, or, with
// output 0, by compacting the conversation.
func overflowNote(overflow *ContextOverflowError, output int) string {
	note := "The provider rejected the request as too long for the context window"
	switch {
	case overflow.Input > 0 && overflow.Window > 0:
		note = fmt.Sprintf("The provider counted %d tokens against a %d-token context window and rejected the request", overflow.Input, overflow.Window)
	case overflow.Window > 0:
		note = fmt.Sprintf("The provider rejected the request as too long for its %d-token context window", overflow.Window)
	}
	if output > 0 {
		return fmt.Sprintf("%s; sending it again with output limited to %d tokens", note, output)
	}
	return note + "; compacting the conversation"
}

// overBudget reports a request of size tokens that compaction cannot bring
// within budget.
func (r *agentRun) overBudget(size, budget int) error {
	err := &ContextLimitError{EstimatedTokens: size, Limit: budget}
	r.onError(err)
	return err
}
