// Package state owns the durable coordination record types, format versioning,
// JSON codecs, copy-on-write edit delta tracking, state cache, and edit queue
// for package swarm. It depends only on data and storage packages — never on
// agent execution, LLM providers, tools, or runtime scheduling.
package state

import (
	"sync"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/workflow"
	"github.com/alexschlessinger/pollytool/worktree"
)

// MemberControl is the host's standing instruction for a member. It is the
// only member activity that persists; execution status carries the rest.
type MemberControl string

const (
	MemberControlEnabled MemberControl = ""
	MemberControlStopped MemberControl = "stopped"
)

type Run struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Starts int    `json:"starts"`
	Limit  int    `json:"limit"`
}

type Usage struct {
	Samples           int  `json:"samples,omitempty"`
	InputTokens       *int `json:"inputTokens"`
	OutputTokens      *int `json:"outputTokens"`
	CachedInputTokens *int `json:"cachedInputTokens"`
}

type Member struct {
	AgentName  string        `json:"agentName,omitempty"`
	ID         string        `json:"id"`
	Name       string        `json:"name"`
	Label      string        `json:"label"`
	Control    MemberControl `json:"control,omitempty"`
	Controller string        `json:"controller,omitempty"`
	Context    string        `json:"context,omitempty"`
	Tools      []string      `json:"tools"`
	ModelHost  string        `json:"modelHost,omitempty"`
	Model      string        `json:"model"`
	Task       string        `json:"task,omitempty"`
	Execution  string        `json:"execution,omitempty"`
	ReadOnly   bool          `json:"readOnly"`
	// SandboxPresets retains restrictive floors and requests after workspace release.
	SandboxPresets []string `json:"sandboxPresets,omitempty"`
	// Publications is the admission high-water mark. Older promoted
	// confirmations carry their own exact receipts (see pendingPublications).
	Publications PublicationMark `json:"publications,omitzero"`
}

// PublicationMark is a position in posting order, the order inbox uses:
// posting time, then ID. The zero mark precedes every publication.
type PublicationMark struct {
	Posted time.Time `json:"posted"`
	ID     string    `json:"id,omitempty"`
}

func (m PublicationMark) IsZero() bool { return m.Posted.IsZero() && m.ID == "" }

// PublicationMarkBefore reports whether p was posted after the mark.
func PublicationMarkBefore(m PublicationMark, p *Publication) bool {
	if m.Posted.Equal(p.Posted) {
		return m.ID < p.ID
	}
	return m.Posted.Before(p.Posted)
}

// TaskDelivery identifies the exact result durably returned to a parent or workflow.
type TaskDelivery struct {
	Via       string    `json:"via"`
	Ref       string    `json:"ref"`
	Revision  int       `json:"revision"`
	Execution string    `json:"execution"`
	Inline    bool      `json:"inline"`
	At        time.Time `json:"at"`
}

// TaskDeferral records an explicit decision to retain unresolved work without
// blocking the parent. It neither changes the outcome nor accepts a candidate.
type TaskDeferral struct {
	Workflow         string `json:"workflow"`
	Execution        string `json:"execution"`
	Owner            string `json:"owner"`
	Revision         int    `json:"revision"`
	Generation       int    `json:"generation"`
	AcceptedRevision int    `json:"acceptedRevision"`
	Status           string `json:"status"`
	Note             string `json:"note"`
}

type Task struct {
	FollowupCallID   string        `json:"followupCallID,omitempty"`
	Requirement      string        `json:"requirement,omitempty"`
	Delivery         *TaskDelivery `json:"delivery,omitempty"`
	Follows          string        `json:"follows,omitempty"`
	SourceRoot       string        `json:"sourceRoot,omitempty"`
	Deferral         *TaskDeferral `json:"deferral,omitempty"`
	StartingSnapshot string        `json:"startingSnapshot,omitempty"`
	Execution        string        `json:"execution,omitempty"`
	ID               string        `json:"id"`
	Run              string        `json:"run"`
	Description      string        `json:"description"`
	Criteria         string        `json:"criteria"`
	Dependencies     []string      `json:"dependencies"`
	Owner            string        `json:"owner,omitempty"`
	Status           string        `json:"status"`
	Revision         int           `json:"revision"`
	AcceptedRevision int           `json:"acceptedRevision,omitempty"`
	Result           any           `json:"result,omitempty"`
	// Outputs are the files the completing execution left in its output
	// directory, captured before its workspace could be released.
	Outputs  []artifacts.Ref `json:"outputs,omitempty"`
	Feedback string          `json:"feedback,omitempty"`
	Snapshot string          `json:"snapshot,omitempty"`
}

type Mail struct {
	// Start authorizes execution independently of message delivery. Ordinary
	// mail, including review feedback, never carries this authority.
	Start           bool      `json:"start,omitempty"`
	CallID          string    `json:"callID,omitempty"`
	ResumeExecution string    `json:"resumeExecution,omitempty"`
	StartError      string    `json:"startError,omitempty"`
	Task            string    `json:"task,omitempty"`
	Revision        int       `json:"revision,omitempty"`
	Execution       string    `json:"execution,omitempty"`
	Workflow        string    `json:"workflow,omitempty"`
	ReplyID         string    `json:"replyID,omitempty"`
	ID              string    `json:"id"`
	From            string    `json:"from"`
	To              string    `json:"to"`
	Kind            string    `json:"kind"`
	ReplyTo         string    `json:"replyTo,omitempty"`
	Text            string    `json:"text"`
	Delivered       bool      `json:"delivered"`
	Posted          time.Time `json:"posted"`
}

type Publication struct {
	ID     string `json:"id"`
	Author string `json:"author"`
	Run    string `json:"run"`
	// Kind is "" for a finding, read by the members of its run, or host for a
	// fact about this machine, read by the parent and later runs as well.
	Kind        string          `json:"kind,omitempty"`
	Key         string          `json:"key,omitempty"`
	Value       string          `json:"value,omitempty"`
	Scope       string          `json:"scope,omitempty"`
	DuplicateOf string          `json:"duplicateOf,omitempty"`
	Text        string          `json:"text"`
	Supersedes  string          `json:"supersedes,omitempty"`
	Snapshot    string          `json:"snapshot,omitempty"`
	Artifacts   []artifacts.Ref `json:"artifacts,omitempty"`
	Sources     []string        `json:"sources,omitempty"`
	Posted      time.Time       `json:"posted"`
	// AdmittedTo records actual delivery of a historical duplicate that later
	// represents a surviving claim. Its original timestamp cannot prove reads.
	AdmittedTo []string `json:"admittedTo,omitempty"`
}

type AgentRequest struct {
	TaskName string `json:"taskName,omitempty"`
	Task     string `json:"task"`
	// Label is required for new members and seeds their session title.
	// Continuations inherit the member's label and existing title.
	Label         string         `json:"label,omitempty"`
	Session       string         `json:"session,omitempty"`
	TaskID        string         `json:"taskID,omitempty"`
	Source        string         `json:"source,omitempty"`
	Snapshot      string         `json:"snapshot,omitempty"`
	Context       string         `json:"context,omitempty"`
	ReadOnly      bool           `json:"readOnly,omitempty"`
	Review        bool           `json:"review,omitempty"`
	Tools         []string       `json:"tools"`
	ModelHost     string         `json:"modelHost,omitempty"`
	Model         string         `json:"model,omitempty"`
	Sandbox       string         `json:"sandbox,omitempty"`
	MaxIterations int            `json:"maxIterations,omitempty"`
	Schema        map[string]any `json:"schema"`
	Input         any            `json:"input,omitempty"`
	CallID        string         `json:"callID,omitempty"`
	// disposable is set only by a workflow's context operation; an agent
	// request cannot carry it, so no member ever works in a disposable copy.
	disposable bool
	// sandboxPresets carries host/saved constraints, never model arguments.
	sandboxPresets []string
}

// IsDisposable reports whether req marks a workflow-owned disposable copy.
func IsDisposable(req AgentRequest) bool { return req.disposable }

// SetDisposable marks req as a workflow-owned disposable copy.
func SetDisposable(req *AgentRequest, disposable bool) { req.disposable = disposable }

// SandboxPresets returns host/saved restrictive sandbox presets attached to req.
func SandboxPresets(req AgentRequest) []string { return req.sandboxPresets }

// SetSandboxPresets attaches host/saved restrictive sandbox presets to req.
func SetSandboxPresets(req *AgentRequest, presets []string) { req.sandboxPresets = presets }

type AgentResult struct {
	Execution string `json:"execution,omitempty"`
	Revision  int    `json:"revision,omitempty"`
	Value     any    `json:"value"`
	// Outputs are the files the member left in its output directory,
	// captured as artifacts of its session before the result was recorded.
	Outputs []artifacts.Ref `json:"outputs,omitempty"`
	Session string          `json:"session"`
	Context string          `json:"context"`
	Usage   Usage           `json:"usage"`
	Task    string          `json:"task"`
}

// RetryPause records exhausted transient recovery without authorizing another
// request. NextRetryAt is an eligibility boundary, never a scheduler deadline.
type RetryPause struct {
	Reason      string    `json:"reason"`
	Attempts    int       `json:"attempts"`
	RetryCount  int       `json:"retryCount"`
	NextRetryAt time.Time `json:"nextRetryAt,omitzero"`
}

// Execution is a member's run of one assignment. Intent is the tool batch its
// slice last journaled: the generated messages the transcript did not yet
// hold, to be appended at transcript sequence IntentAt. A transcript that has
// moved past IntentAt saved the batch with its results, so the intent is
// spent; a record written before intents were stamped has no IntentAt. A
// batch whose tools all only read is not journaled.
// Iterations and Usage count the model calls that have been answered. They
// trail by at most the call whose tool batch is running, and a request in
// flight is not yet counted.
//
// What the record says of the moment is volatile: that its member is queued
// or running, and the count of a call whose tools only read. The runtime's
// own readers see those at once, and the store writes them with the record's
// next change. A stored record therefore says what the member was doing when
// it last saved something else, and counts the calls up to then; the member's
// transcript is saved with the counts at every boundary, and Uncounted marks
// a record a restart found live, whose next slice takes them from there.
type Execution struct {
	Workspace  string `json:"workspace,omitempty"`
	Base       string `json:"base,omitempty"`
	SourceRoot string `json:"sourceRoot,omitempty"`
	// Workflow is assigned by the host, not inferred from display call IDs.
	Workflow   string                 `json:"workflow,omitempty"`
	InputSaved bool                   `json:"inputSaved"`
	Intent     []messages.ChatMessage `json:"intent,omitempty"`
	IntentAt   int64                  `json:"intentAt,omitempty"`
	Uncounted  bool                   `json:"uncounted,omitempty"`
	Usage      Usage                  `json:"usage"`
	ID         string                 `json:"id"`
	Run        string                 `json:"run"`
	Member     string                 `json:"member"`
	Status     string                 `json:"status"`
	Request    AgentRequest           `json:"request"`
	Iterations int                    `json:"iterations"`
	Generation int                    `json:"generation"`
	ResumedAt  time.Time              `json:"resumedAt,omitzero"`
	ResumedBy  string                 `json:"resumedBy,omitempty"`
	Result     *AgentResult           `json:"result,omitempty"`
	Error      string                 `json:"error,omitempty"`
	StopReason messages.StopReason    `json:"stopReason,omitempty"`
	RetryPause *RetryPause            `json:"retryPause,omitempty"`

	// The final-answer retry belongs to the logical execution across restores.
	EmptyFinalRetried       bool                  `json:"emptyFinalRetried,omitempty"`
	ResultCorrections       int                   `json:"resultCorrections,omitempty"`
	PendingResultCorrection string                `json:"pendingResultCorrection,omitempty"`
	Completion              *StructuredCompletion `json:"completion,omitempty"`
}

// NoteResume stamps an execution's resume provenance.
func NoteResume(e *Execution, user bool) {
	e.ResumedAt, e.ResumedBy = time.Now().UTC(), "parent"
	if user {
		e.ResumedBy = "user"
	}
}

// StructuredCompletion is committed with the successful receipt. A pointer
// distinguishes an accepted JSON null from an execution without a result.
type StructuredCompletion struct {
	Task   string `json:"task"`
	CallID string `json:"callID,omitempty"`
	Value  any    `json:"value"`
}

type ExecutionContext struct {
	Release  string `json:"release,omitempty"`
	Reason   string `json:"reason,omitempty"`
	ID       string `json:"id"`
	Owner    string `json:"owner"`
	Root     string `json:"root"`
	ReadOnly bool   `json:"readOnly"`
	// SandboxPresets are intersected restrictions, not replacement policies.
	SandboxPresets []string `json:"sandboxPresets,omitempty"`
	// Disposable marks a workflow's own copy whose contents are never work:
	// it is declared when the copy is created, only exec and tool calls run
	// in it, it can be neither captured nor used to seed another copy, and
	// its release therefore needs no proof about what it holds. The only
	// other writer is the user's /swarm discard, recorded with the release
	// of a copy whose contents they chose to lose.
	Disposable bool               `json:"disposable,omitempty"`
	Checkout   *worktree.Checkout `json:"checkout,omitempty"`
	// Scratch is the member's private writable directory: the checkout's scratch
	// for checkouts, a runtime-directory entry for live trees. Empty on records
	// written before scratch directories existed; those keep denying all writes.
	Scratch string `json:"scratch,omitempty"`
}

type ParentTurn struct {
	Intent     []messages.ChatMessage `json:"intent,omitempty"`
	RetryPause *RetryPause            `json:"retryPause,omitempty"`
}

// ParentRecord is what persists about the parent between its turns: the
// receipt of the last host fact it was shown. Members keep theirs on their
// own records.
type ParentRecord struct {
	Publications PublicationMark `json:"publications,omitzero"`
}

type TaskReference struct {
	Task     string `json:"task"`
	Revision int    `json:"revision"`
}

// ApplyRecord is the durable receipt for a candidate, independent of whether
// the initiating tool or JavaScript turn received its response.
type ApplyRecord struct {
	ID             string             `json:"id"`
	Tasks          []TaskReference    `json:"tasks"`
	Plan           worktree.ApplyPlan `json:"plan"`
	ObservedParent worktree.Snapshot  `json:"observedParent"`
	Status         string             `json:"status"`
	Error          string             `json:"error,omitempty"`
	Started        time.Time          `json:"started"`
	Finished       time.Time          `json:"finished,omitempty"`
}

type IntegrationInput struct {
	TaskReference
	Base      worktree.Snapshot `json:"base"`
	Submitted worktree.Snapshot `json:"submitted"`
}

// IntegrationCandidate binds an ordered merge and every repair to exact task
// revisions. Snapshots are immutable; no checkout is allocated by preparation.
type IntegrationCandidate struct {
	ID          string              `json:"id"`
	Run         string              `json:"run"`
	Status      string              `json:"status"`
	Inputs      []IntegrationInput  `json:"inputs"`
	Repairs     []IntegrationInput  `json:"repairs"`
	Pending     []IntegrationInput  `json:"pending"`
	Parent      worktree.Snapshot   `json:"parent"`
	Merged      worktree.Snapshot   `json:"merged"`
	Conflicts   []worktree.Conflict `json:"conflicts"`
	Drift       string              `json:"drift"`
	Plan        worktree.ApplyPlan  `json:"plan"`
	Accepted    bool                `json:"accepted"`
	Predecessor string              `json:"predecessor,omitempty"`
	Successor   string              `json:"successor,omitempty"`
	Created     time.Time           `json:"created"`
	// Receipt is hydrated from the authoritative apply domain on reads.
	Receipt *ApplyRecord `json:"receipt,omitempty"`
}

// FollowupCall is launch provenance, not completion evidence. It is stored in
// its own record keyed by message ID; Mail.Task/Execution remain delivery-only.
type FollowupCall struct {
	Member           string `json:"member"`
	Refresh          bool   `json:"refresh"`
	Phase            string `json:"phase"`
	PreviousTask     string `json:"previousTask,omitempty"`
	PreviousRevision int    `json:"previousRevision,omitempty"`
	Operation        string `json:"operation,omitempty"`
	Task             string `json:"task,omitempty"`
	Execution        string `json:"execution,omitempty"`
	Base             string `json:"base,omitempty"`
	BaseOrigin       string `json:"baseOrigin,omitempty"`
	Source           string `json:"source,omitempty"`
	ErrorCode        string `json:"errorCode,omitempty"`
	// HeldScratch is where a refresh parked the worker's previous scratch
	// between releasing the old workspace and creating the new one; the
	// launch adopts it into the new scratch and clears this. ScratchCarry
	// records the outcome for the brief: "carried" or "lost".
	HeldScratch  string `json:"heldScratch,omitempty"`
	ScratchCarry string `json:"scratchCarry,omitempty"`
}

// FormatRecord names the shape a root's swarm records were written in.
type FormatRecord struct {
	Version int `json:"version"`
}

type State struct {
	Followups    map[string]*FollowupCall         `json:"followups,omitempty"`
	Integrations map[string]*IntegrationCandidate `json:"integrations"`
	Applies      map[string]*ApplyRecord          `json:"applies"`
	ParentTurns  map[string]*ParentTurn           `json:"parentTurns"`
	Parents      map[string]*ParentRecord         `json:"parents,omitempty"`
	Runs         map[string]*Run                  `json:"runs"`
	Members      map[string]*Member               `json:"members"`
	Tasks        map[string]*Task                 `json:"tasks"`
	Messages     map[string]*Mail                 `json:"messages"`
	Publications map[string]*Publication          `json:"publications"`
	Executions   map[string]*Execution            `json:"executions"`
	Contexts     map[string]*ExecutionContext     `json:"contexts"`
	Snapshots    map[string]*worktree.Snapshot    `json:"snapshots"`
	Previews     map[string]*worktree.Preview     `json:"previews"`
	Workflows    map[string]*workflow.Report      `json:"workflows"`
	// Format is nil until the root's first coordination mutation records it.
	Format *FormatRecord `json:"format,omitempty"`

	// editing is set on the state an edit hands its callback.
	editing *editBase
	// mailTo names each member's mail, on the state a Runtime's edits keep
	// current; any other state finds mail by looking at all of it.
	mailTo setIndex[string]
	// rootUse counts the contexts on each root, kept the same way.
	rootUse map[string]int
	// mailOn names the mail about each task, kept the same way.
	mailOn setIndex[string]
	// execCallID maps (run, callID) to execution IDs for O(1) spawn replay checks.
	execCallID setIndex[callIDKey]
	// roCheckouts maps shared read-only checkout IDs to active context IDs holding them.
	roCheckouts setIndex[string]
	// lazy is set on a state a reader keeps, which never changes: it builds
	// mailOn for itself the first time it is asked.
	lazy *lazyIndex
}

type callIDKey struct {
	run, callID string
}

type lazyIndex struct {
	once   sync.Once
	mailOn setIndex[string]
}

// setIndex maps keys to sets of record IDs, cleaning up empty inner sets.
type setIndex[K comparable] map[K]map[string]struct{}

func (x setIndex[K]) add(key K, id string) {
	if x[key] == nil {
		x[key] = map[string]struct{}{}
	}
	x[key][id] = struct{}{}
}

func (x setIndex[K]) remove(key K, id string) {
	if delete(x[key], id); len(x[key]) == 0 {
		delete(x, key)
	}
}

// ValidSnapshot reports whether snapshot is a complete captured Git snapshot
// matching id.
func ValidSnapshot(snapshot *worktree.Snapshot, id string) bool {
	return snapshot != nil && id != "" && snapshot.ID == id && snapshot.Tree != "" && snapshot.Commit != "" && snapshot.Source != ""
}

// SnapshotCommit returns the commit hash of snapshot id in s, or "" if absent
// or incomplete.
func SnapshotCommit(s *State, id string) string {
	if snapshot := s.Snapshots[id]; ValidSnapshot(snapshot, id) {
		return snapshot.Commit
	}
	return ""
}
