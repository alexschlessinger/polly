package main

import (
	"context"
	"errors"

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
type conversationBackend interface {
	Store() sessions.SessionStore
	Close() error
	Prepare(ctx context.Context, contextID string, settings Settings, cmd *cli.Command) (string, Settings, error)
	Open(ctx context.Context, contextID string, settings Settings, auto, followRunning bool) (sessions.Session, remoteSessionHandle, error)
}

// remoteTurnBudget is the per-session context-budget cache that a remote turn
// reads and updates from provider usage reports.
type remoteTurnBudget interface {
	currentBudget(settings *Settings) *turnfmt.BudgetDetails
	recordBudget(settings *Settings, budget turnfmt.BudgetDetails)
}

// remoteTurnRequest carries everything a remote session needs to run one turn
// without depending on conversationState.
type remoteTurnRequest struct {
	Config        *Config
	Settings      Settings
	SessionInfo   settingSession
	Budget        remoteTurnBudget
	ArtifactStore artifacts.Store
	UserMsg       messages.ChatMessage
	Schema        *llm.Schema
	TurnUI        TurnUI
}

// remoteFollowRequest carries everything a remote session needs to follow a
// turn that was already running when the session opened.
type remoteFollowRequest struct {
	Config        *Config
	Settings      Settings
	Budget        remoteTurnBudget
	ArtifactStore artifacts.Store
	TurnUI        TurnUI
}

// remoteSessionHandle is the remote-session surface held on conversationState
// when a session's turns run in a control backend.
type remoteSessionHandle interface {
	Close() error
	SessionID() control.ID
	Pending() bool
	MastheadLine() string
	PendingAttachPrompt() (messages.ChatMessage, bool)
	RunTurn(ctx context.Context, req remoteTurnRequest) (int, error)
	FollowTurn(ctx context.Context, req remoteFollowRequest) error
	ChildRows(ctx context.Context, since uint64, ended []control.ID) (control.Rows, []control.Row, error)
	StopChild(ctx context.Context, childID control.ID) error
}

// runRemoteTurn runs one turn of state's remote session, binding turnUI on
// state for the duration of the turn.
func runRemoteTurn(ctx context.Context, config *Config, state *conversationState, userMsg messages.ChatMessage, schema *llm.Schema, turnUI TurnUI) (int, error) {
	if state == nil || state.remote == nil {
		return 1, errors.New("no remote session is attached")
	}
	if turnUI == nil {
		turnUI = noopTurnUI{}
	}
	state.setTurnUI(turnUI)
	defer state.setTurnUI(nil)
	return state.remote.RunTurn(ctx, remoteTurnRequest{
		Config:        config,
		Settings:      state.settings.clone(),
		SessionInfo:   state.settingSession(),
		Budget:        state,
		ArtifactStore: state.artifactStore,
		UserMsg:       userMsg,
		Schema:        schema,
		TurnUI:        turnUI,
	})
}

// followRemoteTurn follows the remote session's turn that was already running
// when state opened, binding turnUI on state for the duration of the follow.
func followRemoteTurn(ctx context.Context, config *Config, state *conversationState, turnUI TurnUI) error {
	if state == nil || state.remote == nil {
		return errors.New("no remote session is attached")
	}
	if turnUI == nil {
		turnUI = noopTurnUI{}
	}
	state.setTurnUI(turnUI)
	defer state.setTurnUI(nil)
	return state.remote.FollowTurn(ctx, remoteFollowRequest{
		Config:        config,
		Settings:      state.settings.clone(),
		Budget:        state,
		ArtifactStore: state.artifactStore,
		TurnUI:        turnUI,
	})
}

// mastheadPosture is the line the masthead says where tools run: the
// sandbox's posture, or, for a backend's session, the backend.
func mastheadPosture(config *Config, state *conversationState) string {
	if state != nil && state.remote != nil {
		return state.remote.MastheadLine()
	}
	return currentSandboxPosture(config, state).summaryLine(false)
}
