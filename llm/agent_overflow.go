package llm

import "fmt"

// contextLimit is what a provider's rejection showed a route's requests must
// keep within: an input budget and an output reserve, 0 for none.
type contextLimit struct{ budget, output int }

// routeOf is the route req goes to, whose limits a rejection shows.
func routeOf(req *CompletionRequest) ModelTarget {
	route := targetForRequest(req)
	route.APIKey = ""
	return route
}

// limit is what the agent has learned route's requests must keep within.
func (a *Agent) limit(route ModelTarget) contextLimit {
	a.limitsMu.Lock()
	defer a.limitsMu.Unlock()
	return a.limits[route]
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
	a := r.agent
	a.limitsMu.Lock()
	defer a.limitsMu.Unlock()
	route := routeOf(req)
	known := a.limits[route]
	if known.budget == 0 || learned.budget < known.budget {
		known.budget = learned.budget
	}
	if learned.output > 0 && (known.output == 0 || learned.output < known.output) {
		known.output = learned.output
	}
	if a.limits == nil {
		a.limits = map[ModelTarget]contextLimit{}
	}
	a.limits[route] = known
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
