package main

import (
	"context"
	"errors"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/sandboxprofile"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/skills"
	"github.com/alexschlessinger/pollytool/swarm"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
	"github.com/urfave/cli/v3"
)

type conversationState struct {
	// planReview is the revision last shown by this frontend. It is never
	// restored from history or session storage.
	planReview string
	// resumeExecution is set only for a session reopened in draft mode. The
	// frontend restores its normal tools at an explicit plan transition,
	// with no active turns or workers. A failed restore leaves readers only.
	resumeExecution func(context.Context) error
	// planWork includes detached turns and background write-capable launches
	// until their goroutines actually return (not merely until UI cancellation).
	planWork         atomic.Int32
	workspaceChanges *workspaceChangeState
	swarm            *swarm.Runtime
	sessionStore     sessions.SessionStore
	storage          sessionStorage
	session          sessions.Session
	// settings are this session's own: resolved from its stored metadata
	// when it was opened, changed by /set, and read by every turn on it.
	settings        appconfig.Settings
	metadataBaseURL string
	agent           *llm.Agent
	agentBuiltins   []string // private builtin selection retained for swarm defaults
	// sized is how the session's last request was sized, as the agent
	// reported it, for the settings it was sized under (see currentBudget).
	sized           atomic.Pointer[sizedBudget]
	artifactStore   artifacts.Store
	toolRegistry    *tools.ToolRegistry
	skillCatalog    *skills.Catalog
	skillRuntime    *tools.SkillRuntime
	skillSources    []string
	sandboxWarnings *broadWritablePathWarner
	// sandboxProbe is the deferred check that the sandbox backend can start a
	// command. It runs concurrently with the rest of the open so a session
	// appears without waiting on the spawn; every turn waits on it before its
	// first request (see executeTurnWithUserMessage), and an open consults it
	// when a tool that spawns while loading fails, so the sandbox diagnosis
	// wins over the raw load error.
	sandboxProbe *sandboxProbe
	// sandboxProfile is the workspace's sandbox profile as this session
	// applies it; nil under --nosandbox.
	sandboxProfile *sandboxprofile.State
	// sandboxInit is the session's /sandbox-init once the user first runs it:
	// the sandbox setup tools it added and whether its run is live. Only the
	// command sets it.
	sandboxInit *sandboxInit
	// instructionWarnings is the last set of repository-instruction warnings
	// shown, so a persistent problem is reported once rather than every turn.
	instructionWarnings []string
	// displayContract is composed into the request's system message each turn;
	// it is capability-specific and never persisted (see contracts.go).
	displayContract string
	// outputCapabilities is resolved once per process run so the model-facing
	// contract and the concrete line renderer cannot disagree.
	outputCapabilities turnui.OutputCapabilities // memberUI, when set, takes the approvals of swarm members that run
	// outside a turn (launched by a command, or woken by peer mail): the
	// managed REPL binds the screen of the tab holding this session. turnUI
	// is the running turn's UI, the fallback for hosts without a screen.
	uiMu     sync.Mutex
	memberUI turnui.TurnUI
	turnUI   turnui.TurnUI
	turnAgg  *turnfmt.Aggregate
	// spend totals this session's cost since this process opened it,
	// including its swarm members' model calls.
	spend turnfmt.SessionSpend
	// remote is set for a session of a control backend: its turns run there
	// (backend_turn.go), and agent, swarm and the sandbox are left unset.
	remote remoteSessionHandle
}

// sessionContext also supports display-only states that do not own a session.
func (s *conversationState) sessionContext() context.Context {
	if s == nil || s.session == nil {
		return context.Background()
	}
	return s.session.Context()
}

func terminalSessionError(err error) bool {
	return errors.Is(err, sessions.ErrSessionLeaseLost) || errors.Is(err, sessions.ErrStoreClosed)
}

var _ appconfig.SettingSession = (*conversationState)(nil)

func (s *conversationState) settingSession() appconfig.SettingSession {
	if s == nil {
		return nil
	}
	return s
}

func (s *conversationState) IsRemoteSession() bool {
	return s != nil && s.remote != nil
}

func (s *conversationState) CachedModelInfo(target llm.ModelTarget) *llm.ModelInfo {
	if s == nil || s.agent == nil {
		return nil
	}
	return s.agent.CachedModelInfo(target)
}

func (s *conversationState) MissingAPIKey(model, baseURL string) (string, bool) {
	if s == nil || s.agent == nil {
		return "", false
	}
	return s.agent.MissingAPIKey(model, baseURL)
}

func (s *conversationState) LoginRequired(model string) bool {
	if s == nil || s.agent == nil {
		return false
	}
	return s.agent.LoginRequired(model)
}

func (s *conversationState) SetCompactionModel(model string) {
	if s != nil && s.agent != nil {
		s.agent.SetCompactionModel(model)
	}
}

func (s *conversationState) SetToolTimeout(d time.Duration) {
	if s != nil && s.agent != nil {
		s.agent.SetToolTimeout(d)
	}
}

func (s *conversationState) setMemberUI(ui turnui.TurnUI) {
	s.uiMu.Lock()
	defer s.uiMu.Unlock()
	s.memberUI = ui
}

func (s *conversationState) setTurnUI(ui turnui.TurnUI) {
	s.uiMu.Lock()
	defer s.uiMu.Unlock()
	s.turnUI = ui
}

func (s *conversationState) setTurnAggregate(agg *turnfmt.Aggregate) {
	s.uiMu.Lock()
	defer s.uiMu.Unlock()
	s.turnAgg = agg
}

func (s *conversationState) hostTurnAggregate() *turnfmt.Aggregate {
	s.uiMu.Lock()
	defer s.uiMu.Unlock()
	return s.turnAgg
}

// hostTurnUI is the UI a swarm member without a parent turn reports to, or
// nil when nothing on this host can take an approval right now.
func (s *conversationState) hostTurnUI() turnui.TurnUI {
	s.uiMu.Lock()
	defer s.uiMu.Unlock()
	if s.memberUI != nil {
		return s.memberUI
	}
	return s.turnUI
}

// sessionOpener lets the managed REPL open sessions while it runs. prepare
// resolves the target session's stored settings against the launch settings
// and may reset that session's history when --system differs, reporting that
// through notify; it runs on the UI goroutine. open builds the runtime from
// those settings, as a generated session when auto is set, and may run off
// the UI goroutine. newName picks an unused generated session name.
type sessionOpener struct {
	prepare func(ctx context.Context, name string, notify func(string)) (string, appconfig.Settings, error)
	open    func(ctx context.Context, name string, settings appconfig.Settings, auto bool) (*conversationState, error)
	newName func(ctx context.Context) (string, error)
}

// effectiveTools includes the agent's private built-ins for display and
// request projection. Persistence and tool loading use toolRegistry instead.
func (s *conversationState) effectiveTools() *tools.ToolRegistry {
	if s.agent != nil {
		return s.agent.ToolRegistry()
	}
	return s.toolRegistry
}

func (s *conversationState) Close() error {
	var errs []error
	if s.workspaceChanges != nil {
		s.workspaceChanges.stopStartup()
	}
	if s.swarm != nil {
		if err := s.swarm.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.agent != nil {
		if err := s.agent.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.toolRegistry != nil {
		if err := s.toolRegistry.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.workspaceChanges != nil {
		errs = append(errs, s.workspaceChanges.close())
	}
	if err := s.sandboxProfile.Close(); err != nil {
		errs = append(errs, err)
	}
	if s.remote != nil {
		if err := s.remote.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.session != nil {
		if err := s.session.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// updateMetadata runs one read-modify-write cycle on the session's metadata.
// GetMetadata never returns a nil value without an error, so mutate always
// receives a usable object.
func updateMetadata(ctx context.Context, session sessions.Session, mutate func(*sessions.Metadata)) error {
	md, err := session.GetMetadata(ctx)
	if err != nil {
		return err
	}
	mutate(md)
	return session.SetMetadata(ctx, md)
}

// closeAfterError releases a resource acquired before cause occurred, joining
// a failed close (labelled what) onto cause so neither failure is lost.
func closeAfterError(c io.Closer, what string, cause error) error {
	if c == nil {
		return cause
	}
	if err := c.Close(); err != nil {
		return errors.Join(cause, fmt.Errorf("close %s: %w", what, err))
	}
	return cause
}

// changedInstructionWarnings returns the repository-instruction warnings to
// show this turn. The files are read again every turn, so a warning repeats
// only once the set changes.
func (s *conversationState) changedInstructionWarnings(warnings []string) []string {
	if slices.Equal(warnings, s.instructionWarnings) {
		return nil
	}
	s.instructionWarnings = warnings
	return warnings
}

// drainSandboxWarnings and sandboxWarningNotify are safe on a nil state and
// on a state without a warner (Drain and Notify take a nil receiver).
func (s *conversationState) drainSandboxWarnings() []string {
	if s == nil {
		return nil
	}
	return s.sandboxWarnings.Drain()
}

func (s *conversationState) sandboxWarningNotify() <-chan struct{} {
	if s == nil {
		return nil
	}
	return s.sandboxWarnings.Notify()
}

// conversationOpener builds conversation runtimes for one process from the
// launch config, provider client, session store, and parsed command that
// every open reads. A nil llmClient constructs one from the environment.
type conversationOpener struct {
	config       *appconfig.Config
	llmClient    *llm.MultiPass
	sessionStore sessions.SessionStore
	cmd          *cli.Command
	// displayContract and outputCapabilities describe the run's fixed output
	// surface (see contracts.go); every opened state carries them.
	displayContract    string
	outputCapabilities turnui.OutputCapabilities // backend, when set, opens every session on a control backend.
	backend            conversationBackend
	// followRunning has a backend session whose turn runs elsewhere opened
	// to follow that turn live (the managed REPL); without it such a
	// session's prompt is refused as busy.
	followRunning bool
}

// openNew sets up everything a conversation needs: the session, its tool
// registry and skill runtime, and the agent, with preparation notices going
// to stderr. Session metadata is staged on one object and written once, so
// a failure part-way through persists nothing. On error every acquired
// resource is released and nil is returned.
func (o *conversationOpener) openNew(ctx context.Context, contextID string, autoContext bool) (*conversationState, error) {
	contextID, settings, err := o.prepare(ctx, contextID, notifyStderr)
	if err != nil {
		return nil, err
	}
	return o.open(ctx, contextID, settings, autoContext)
}

func notifyStderr(line string) {
	fmt.Fprintln(os.Stderr, line)
}

// open is the second half of openNew: it acquires contextID and builds its
// runtime from the settings prepare resolved for it. It only reads config,
// so the managed REPL may run it off the UI goroutine while the visible
// session keeps serving input.
func (o *conversationOpener) open(ctx context.Context, contextID string, settings appconfig.Settings, autoContext bool) (_ *conversationState, retErr error) {
	if o.backend != nil {
		sess, remote, err := o.backend.Open(ctx, contextID, settings, autoContext, o.followRunning)
		if err != nil {
			return nil, err
		}
		return &conversationState{
			sessionStore:       o.backend.Store(),
			session:            sess,
			settings:           settings,
			metadataBaseURL:    o.config.BaseURL,
			artifactStore:      sess.ArtifactStore(),
			sandboxWarnings:    newBroadWritablePathWarner(),
			displayContract:    o.displayContract,
			outputCapabilities: o.outputCapabilities,
			toolRegistry:       tools.NewToolRegistry(nil),
			remote:             remote,
		}, nil
	}
	config, llmClient, sessionStore := o.config, o.llmClient, o.sessionStore
	if settings.ModelHost != "" && !strings.HasPrefix(settings.Model, "openrouter/") {
		return nil, fmt.Errorf("modelhost is supported only for OpenRouter")
	}
	if llmClient == nil {
		llmClient = appconfig.NewLLMRouter()
	}

	if cache, ok := sessionStore.(llm.ModelMetadataCache); ok {
		llmClient.SetModelMetadataCache(cache)
	}
	// Warm the model's metadata while the rest of the open runs, after the
	// cache is attached so a cached entry is read rather than refetched. The
	// first turn's context-window lookup joins this fetch, which the metadata
	// service bounds, instead of starting its own.
	prefetch := modelMetadataTarget(settings.Model, settings.ModelHost, config.BaseURL)
	go func() { _, _ = llmClient.LookupModel(context.WithoutCancel(ctx), prefetch, false) }()
	if model := settings.CompactModel; model != "" && model != settings.Model {
		// The turn prices summaries at the compaction model's rates.
		summaries := modelMetadataTarget(model, "", config.BaseURL)
		go func() { _, _ = llmClient.LookupModel(context.WithoutCancel(ctx), summaries, false) }()
	}

	// Get or create the session early so persisted skill sources can be read.
	session, err := getOrCreateSession(ctx, sessionStore, contextID, needsFileStore(config, contextID), autoContext)
	if err != nil {
		return nil, err
	}
	defer func() {
		if retErr != nil {
			retErr = closeAfterError(session, "session", retErr)
		}
	}()
	metadata, err := session.GetMetadata(ctx)
	if err != nil {
		return nil, fmt.Errorf("read context metadata: %w", err)
	}
	if metadata.SwarmID != "" {
		return nil, fmt.Errorf("this swarm member is inspected through /sessions and resumed by its parent %q; independent execution would lose its worktree binding", metadata.Parent)
	}

	// Extra read-only directories merge rather than replace: the --add-dir
	// entries are validated strictly now (a bad one fails the open before the
	// session runs), the persisted ones leniently so a directory deleted
	// between sessions stays on the record, and the merged list is both
	// persisted by the updateContextInfo write below and granted to the
	// sandbox. There is deliberately no settingSpecs row: flagged rows
	// replace the stored value, while this feature must merge.
	extraReadDirs, err := resolveSessionExtraReadDirs(config, metadata)
	if err != nil {
		return nil, err
	}
	metadata.ExtraReadDirs = extraReadDirs

	storage, err := newSessionStorage(sessionStore)
	if err != nil {
		return nil, err
	}
	opened := &conversationState{
		sessionStore:       sessionStore,
		storage:            storage,
		session:            session,
		settings:           settings,
		metadataBaseURL:    config.BaseURL,
		artifactStore:      session.ArtifactStore(),
		sandboxWarnings:    newBroadWritablePathWarner(),
		displayContract:    o.displayContract,
		outputCapabilities: o.outputCapabilities,
	}
	plan, err := currentPlan(ctx, opened)
	if err != nil {
		return nil, err
	}
	draft := plan != nil && plan.Mode == sessions.PlanDraft
	if err := o.installToolRuntime(ctx, opened, llmClient, metadata, draft); err != nil {
		return nil, err
	}
	if draft {
		opened.resumeExecution = func(ctx context.Context) error {
			md, err := session.GetMetadata(ctx)
			if err != nil {
				return err
			}
			return o.installToolRuntime(ctx, opened, llmClient, md, false)
		}
	}
	return opened, nil
}

// resolveSessionExtraReadDirs merges the --add-dir entries into the session's
// persisted extra read-only directories. The flagged entries are validated
// strictly against the working directory; the persisted entries are
// re-canonicalized leniently, so a directory deleted between sessions stays
// on the record (the sandbox's own construction freeze keeps it unreadable
// until it is recreated and the session resumed again) while an entry that no
// longer canonicalizes at all — it now sits under the home directory, or
// masks a credential path — is dropped: it could never be granted again, and
// keeping it would make the session unopenable.
func resolveSessionExtraReadDirs(config *appconfig.Config, metadata *sessions.Metadata) ([]string, error) {
	flagged, err := resolveConfigAddDirs(config)
	if err != nil {
		return nil, err
	}
	existing := make([]string, 0, len(metadata.ExtraReadDirs))
	for _, path := range metadata.ExtraReadDirs {
		canonical, err := sandbox.CanonicalizeExtraReadDir(path)
		if err != nil {
			continue
		}
		existing = append(existing, canonical)
	}
	return sandbox.MergeExtraReadDirs(existing, flagged), nil
}

// prepare resolves the settings contextID will run with: the launch
// settings, with every stored value that no flag overrode restored from the
// session's metadata. When an explicit --system differs from the stored
// prompt the session's history is reset, reported through notify so the
// managed REPL can show it without writing to a terminal it owns. The
// returned name is the session's stored name when it exists.
func (o *conversationOpener) prepare(ctx context.Context, contextID string, notify func(string)) (string, appconfig.Settings, error) {
	config, sessionStore, cmd := o.config, o.sessionStore, o.cmd
	settings := config.Launch.Clone()
	if contextID == "" {
		return contextID, settings, nil
	}
	if o.backend != nil {
		return o.backend.Prepare(ctx, contextID, settings, cmd)
	}

	contextInfo, err := sessionStore.GetMetadata(ctx, contextID)
	if errors.Is(err, sessions.ErrSessionNotFound) {
		return contextID, settings, nil
	}
	if err != nil {
		return "", appconfig.Settings{}, fmt.Errorf("read context metadata: %w", err)
	}

	// Persisted settings are authoritative for an existing session. Zero
	// and empty values are intentional settings too, so copy every field
	// that was not explicitly overridden on this command line; environment
	// and configuration-file values are defaults for new sessions only.
	for _, spec := range appconfig.SettingSpecs {
		if spec.Flagged() && !spec.FlagSet(cmd) {
			spec.FromMeta(&settings, contextInfo)
		}
	}

	if appconfig.FlagGiven(cmd, "model") && !appconfig.FlagGiven(cmd, "modelhost") {
		settings.ModelHost = ""
	}
	if settings.ModelHost != "" && !strings.HasPrefix(settings.Model, "openrouter/") {
		return "", appconfig.Settings{}, fmt.Errorf("modelhost is supported only for OpenRouter")
	}
	if appconfig.FlagGiven(cmd, "system") && cmd.String("system") != contextInfo.SystemPrompt {
		notify("System prompt changed, resetting conversation...")
		// Store the explicitly changed prompt before Clear: Clear rebuilds
		// the system message from session metadata, including the meaningful
		// empty prompt case.
		if err := resetContextWithSystemPrompt(ctx, sessionStore, contextID, settings.SystemPrompt); err != nil {
			return "", appconfig.Settings{}, fmt.Errorf("failed to reset context: %w", err)
		}
	}
	return contextID, settings, nil
}

// applyFlagSettings copies only explicitly-set CLI flags onto md, so a plain
// --reset keeps stored settings instead of replacing them with defaults.
func applyFlagSettings(md *sessions.Metadata, settings *appconfig.Settings, cmd *cli.Command) {
	if appconfig.FlagGiven(cmd, "model") && !appconfig.FlagGiven(cmd, "modelhost") {
		md.ModelHost = ""
	}
	for _, spec := range appconfig.SettingSpecs {
		if spec.FlagSet(cmd) {
			spec.ToMeta(settings, md)
		}
	}
}

// updateContextInfo writes the resolved settings onto md, the metadata staged
// by conversationOpener.open, and persists it: every flagged row, since the
// resolved settings hold the stored value unless a flag overrode it (see
// conversationOpener.prepare), so the copy is a no-op for an untouched row and an
// override for a set flag. Name and LastUsed are storage-owned: SetMetadata
// overwrites both, so they are not written here.
func updateContextInfo(ctx context.Context, session sessions.Session, md *sessions.Metadata, settings *appconfig.Settings) error {
	for _, spec := range appconfig.SettingSpecs {
		if spec.Flagged() {
			spec.ToMeta(settings, md)
		}
	}
	return session.SetMetadata(ctx, md)
}

// createCompletionRequest builds an LLM completion request from the process
// config and the session's settings.
func createCompletionRequest(config *appconfig.Config, settings *appconfig.Settings, history []messages.ChatMessage, registry *tools.ToolRegistry, skillCatalog *skills.Catalog, schema *llm.Schema) *llm.CompletionRequest {
	// Parse thinking effort - already validated at config parsing time
	thinkingEffort, _ := llm.ParseThinkingEffort(settings.ThinkingEffort)

	return &llm.CompletionRequest{
		BaseURL:          config.BaseURL,
		Timeout:          config.Timeout,
		Deadline:         config.Deadline,
		RetryPolicy:      config.RetryPolicy,
		Temperature:      llm.Float32Ptr(float32(settings.Temperature)),
		Sampling:         settings.Sampling,
		Model:            settings.Model,
		ModelHost:        settings.ModelHost,
		MaxTokens:        settings.MaxTokens,
		MaxContextTokens: settings.MaxHistoryTokens,
		Messages:         history,
		Skills:           skillCatalog,
		Tools:            registry.All(),
		ResponseSchema:   schema,
		ThinkingEffort:   thinkingEffort,
		ServiceTier:      settings.ServiceTier,
	}
}

// generateSessionName picks a generated session name no session in store
// uses.
func generateSessionName(ctx context.Context, store sessions.SessionStore) (string, error) {
	name, err := generateContextName(func(name string) (bool, error) {
		return store.Exists(ctx, name)
	})
	if err != nil {
		return "", fmt.Errorf("failed to generate context name: %w", err)
	}
	return name, nil
}
