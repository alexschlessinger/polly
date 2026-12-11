package commands

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
)

// sandboxTryCommand runs /sandbox try. With a command it runs a trial of it
// and a review of what the sandbox denied it, in the managed TUI's dialog or
// as text; without one, it offers the session's recent failed bash
// commands.
func sandboxTryCommand(ctx *ReplCommandContext) []string {
	if _, why := sandboxProfileFor(ctx); why != "" {
		return []string{why}
	}
	command := commandArgument(ctx.line, 2)
	if command == "" {
		commands, err := engine.RecentFailedCommands(ctx.operationContext(), ctx.State)
		if err != nil {
			return []string{"sandbox try: " + err.Error()}
		}
		if len(commands) == 0 {
			return []string{"usage: /sandbox try <command>; this session has no failed bash command to offer"}
		}
		if ctx.Managed != nil {
			ctx.Managed.OpenSandboxTryPicker(commands)
			return nil
		}
		if command = pickSandboxTryLine(ctx, commands); command == "" {
			return nil
		}
	}
	try, err := engine.NewSandboxTry(ctx.State, command)
	if err != nil {
		return []string{"sandbox try: " + err.Error()}
	}
	if ctx.Managed != nil {
		ctx.Managed.OpenSandboxTry(try)
		return nil
	}
	return ReviewSandboxTryLines(ctx, try)
}

// commandArgument is what follows the first n fields of a command line, as
// typed.
func commandArgument(line string, n int) string {
	rest := strings.TrimSpace(line)
	for range n {
		i := strings.IndexFunc(rest, unicode.IsSpace)
		if i < 0 {
			return ""
		}
		rest = strings.TrimSpace(rest[i:])
	}
	return rest
}

// pickSandboxTryLine lists the failed commands and, where it can ask, reads
// which to try; "" means none.
func pickSandboxTryLine(ctx *ReplCommandContext, commands []string) string {
	lines := []string{"recent failed bash commands:"}
	for i, command := range commands {
		lines = append(lines, fmt.Sprintf("  %d. %s", i+1, engine.CommandLine(command)))
	}
	if ctx.ReadInput == nil {
		_ = ctx.replyLines(append(lines, "try one with /sandbox try <command>"))
		return ""
	}
	if err := ctx.replyLines(lines); err != nil {
		return ""
	}
	answer, err := ctx.ReadInput("try which (a number; Enter for none)? ")
	if err != nil {
		return ""
	}
	n, err := strconv.Atoi(strings.TrimSpace(answer))
	if err != nil || n < 1 || n > len(commands) {
		return ""
	}
	return commands[n-1]
}

// reviewSandboxTryLines runs /sandbox try as text: a trial, its review
// printed, then the user's answers until they allow or cancel. Where nothing
// can be asked it prints the review and allows nothing.
func ReviewSandboxTryLines(ctx *ReplCommandContext, try *engine.SandboxTry) []string {
	return engine.ReviewSandboxTryLines(engine.SandboxTryTextIO{
		Ctx:              ctx.operationContext(),
		ReplyLine:        ctx.replyLine,
		ReadInput:        ctx.ReadInput,
		OnSandboxChanged: ctx.notifySandboxChanged,
	}, try)
}
