package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/tools"
)

const SessionTitleToolName = "set_session_title"

const SessionTitleContract = "Once the conversation’s overall purpose is clear, call set_session_title with a short, descriptive title. Keep it through investigation, implementation, and verification. Change it only when the overall objective materially changes. Preserve user-assigned titles. Do not delay useful work or announce routine title changes."

func RegisterSessionTitleTool(state *ConversationState) {
	md, err := state.Session.GetMetadata(state.Session.Context())
	if err != nil || md.Parent != "" {
		return
	}
	setter, ok := state.Session.(sessions.TitleSession)
	if !ok {
		return
	}
	state.ToolRegistry.Register(&tools.Func{
		Name:       SessionTitleToolName,
		ParentOnly: true,
		Desc:       "Set this conversation's descriptive title without changing its resume handle or expiry. User-assigned titles are protected. Use a short natural-language title, at most 80 characters.",
		Params:     schema.Params{"title": schema.S("The descriptive title for this conversation.")},
		Required:   []string{"title"},
		Strict:     true,
		Run: func(ctx context.Context, args tools.Args) (string, error) {
			title, _ := args["title"].(string)
			saved, err := setter.SetTitle(ctx, title, sessions.TitleSourceAgent)
			if err != nil {
				code := "SESSION_TITLE_FAILED"
				switch {
				case errors.Is(err, sessions.ErrInvalidTitle):
					code = "INVALID_TITLE"
				case errors.Is(err, sessions.ErrTitleProtected):
					return "", tools.NewToolError("This title is user-assigned. Use F2 or /title to change it manually.", "TITLE_PROTECTED")
				}
				return "", tools.NewToolError(err.Error(), code)
			}
			if ui, ok := ParentTurnUIFrom(ctx).(interface{ SessionTitleChanged(sessions.Session) }); ok {
				ui.SessionTitleChanged(state.Session)
			}
			out, _ := json.Marshal(struct {
				Title string `json:"title"`
			}{saved})
			return string(out), nil
		},
	})
	state.ToolRegistry.MarkAlwaysAllowed(SessionTitleToolName)
}

func sessionTitleGuidanceEnabled(state *ConversationState) bool {
	if state == nil {
		return false
	}
	if _, ok := state.Session.(sessions.TitleSession); !ok {
		return false
	}
	if state.ToolRegistry == nil {
		return false
	}
	_, _, allowed := state.ToolRegistry.GetIfAllowed(SessionTitleToolName)
	return allowed
}

func formatSessionTitleGuidance(md *sessions.Metadata) string {
	// JSON keeps user-supplied title text visibly delimited as state, not policy.
	data, _ := json.Marshal(struct {
		Title  string               `json:"title"`
		Source sessions.TitleSource `json:"source"`
	}{md.Title, md.TitleSource})
	return SessionTitleContract + "\nCurrent session title (data): " + string(data)
}

func SessionTitleGuidance(ctx context.Context, state *ConversationState) (string, error) {
	if !sessionTitleGuidanceEnabled(state) {
		return "", nil
	}
	md, err := state.Session.GetMetadata(ctx)
	if err != nil {
		return "", fmt.Errorf("read session title: %w", err)
	}
	return formatSessionTitleGuidance(md), nil
}
