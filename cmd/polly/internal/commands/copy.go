package commands

import (
	"encoding/base64"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/host"
	"io"
	"os"
	"strings"

	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
)

func replCopyCommand(ctx *ReplCommandContext, args []string) ReplCommandResult {
	if len(args) != 1 {
		return ReplCommandResult{Err: ctx.replyLine("usage: /copy")}
	}
	if ctx == nil || ctx.CopyResponse == nil {
		return ReplCommandResult{Err: ctx.replyLine("clipboard copying requires a terminal")}
	}
	if err := ctx.CopyResponse(); err != nil {
		return ReplCommandResult{Err: ctx.replyLine("copy failed: " + err.Error())}
	}
	return ReplCommandResult{Err: ctx.replyLine("copied last response to clipboard")}
}

// lastCompletedResponse uses durable answers, not rendered transcript rows or
// streaming buffers. GetContent excludes reasoning and phase-tagged commentary
// while preserving the answer's original Markdown and whitespace.
func LastCompletedResponse(history []messages.ChatMessage) (string, error) {
	for i := len(history) - 1; i >= 0; i-- {
		msg := history[i]
		if msg.Role != messages.MessageRoleAssistant || len(msg.ToolCalls) > 0 || msg.IsError() {
			continue
		}
		switch msg.StopReason {
		case "", messages.StopReasonEndTurn, messages.StopReasonMaxTokens:
			// Empty stop reasons are supported for older saved responses.
		default:
			continue
		}
		if text := msg.GetContent(); strings.TrimSpace(text) != "" {
			return text, nil
		}
	}
	return "", fmt.Errorf("no completed response to copy")
}

func copyWriterResponse(ctx *ReplCommandContext, w io.Writer) error {
	file, ok := w.(*os.File)
	if !ok || !host.TerminalFD(int(file.Fd())) || strings.EqualFold(os.Getenv("TERM"), "dumb") {
		return fmt.Errorf("clipboard copying requires a terminal with OSC 52 support")
	}
	if ctx.State == nil || ctx.State.Session == nil {
		return fmt.Errorf("no active session")
	}
	history, err := sessions.HistorySnapshot(ctx.operationContext(), ctx.State.Session)
	if err != nil {
		return fmt.Errorf("read conversation: %w", err)
	}
	text, err := LastCompletedResponse(history)
	if err != nil {
		return err
	}
	return WriteClipboardText(w, text)
}

// writeClipboardText is the line frontend's equivalent of tcell.SetClipboard.
// The caller must ensure w is a terminal; redirected output gets no escapes.
func WriteClipboardText(w io.Writer, text string) error {
	_, err := fmt.Fprintf(w, "\x1b]52;c;%s\x1b\\", base64.StdEncoding.EncodeToString([]byte(text)))
	return err
}
