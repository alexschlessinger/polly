package backend

import (
	"context"
	"errors"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alexschlessinger/pollytool/control"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/urfave/cli/v3"
)

// remoteBackend is a run's control backend: the workers its sessions' turns
// run in, one for each setup (a provider and what the launch loads), and the
// store every session is read through. All of it crosses the backend's
// socket; nothing of the backend's files is read here.
type RemoteBackend struct {
	target  control.Target
	Config  *appconfig.Config
	environ []string
	cwd     string

	mu         sync.Mutex
	Workers    map[string]*RemoteWorker
	byProvider map[string]*RemoteWorker
	// store reads sessions through the worker of the launch's own model.
	store  *control.RPCStore
	closed bool

	// Dial hooks default to control.Reach / control.Rejoin /
	// control.JoinSession; swappable in tests.
	ReachFn       func(context.Context, control.Bootstrap) (*control.Reached, error)
	RejoinFn      func(context.Context, control.Bootstrap) (*control.Client, error)
	JoinSessionFn func(context.Context, control.Bootstrap, control.ID) (*control.Client, error)
}

// remoteWorker is the connection to one setup's worker, reached on first use
// and again after its connection ends.
//
// client is read lock-free via atomic.Pointer so storeClient and Close never
// block behind a slow Reach/Rejoin dial on another worker. dialMu serializes
// concurrent dials for this worker alone and is never acquired under b.mu.
// stateMu synchronizes client publication against close without ever being
// held across dials or I/O.
type RemoteWorker struct {
	Backend *RemoteBackend
	Boot    control.Bootstrap

	Client        atomic.Pointer[control.Client]
	EverConnected atomic.Bool
	closed        atomic.Bool
	stateMu       sync.Mutex
	dialMu        sync.Mutex
}

var errBackendClosed = errors.New("the control backend is closed")

func NewRemoteBackend(config *appconfig.Config) (*RemoteBackend, error) {
	target, err := control.ParseTarget(config.Backend.URL)
	if err != nil {
		return nil, err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("resolve the working directory: %w", err)
	}
	if real, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = real
	}
	b := &RemoteBackend{target: target, Config: config, environ: os.Environ(), cwd: cwd, Workers: map[string]*RemoteWorker{}, byProvider: map[string]*RemoteWorker{}}
	b.store = control.NewRPCStore(b.StoreClient)
	return b, nil
}

func providerOf(model string) string {
	provider, _, _ := strings.Cut(model, "/")
	return strings.ToLower(provider)
}

func (b *RemoteBackend) launchOptions(provider string) control.LaunchOptions {
	servers, scripts, _ := appconfig.BackendToolSelection(b.Config.Tools)
	return control.LaunchOptions{
		Target:    b.target,
		Provider:  provider,
		BaseURL:   b.Config.BaseURL,
		Cwd:       b.cwd,
		Environ:   b.environ,
		SkillDirs: b.Config.Launch.SkillDirs,
		Workspace: b.Config.Backend.Workspace,
		Servers:   servers,
		Scripts:   scripts,
	}
}

// workerFor is the worker that runs model's turns: one setup per provider,
// so a /model switch to another provider reaches a second worker on the
// same daemon.
func (b *RemoteBackend) WorkerFor(ctx context.Context, model string) (*RemoteWorker, error) {
	if err := appconfig.ValidateBackendModel(model); err != nil {
		return nil, err
	}
	provider := providerOf(model)
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, errBackendClosed
	}
	if w := b.byProvider[provider]; w != nil {
		b.mu.Unlock()
		return w, nil
	}
	b.mu.Unlock()

	boot, err := control.Prepare(ctx, b.launchOptions(provider))
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, errBackendClosed
	}
	key := boot.Start.Setup.Key
	if w := b.Workers[key]; w != nil {
		if b.byProvider == nil {
			b.byProvider = map[string]*RemoteWorker{}
		}
		b.byProvider[provider] = w
		return w, nil
	}
	w := &RemoteWorker{Backend: b, Boot: boot}
	if b.Workers == nil {
		b.Workers = map[string]*RemoteWorker{}
	}
	if b.byProvider == nil {
		b.byProvider = map[string]*RemoteWorker{}
	}
	b.Workers[key] = w
	b.byProvider[provider] = w
	return w, nil
}

func (w *RemoteWorker) Reach(ctx context.Context) (*control.Reached, error) {
	if w.Backend != nil && w.Backend.ReachFn != nil {
		return w.Backend.ReachFn(ctx, w.Boot)
	}
	return control.Reach(ctx, w.Boot)
}

func (w *RemoteWorker) Rejoin(ctx context.Context) (*control.Client, error) {
	if w.Backend != nil && w.Backend.RejoinFn != nil {
		return w.Backend.RejoinFn(ctx, w.Boot)
	}
	return control.Rejoin(ctx, w.Boot)
}

// conn is the worker's connection, reached where there is none and reached
// again where the last one ended.
func (w *RemoteWorker) Conn(ctx context.Context) (*control.Client, error) {
	return w.dial(ctx, true)
}

// reconnect drops the worker's connection and reaches its worker again,
// starting nothing: for a turn whose connection ended while it ran.
func (w *RemoteWorker) Reconnect(ctx context.Context) (*control.Client, error) {
	return w.dial(ctx, false)
}

func (w *RemoteWorker) dial(ctx context.Context, allowStart bool) (*control.Client, error) {
	if w.closed.Load() {
		return nil, errBackendClosed
	}
	if c := w.Client.Load(); c != nil && c.Err() == nil {
		return c, nil
	}
	w.dialMu.Lock()
	defer w.dialMu.Unlock()
	if w.closed.Load() {
		return nil, errBackendClosed
	}
	if c := w.Client.Load(); c != nil && c.Err() == nil {
		return c, nil
	}
	if !allowStart {
		c, err := w.Rejoin(ctx)
		if err != nil {
			return nil, err
		}
		return w.publish(c)
	}
	if w.EverConnected.Load() {
		// The worker was there: look for it again, and start it again only
		// where it has gone.
		if c, err := w.Rejoin(ctx); err == nil {
			return w.publish(c)
		}
	}
	reached, err := w.Reach(ctx)
	if err != nil {
		return nil, err
	}
	return w.publish(reached.Client)
}

func (w *RemoteWorker) publish(c *control.Client) (*control.Client, error) {
	w.stateMu.Lock()
	if w.closed.Load() {
		w.stateMu.Unlock()
		_ = c.Close()
		return nil, errBackendClosed
	}
	w.EverConnected.Store(true)
	prev := w.Client.Swap(c)
	w.stateMu.Unlock()
	if prev != nil && prev != c {
		_ = prev.Close()
	}
	return c, nil
}

func (w *RemoteWorker) Close() {
	w.stateMu.Lock()
	w.closed.Store(true)
	c := w.Client.Swap(nil)
	w.stateMu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

// storeClient is the connection store reads go through: any worker that is
// connected, else the worker of the launch's model.
func (b *RemoteBackend) StoreClient(ctx context.Context) (*control.Client, error) {
	b.mu.Lock()
	for _, w := range b.Workers {
		if c := w.Client.Load(); c != nil && c.Err() == nil {
			b.mu.Unlock()
			return c, nil
		}
	}
	b.mu.Unlock()
	w, err := b.WorkerFor(ctx, b.Config.Launch.Model)
	if err != nil {
		return nil, err
	}
	return w.Conn(ctx)
}

// Store returns the backend's RPC-backed session store.
func (b *RemoteBackend) Store() sessions.SessionStore {
	return b.store
}

// Close lets every connection go. Turns that run go on in the backend.
func (b *RemoteBackend) Close() error {
	b.mu.Lock()
	workers := make([]*RemoteWorker, 0, len(b.Workers))
	for _, w := range b.Workers {
		workers = append(workers, w)
	}
	b.closed = true
	b.mu.Unlock()
	for _, w := range workers {
		w.Close()
	}
	return nil
}

// remoteSession is what a conversation state on a control backend holds
// beside polly's own: the backend, and the session as it knows it.
type RemoteSession struct {
	Backend *RemoteBackend
	Session *control.RPCSession
	// mu guards the turn in progress; only one runs per session.
	mu      sync.Mutex
	Running bool
	// attach is a turn that ran elsewhere as the session was opened, which
	// the tab follows as its first turn (backend_attach.go).
	attach *remoteAttach
	// asked is set once a turn was asked of the session while it was new: the
	// backend may have made it then, whatever came of the turn here
	// (learnMade). Only the turn that runs reads or writes it.
	asked bool
}

var (
	_ engine.ConversationBackend = (*RemoteBackend)(nil)
	_ engine.RemoteSessionHandle = (*RemoteSession)(nil)
)

// Close releases an unclaimed attach client if the session closes before
// FollowTurn takes ownership of it.
func (r *RemoteSession) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	a := r.attach
	r.attach = nil
	r.mu.Unlock()
	if a == nil {
		return nil
	}
	if r.Session != nil {
		r.Session.ShowAll()
	}
	if a.Client != nil {
		return a.Client.Close()
	}
	return nil
}

func (r *RemoteSession) SessionID() control.ID {
	if r == nil || r.Session == nil {
		return ""
	}
	return r.Session.ID()
}

func (r *RemoteSession) Pending() bool {
	return r != nil && r.Session != nil && r.Session.Pending()
}

func (r *RemoteSession) MastheadLine() string {
	if r == nil || r.Backend == nil {
		return ""
	}
	return r.Backend.mastheadLine()
}

func (r *RemoteSession) PendingAttachPrompt() (messages.ChatMessage, bool) {
	if r == nil {
		return messages.ChatMessage{}, false
	}
	r.mu.Lock()
	a := r.attach
	r.mu.Unlock()
	if a == nil {
		return messages.ChatMessage{}, false
	}
	return a.prompt, true
}

func (r *RemoteSession) ChildRows(ctx context.Context, since uint64, ended []control.ID) (control.Rows, []control.Row, error) {
	return r.Backend.childRows(ctx, r.SessionID(), since, ended)
}

func (r *RemoteSession) StopChild(ctx context.Context, childID control.ID) error {
	c, err := r.Backend.StoreClient(ctx)
	if err != nil {
		return err
	}
	_, err = c.Stop(ctx, control.StopReq{Agent: childID})
	return err
}

// Open opens contextID on the backend and returns its session plus remote handle.
func (b *RemoteBackend) Open(ctx context.Context, contextID string, settings appconfig.Settings, auto, followRunning bool) (_ sessions.Session, _ engine.RemoteSessionHandle, retErr error) {
	if err := appconfig.ValidateBackendModel(settings.Model); err != nil {
		return nil, nil, err
	}
	sess, err := b.store.Acquire(ctx, contextID, sessions.AcquireOptions{Auto: auto})
	if errors.Is(err, sessions.ErrSessionExists) && auto {
		sess, err = b.store.Acquire(ctx, contextID, sessions.AcquireOptions{})
	}
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if retErr != nil {
			retErr = engine.CloseAfterError(sess, "session", retErr)
		}
	}()
	rpc, ok := sess.(*control.RPCSession)
	if !ok {
		return nil, nil, errors.New("the control backend opened a session it does not serve")
	}
	md, err := sess.GetMetadata(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("read session metadata: %w", err)
	}
	if md.Parent != "" {
		return nil, nil, fmt.Errorf("session %s is an agent of %s: it is inspected from its parent's tab and runs from its parent's turns", md.Name, md.Parent)
	}
	// What this process runs the session with lives here, over the record.
	applySettingsToMetadata(md, &settings)
	_ = sess.SetMetadata(ctx, md)
	var attach *remoteAttach
	if followRunning && !rpc.Pending() {
		if attach, err = b.runningTurn(ctx, rpc); err != nil {
			return nil, nil, err
		}
	}
	return sess, &RemoteSession{Backend: b, Session: rpc, attach: attach}, nil
}

// Prepare resolves the settings an existing session of the backend
// runs with: the launch's, with what this process set on it before (/set,
// /model), and the model its record names where no flag names one. The
// backend's record holds no settings of polly's: a prompt carries them.
func (b *RemoteBackend) Prepare(ctx context.Context, contextID string, settings appconfig.Settings, cmd *cli.Command) (string, appconfig.Settings, error) {
	md, err := b.store.GetMetadata(ctx, contextID)
	if errors.Is(err, sessions.ErrSessionNotFound) {
		return contextID, settings, nil
	}
	if err != nil {
		return "", appconfig.Settings{}, fmt.Errorf("read context metadata: %w", err)
	}
	if b.store.Kept(md.Name) {
		for _, spec := range appconfig.SettingSpecs {
			if spec.Flagged() && !spec.FlagSet(cmd) && spec.FromMeta != nil {
				spec.FromMeta(&settings, md)
			}
		}
	} else if md.Model != "" && !appconfig.FlagGiven(cmd, "model") && appconfig.ValidateBackendModel(md.Model) == nil {
		settings.Model = md.Model
	}
	return md.Name, settings, nil
}

// applySettingsToMetadata records settings in md as polly's store keeps them.
func applySettingsToMetadata(md *sessions.Metadata, settings *appconfig.Settings) {
	for _, spec := range appconfig.SettingSpecs {
		if spec.ToMeta != nil {
			spec.ToMeta(settings, md)
		}
	}
}

// remoteTurnTimeout is a turn's stream-stall timeout when the launch names
// none.
const remoteTurnTimeout = 30 * time.Minute

// mastheadLine says, where a launch shows its sandbox, that turns run in the
// backend and which one.
func (b *RemoteBackend) mastheadLine() string {
	name := b.target.Socket
	if b.target.Scheme == control.SchemeExec {
		name = filepath.Base(b.target.Binary)
	}
	b.mu.Lock()
	for _, w := range b.Workers {
		if c := w.Client.Load(); c != nil && c.Welcome.Version != "" {
			version, _, _ := strings.Cut(c.Welcome.Version, " (")
			name += " " + version
			break
		}
	}
	b.mu.Unlock()
	line := "Backend " + name
	if ws := b.Config.Backend.Workspace; ws != "" && ws != "local" {
		line += " · tools on " + ws
	}
	return line + " · its tools run outside polly's sandbox"
}
