package commands

func replCompactCommand(ctx *ReplCommandContext, args []string) ReplCommandResult {
	if len(args) != 1 {
		return ReplCommandResult{Err: ctx.replyLine("usage: /compact")}
	}
	if ctx == nil || ctx.State == nil || ctx.State.Session == nil || ctx.State.Agent == nil {
		return ReplCommandResult{Err: ctx.replyLine("compaction unavailable: no active session")}
	}
	if ctx.CompactConversation == nil {
		return ReplCommandResult{Err: ctx.replyLine("compaction unavailable here")}
	}
	if err := ctx.CompactConversation(); err != nil {
		return ReplCommandResult{Err: ctx.replyLine("compaction failed: " + err.Error())}
	}
	return ReplCommandResult{}
}
