package sessions

import (
	"context"
	"slices"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/messages"
)

// StoreMode selects only the SQLite database location. Memory and disk stores
// otherwise share the same schema and behavior.
type StoreMode uint8

const (
	ModeMemory StoreMode = iota + 1
	ModeDisk
)

// StoreConfig configures a unified SQLite session store.
type StoreConfig struct {
	Mode            StoreMode
	Path            string
	DefaultMetadata *Metadata
	AutoSessionTTL  time.Duration
	// NamedSessionTTL, when set, is the idle expiry of every named session
	// that was not given a TTL of its own (through its metadata), read each
	// time expiry is checked: on Acquire, in lease-free views and in the
	// sweep. It replaces the stored default for those sessions, so a host
	// can change the expiry of every stored conversation at once, without
	// opening them; zero or less means they never expire. A session's own
	// Metadata.TTL still reports what is stored. It must be safe to call
	// from any goroutine and must not call back into the store.
	NamedSessionTTL func() time.Duration
	// CleanupInterval sets how often the background sweep deletes expired
	// sessions; zero keeps the one-hour default. The sweep only bounds how
	// long expired rows linger unobserved — Acquire retires an expired,
	// unleased session immediately regardless of this interval.
	CleanupInterval time.Duration
}

// AcquireOptions describe a newly created session. They never alter the
// retention class or parent of an existing session.
type AcquireOptions struct {
	Auto bool
	// ExpectedID, when set, requires the identity returned by ReadView. It
	// refuses a deleted/reused name atomically and implies ExistingOnly.
	ExpectedID string
	// ExistingOnly refuses a missing or expired session instead of creating it.
	ExistingOnly bool
	// Parent names the session whose agent spawns this one. The link is by
	// id, so Metadata.Parent follows the parent's renames; ErrSessionNotFound
	// when no session has the name.
	Parent string
	// Member, for Create alone, makes the new session a member of the
	// family its Parent roots, in the transaction that creates it: the
	// family keeps the session until the parent is removed, as
	// CoordinationState.Members has it keep one that exists. The parent
	// must be the family's root and open in the store that creates the
	// member.
	Member bool

	// SwarmRoot lets a linked conversation coordinate its own members
	// without changing its parent in the session tree. This also opts in
	// an existing conversation and persists across later opens. A member
	// cannot become a root.
	SwarmRoot bool

	// create and configure are Create's: the session must not exist, and
	// starts as configure leaves the default metadata.
	create    bool
	configure func(*Metadata)
}

// SessionSummary combines persisted metadata with lightweight transcript
// aggregates suitable for session pickers. MessageCount is the number of
// durable messages currently stored for the session. InUse reports a live,
// unexpired lease on the session, whether this process or another one holds
// it; a picker can mark or refuse such sessions instead of waiting on Acquire.
// A lease the store itself would hand to the next Acquire does not count.
type SessionSummary struct {
	// ID is the stable ViewTarget identity, independent of the session name.
	ID string
	// ParentID is the linked parent's stable identity; empty after deletion.
	ParentID     string
	Metadata     *Metadata
	MessageCount int
	InUse        bool
}

// Session is an exclusively leased, stored conversation. Context is
// canceled if the lease is lost, the session is closed, or its store closes.
type Session interface {
	Context() context.Context

	GetHistory(context.Context) ([]messages.ChatMessage, error)
	AddMessage(context.Context, messages.ChatMessage) error
	AddMessages(context.Context, []messages.ChatMessage) error
	// Clear removes the transcript and artifacts while preserving metadata.
	Clear(context.Context) error
	// Reset atomically replaces metadata and clears the transcript and artifacts.
	Reset(context.Context, *Metadata) error
	Close() error

	GetName(context.Context) (string, error)
	Rename(context.Context, string) error
	GetMetadata(context.Context) (*Metadata, error)
	SetMetadata(context.Context, *Metadata) error
	CacheSessionID(context.Context) (string, error)
	ArtifactStore() artifacts.Store
}

// HistorySnapshotSession is an optional Session capability that returns a
// read-only snapshot of the session's decoded history without deep-cloning
// immutable messages. Callers must not mutate the returned slice or any nested
// slices, maps, or pointers within its elements.
type HistorySnapshotSession interface {
	HistorySnapshot(context.Context) ([]messages.ChatMessage, error)
}

// HistorySnapshot returns a read-only history snapshot when session supports
// HistorySnapshotSession, falling back to GetHistory otherwise.
func HistorySnapshot(ctx context.Context, session Session) ([]messages.ChatMessage, error) {
	if snap, ok := session.(HistorySnapshotSession); ok {
		return snap.HistorySnapshot(ctx)
	}
	return session.GetHistory(ctx)
}

// ReportStatus says how a child agent's delegated run ended; see
// Metadata.SpawnOutcome.
type ReportStatus string

const (
	ReportFinished ReportStatus = "finished"
	ReportCanceled ReportStatus = "canceled"
	ReportFailed   ReportStatus = "failed"
	ReportPaused   ReportStatus = "paused"
)

// SessionStore manages named conversations. Implementations preserve stable
// identities across rename and reopen; optional capabilities such as
// CoordinationSession and ViewStore describe additional supported operations.
type SessionStore interface {
	Acquire(context.Context, string, AcquireOptions) (Session, error)
	Delete(context.Context, string) error
	List(context.Context) ([]string, error)
	Exists(context.Context, string) (bool, error)
	// GetMetadata reads one session's metadata by name without opening it.
	// ErrSessionNotFound when no session has that name.
	GetMetadata(context.Context, string) (*Metadata, error)
	GetAllMetadata(context.Context) (map[string]*Metadata, error)
	ListSummaries(context.Context) ([]SessionSummary, error)
	GetLast(context.Context) (string, error)
	Expire(context.Context) error
	Close() error
}

// WorkspaceBaseline references a complete baseline owned by this session.
type WorkspaceBaseline struct {
	Root string        `json:"root"`
	Tree string        `json:"tree"`
	Pack artifacts.Ref `json:"pack"`
}

// Metadata stores session metadata and persisted runtime settings. Name,
// Created, LastUsed, and TTL are canonicalized from indexed session columns.
type Metadata struct {
	ChangeBaseline   *WorkspaceBaseline `json:"changeBaseline,omitempty"`
	WorkspaceChanges *artifacts.Ref     `json:"workspaceChanges,omitempty"`
	// Transcript identifies the execution that atomically checkpointed this
	// conversation. Only UpdateCoordination writes it; ordinary settings writes
	// preserve it, and replacing the conversation clears it.
	Transcript *TranscriptIdentity `json:"transcript,omitempty"`

	// SwarmID and ExecutionContext bind managed members to their parent's
	// runtime. A UI may inspect them lease-free; execution resumes via parent.
	SwarmID          string        `json:"swarmID,omitempty"`
	ExecutionContext string        `json:"executionContext,omitempty"`
	Name             string        `json:"name"`
	Title            string        `json:"title,omitempty"`
	TitleSource      TitleSource   `json:"titleSource,omitempty"`
	Created          time.Time     `json:"created"`
	LastUsed         time.Time     `json:"lastUsed"`
	Description      string        `json:"description,omitempty"`
	TTL              time.Duration `json:"ttl,omitempty"`
	// Parent names the session whose agent spawned this one as a subagent,
	// as that session is called now; empty for a session a person started.
	// Canonical from the store's parent link (see AcquireOptions.Parent):
	// SetMetadata and Reset ignore it. A session whose parent was deleted
	// keeps the last name it knew.
	Parent string `json:"parent,omitempty"`
	// SpawnCallID identifies the parent's spawn_agent call. SpawnOutcome
	// records only the initial delegated run; later child turns leave it alone.
	// Once set, SetMetadata and Reset preserve these fields.
	SpawnCallID  string       `json:"spawnCallID,omitempty"`
	SpawnOutcome ReportStatus `json:"spawnOutcome,omitempty"`

	ChatGPTAccount   string                    `json:"chatgptAccount,omitempty"`
	ModelHost        string                    `json:"modelHost,omitempty"`
	Model            string                    `json:"model,omitempty"`
	Temperature      float64                   `json:"temperature,omitempty"`
	TopP             float64                   `json:"topP,omitempty"`
	TopK             int                       `json:"topK,omitempty"`
	MinP             float64                   `json:"minP,omitempty"`
	PresencePenalty  float64                   `json:"presencePenalty,omitempty"`
	MaxTokens        int                       `json:"maxTokens,omitempty"`
	MaxHistoryTokens int                       `json:"maxHistoryTokens,omitempty"`
	AutoMaxContext   bool                      `json:"autoMaxContext,omitempty"`
	CompactModel     string                    `json:"compactModel,omitempty"`
	ThinkingEffort   string                    `json:"thinkingEffort,omitempty"`
	Fast             bool                      `json:"fast,omitempty"`        // legacy representation for priority
	ServiceTier      string                    `json:"serviceTier,omitempty"` // named tier; takes precedence over Fast
	SystemPrompt     string                    `json:"systemPrompt,omitempty"`
	ActiveTools      []messages.ToolLoaderInfo `json:"activeTools,omitempty"`
	ActiveSkills     []string                  `json:"activeSkills,omitempty"`
	MaxIterations    int                       `json:"maxIterations,omitempty"`
	ToolTimeout      time.Duration             `json:"toolTimeout,omitempty"`
	SkillDirs        []string                  `json:"skillDirs,omitempty"`
	SkillSources     []string                  `json:"skillSources,omitempty"`
	// ExtraReadDirs lists the canonical absolute real paths of extra
	// read-only directories added with --add-dir / the /add-dir REPL
	// command. The session record is the source of truth: paths are
	// resolved and validated at add time, restored on resume, and kept by
	// SetMetadata, Clear, and Reset (their call sites pass read-modify-write
	// metadata back).
	ExtraReadDirs []string `json:"extraReadDirs,omitempty"`
}

// cloneMetadata copies a Metadata, including every field a shallow struct
// copy would alias.
func cloneMetadata(metadata *Metadata) *Metadata {
	if metadata == nil {
		return nil
	}
	out := *metadata
	if metadata.Transcript != nil {
		out.Transcript = new(*metadata.Transcript)
	}
	out.ActiveTools = slices.Clone(metadata.ActiveTools)
	out.ActiveSkills = slices.Clone(metadata.ActiveSkills)
	out.SkillDirs = slices.Clone(metadata.SkillDirs)
	out.SkillSources = slices.Clone(metadata.SkillSources)
	out.ExtraReadDirs = slices.Clone(metadata.ExtraReadDirs)
	if metadata.ChangeBaseline != nil {
		out.ChangeBaseline = new(*metadata.ChangeBaseline)
	}
	if metadata.WorkspaceChanges != nil {
		out.WorkspaceChanges = new(*metadata.WorkspaceChanges)
	}
	return &out
}

// EstimateTokens returns the token count of a single message as it would be
// replayed to a provider, using the shared heuristics defined in the messages
// package: 1 token ≈ 4 characters of prose, 3 bytes per token of dense JSON
// tool arguments, and a flat per-image cost.
// Provider-reported counts are deliberately not used: input_tokens is
// cumulative (the entire request prompt), and output_tokens includes
// reasoning tokens that are not replayed from history, so both misstate the
// message's retained size.
func EstimateTokens(msg messages.ChatMessage) int {
	count := messages.EstimateMessageTokens(msg)
	// Unlike a request's estimate, stored artifacts count here: the session
	// keeps their bytes even though a request carries their receipts.
	for _, part := range msg.Parts {
		if part.Artifact == nil {
			continue
		}
		switch part.Artifact.Kind {
		case artifacts.KindImage:
			count += messages.EstimatedImageTokens
		case artifacts.KindText:
			// A text artifact replaces a tool result's externalized
			// content. On any other role it only references stored
			// content that is counted where it lives, so it adds nothing
			// here.
			if msg.Role == messages.MessageRoleTool {
				count += int(part.Artifact.Bytes / 4)
			}
		}
	}
	return count
}
