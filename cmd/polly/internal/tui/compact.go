package tui

func replCompactCommand(ctx *ReplCommandContext, args []string) replCommandResult {
	if len(args) != 1 {
		return replCommandResult{err: ctx.replyLine("usage: /compact")}
	}
	if ctx == nil || ctx.state == nil || ctx.state.Session == nil || ctx.state.Agent == nil {
		return replCommandResult{err: ctx.replyLine("compaction unavailable: no active session")}
	}
	if ctx.CompactConversation == nil {
		return replCommandResult{err: ctx.replyLine("compaction unavailable here")}
	}
	if err := ctx.CompactConversation(); err != nil {
		return replCommandResult{err: ctx.replyLine("compaction failed: " + err.Error())}
	}
	return replCommandResult{}
}

func (r *managedREPL) submitCompactTurnLocked() error {
	return r.submitManagedTurnLocked(managedTurnInput{displayText: "/compact", compact: true})
}
