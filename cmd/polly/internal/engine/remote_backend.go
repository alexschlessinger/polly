package engine

import (
	"context"
	"errors"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/control"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/urfave/cli/v3"
)

// conversationBackend is the remote execution backend a conversationOpener
// delegates session preparation and opening to.
type ConversationBackend interface {
	Store() sessions.SessionStore
	Close() error
	Prepare(ctx context.Context, contextID string, settings appconfig.Settings, cmd *cli.Command) (string, appconfig.Settings, error)
	Open(ctx context.Context, contextID string, settings appconfig.Settings, auto, followRunning bool) (sessions.Session, RemoteSessionHandle, error)
}

// remoteTurnBudget is the per-session context-budget cache that a remote turn
// reads and updates from provider usage reports.
type RemoteTurnBudget interface {
	CurrentBudget(settings *appconfig.Settings) *turnfmt.BudgetDetails
	RecordBudget(settings *appconfig.Settings, budget turnfmt.BudgetDetails)
}

// remoteTurnRequest carries everything a remote session needs to run one turn
// without depending on conversationState.
type RemoteTurnRequest struct {
	Config        *appconfig.Config
	Settings      appconfig.Settings
	SessionInfo   appconfig.SettingSession
	Budget        RemoteTurnBudget
	ArtifactStore artifacts.Store
	UserMsg       messages.ChatMessage
	Schema        *llm.Schema
	TurnUI        turnui.TurnUI
}

// remoteFollowRequest carries everything a remote session needs to follow a
// turn that was already running when the session opened.
type RemoteFollowRequest struct {
	Config        *appconfig.Config
	Settings      appconfig.Settings
	Budget        RemoteTurnBudget
	ArtifactStore artifacts.Store
	TurnUI        turnui.TurnUI
}

// remoteSessionHandle is the remote-session surface held on conversationState
// when a session's turns run in a control backend.
type RemoteSessionHandle interface {
	Close() error
	SessionID() control.ID
	Pending() bool
	MastheadLine() string
	PendingAttachPrompt() (messages.ChatMessage, bool)
	RunTurn(ctx context.Context, req RemoteTurnRequest) (int, error)
	FollowTurn(ctx context.Context, req RemoteFollowRequest) error
	ChildRows(ctx context.Context, since uint64, ended []control.ID) (control.Rows, []control.Row, error)
	StopChild(ctx context.Context, childID control.ID) error
}

// runRemoteTurn runs one turn of state's remote session, binding turnUI on
// state for the duration of the turn.
func RunRemoteTurn(ctx context.Context, config *appconfig.Config, state *ConversationState, userMsg messages.ChatMessage, schema *llm.Schema, turnUI turnui.TurnUI) (int, error) {
	if state == nil || state.Remote == nil {
		return 1, errors.New("no remote session is attached")
	}
	if turnUI == nil {
		turnUI = turnui.Noop{}
	}
	state.SetTurnUI(turnUI)
	defer state.SetTurnUI(nil)
	return state.Remote.RunTurn(ctx, RemoteTurnRequest{
		Config:        config,
		Settings:      state.Settings.Clone(),
		SessionInfo:   state.SettingSession(),
		Budget:        state,
		ArtifactStore: state.ArtifactStore,
		UserMsg:       userMsg,
		Schema:        schema,
		TurnUI:        turnUI,
	})
}

// followRemoteTurn follows the remote session's turn that was already running
// when state opened, binding turnUI on state for the duration of the follow.
func FollowRemoteTurn(ctx context.Context, config *appconfig.Config, state *ConversationState, turnUI turnui.TurnUI) error {
	if state == nil || state.Remote == nil {
		return errors.New("no remote session is attached")
	}
	if turnUI == nil {
		turnUI = turnui.Noop{}
	}
	state.SetTurnUI(turnUI)
	defer state.SetTurnUI(nil)
	return state.Remote.FollowTurn(ctx, RemoteFollowRequest{
		Config:        config,
		Settings:      state.Settings.Clone(),
		Budget:        state,
		ArtifactStore: state.ArtifactStore,
		TurnUI:        turnUI,
	})
}

// mastheadPosture is the line the masthead says where tools run: the
// sandbox's posture, or, for a backend's session, the backend.
func MastheadPosture(config *appconfig.Config, state *ConversationState) string {
	if state != nil && state.Remote != nil {
		return state.Remote.MastheadLine()
	}
	return CurrentSandboxPosture(config, state).SummaryLine(false)
}
