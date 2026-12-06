package sandboxprofile

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/alexschlessinger/pollytool/internal/envstorage"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

// State is one session's view of its workspace's sandbox profile: what the
// file holds, and what of it applies.
type State struct {
	// grantsMu keeps publication of Profile, Session, Judged and ApplyErr
	// atomic for background context inspectors reading GrantedPaths. Profile
	// updates themselves remain serialized by the workspace profile lock.
	grantsMu sync.RWMutex
	WS       Workspace
	// Off says why the profile does not apply this launch, "" when it does.
	Off string
	// Profile is the file as last read or written. ReadErr says why the
	// workspace or the file could not be read; nothing applies then, and
	// /sandbox leaves the file alone.
	Profile Profile
	ReadErr error
	// Session holds the items /sandbox try allowed for this session alone:
	// judged and applied with the file's, never written to it.
	Session []Item
	// Judged is the last judgement of the listed items, in order, and
	// ApplyErr why the sandbox refused the layer they made, when it did.
	Judged   []ItemState
	ApplyErr error
	// Applied is the layer the session's registry holds, nil for none.
	Applied *tools.SandboxLayer
	lease   *envstorage.Lease
}

// Close releases the workspace environment lease if acquired.
func (s *State) Close() error {
	if s == nil {
		return nil
	}
	return s.lease.Close()
}

// WithExclusiveLease acquires the workspace's exclusive environment lease
// and runs fn under it.
func (s *State) WithExclusiveLease(fn func() error) error {
	if err := s.ensureLease(); err != nil {
		return err
	}
	return s.lease.Exclusive(fn)
}

func (s *State) ensureLease() error {
	if s.lease != nil {
		return nil
	}
	lease, err := envstorage.OpenLease(filepath.Join(filepath.Dir(s.WS.Profile), "environment.lock"))
	if err != nil {
		return err
	}
	s.lease = lease
	return nil
}

func (s *State) profileLayer(file Profile, base sandbox.Config, session []Item) ([]ItemState, tools.SandboxLayer, error) {
	ws := s.WS
	ws.Storage = file.Storage
	storage := file.Storage.Active()
	if len(storage.Allocations) > 0 && s.Off == "" && !base.DenyWrite {
		for _, a := range storage.Allocations {
			p := ws.StorageRoots().Path(a)
			if sandbox.DeniedBy(base.DenyPaths, p) || sandbox.DeniedBy(base.DenyWritePaths, p) {
				return nil, tools.SandboxLayer{}, fmt.Errorf("managed allocation %s is denied", a.Key())
			}
		}
		if err := s.ensureLease(); err != nil {
			return nil, tools.SandboxLayer{}, err
		}
		if err := ws.StorageRoots().Ensure(storage); err != nil {
			return nil, tools.SandboxLayer{}, err
		}
		if file.ConfigurationCheckout != "" && file.ConfigurationCheckout != ws.CheckoutKey {
			source := ws
			source.CheckoutKey = file.ConfigurationCheckout
			for _, a := range storage.Allocations {
				if a.Kind == "config" {
					if err := envstorage.CopyConfig(source.StorageRoots(), a, ws.StorageRoots()); err != nil {
						return nil, tools.SandboxLayer{}, fmt.Errorf("seed configuration: %w", err)
					}
				}
			}
		}
	}
	states, layer := JudgeProfile(ws, file.Items, base, session...)
	if len(storage.Allocations) > 0 && s.Off == "" && !base.DenyWrite {
		for _, a := range storage.Allocations {
			layer.Config.WritablePaths = append(layer.Config.WritablePaths, ws.StorageRoots().Path(a))
		}
		env := map[string]string{}
		for i, item := range append(slices.Clone(file.Items), session...) {
			if item.IsManaged() && item.Kind == KindEnv && states[i].Problem == "" {
				env[item.Name] = item.Value
			}
		}
		layer.Environment = &tools.SandboxEnvironment{
			Storage:           storage,
			Roots:             ws.StorageRoots(),
			Env:               env,
			CheckoutCacheRoot: filepath.Join(ws.ManagedCacheRoot(), "managed", "checkouts"),
			CheckoutDataRoot:  ws.Data,
		}
	}
	return states, layer, nil
}

// ItemState is the judgement of one item.
type ItemState struct {
	Credential bool
	// Problem says why the item does not apply, "" when it does.
	Problem string
}

// Problems a startup notice need not repeat: one the item has in this
// session only, and a read the working directory already covers, which is
// redundant here but may not be in another worktree sharing the profile.
const (
	ProblemWritesDenied    = "the sandbox denies all writes"
	ProblemAlreadyReadable = "it is inside the workspace, which is already readable"
)

// Listed is every item the session applies, in the order /sandbox show
// numbers them: the file's, then this session's own.
func (s *State) Listed() []Item {
	if s == nil {
		return nil
	}
	s.grantsMu.RLock()
	defer s.grantsMu.RUnlock()
	return s.listedLocked()
}

func (s *State) listedLocked() []Item {
	return slices.Concat(s.Profile.Items, s.Session)
}

// SessionOnly reports whether the listed item at i is this session's own.
func (s *State) SessionOnly(i int) bool {
	if s == nil {
		return false
	}
	s.grantsMu.RLock()
	defer s.grantsMu.RUnlock()
	return i >= len(s.Profile.Items)
}

// StateOf is the judgement of the listed item that grants what item does,
// the zero state when none does.
func (s *State) StateOf(item Item) ItemState {
	if s == nil {
		return ItemState{}
	}
	s.grantsMu.RLock()
	defer s.grantsMu.RUnlock()
	listed := s.listedLocked()
	for i := len(listed) - 1; i >= 0; i-- {
		if item.Kind != "" && SameItem(listed[i], item) && i < len(s.Judged) {
			return s.Judged[i]
		}
	}
	return ItemState{}
}

// Open finds the working directory's workspace and reads its profile. It
// never fails: a profile that cannot be read applies nothing and says why.
func Open(disabled bool) *State {
	state := &State{}
	if disabled {
		state.Off = "--nosandboxprofile"
	}
	wd, err := os.Getwd()
	if err == nil {
		state.WS, err = ResolveWorkspace(wd)
	}
	if err != nil {
		state.ReadErr = err
		return state
	}
	state.Profile, state.ReadErr = Read(state.WS.Profile)
	return state
}

// Apply judges the profile against base, the sandbox's prepared base policy,
// and returns the layer its items make when any applies. The layer must
// build under factory, the sandbox the registry uses, or the profile applies
// nothing: dropping a profile only narrows the policy, so it never stops a
// start.
func (s *State) Apply(base sandbox.Config, factory func(sandbox.Config) (sandbox.Sandbox, error)) (tools.SandboxLayer, bool) {
	s.grantsMu.Lock()
	defer s.grantsMu.Unlock()
	if s.ReadErr != nil {
		return tools.SandboxLayer{}, false
	}
	states, layer, err := s.profileLayer(s.Profile, base, s.Session)
	if err != nil {
		s.ApplyErr = err
		return tools.SandboxLayer{}, false
	}
	s.Judged = states
	s.WS.Storage = s.Profile.Storage.Clone()
	if s.Off != "" || !LayerGrants(layer) {
		return tools.SandboxLayer{}, false
	}
	cfg, err := sandbox.PrepareConfig(base.Merge(layer.Config))
	if err == nil {
		_, err = factory(cfg)
	}
	if err != nil {
		s.ApplyErr = err
		return tools.SandboxLayer{}, false
	}
	s.Applied = &layer
	return layer, true
}

// Change applies edit to the profile file's items and returns the judgement
// of changed, when edit kept it (see Update).
func (s *State) Change(registry *tools.ToolRegistry, edit func([]Item) []Item, changed Item) (ItemState, error) {
	if err := s.Update(registry, edit, func(items []Item) []Item {
		return slices.DeleteFunc(items, func(item Item) bool { return SameItem(item, changed) })
	}); err != nil {
		return ItemState{}, err
	}
	return s.StateOf(changed), nil
}

// Update applies editFile to the profile file's items as the file is now,
// which another session may have changed since this one read it, and
// editSession to the items this session holds alone, then applies the result
// to this session: stage the rebuilt layer, save the file, then publish the
// layer. A refusal or persistence failure leaves the old tools intact.
// A nil edit leaves its items alone, and the file is written only when
// editFile is set. A session item identical to a saved item goes; a
// different value overrides the saved item for this session. With the
// profile off this launch nothing applies, and only the file changes.
func (s *State) Update(registry *tools.ToolRegistry, editFile, editSession func([]Item) []Item) error {
	return s.UpdateProfile(registry, func(file *Profile) error {
		if editFile != nil {
			file.Items = editFile(slices.Clone(file.Items))
		}
		return nil
	}, editSession, editFile != nil)
}

// UpdateProfile updates the profile under the workspace profile lock.
func (s *State) UpdateProfile(registry *tools.ToolRegistry, edit func(*Profile) error, editSession func([]Item) []Item, save bool) error {
	return s.UpdateProfileContext(context.Background(), registry, edit, editSession, save)
}

// UpdateProfileContext updates the profile under the workspace profile lock,
// respecting ctx for locking and commit cancellation.
func (s *State) UpdateProfileContext(ctx context.Context, registry *tools.ToolRegistry, edit func(*Profile) error, editSession func([]Item) []Item, save bool) error {
	if registry != nil {
		release, err := registry.TryEnvironmentUse()
		if err != nil {
			return err
		}
		defer release()
	}
	if s.ReadErr != nil {
		return fmt.Errorf("the profile could not be read: %w", s.ReadErr)
	}
	unlock, err := envstorage.LockContext(ctx, filepath.Join(filepath.Dir(s.WS.Profile), "profile.lock"))
	if err != nil {
		return err
	}
	defer unlock()
	file := s.Profile
	if save {
		current, err := Read(s.WS.Profile)
		if err != nil {
			return err
		}
		file = current
		file.Workspace = s.WS.Name()
	}
	file.Items = slices.Clone(file.Items)
	file.Storage = file.Storage.Clone()
	if edit != nil {
		if err := edit(&file); err != nil {
			return err
		}
	}
	session := slices.Clone(s.Session)
	if editSession != nil {
		session = editSession(session)
	}
	session = slices.DeleteFunc(session, func(item Item) bool {
		return slices.ContainsFunc(file.Items, func(saved Item) bool {
			return SameItem(saved, item) && saved.Value == item.Value && saved.Members == item.Members && saved.Credential == item.Credential && saved.Origin == item.Origin && saved.Automatic == item.Automatic && saved.Managed == item.Managed
		})
	})
	var base sandbox.Config
	active := false
	if registry != nil {
		var err error
		if base, active, err = registry.BaseSandboxPolicy(); err != nil {
			return err
		}
	}
	states, layer, err := s.profileLayer(file, base, session)
	if err != nil {
		return err
	}
	apply := s.Off == "" && active
	var applied *tools.SandboxLayer
	if LayerGrants(layer) {
		applied = &layer
	}
	commit := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if save {
			return Write(s.WS.Profile, file)
		}
		return nil
	}
	if apply {
		if _, err := registry.SetSandboxLayerAndCommit(LayerName, applied, commit); err != nil {
			return err
		}
	} else if err := commit(); err != nil {
		return err
	}
	if save {
		file.Version = Version
	}
	s.grantsMu.Lock()
	s.Profile, s.Session, s.Judged, s.ApplyErr = file, session, states, nil
	s.WS.Storage = file.Storage.Clone()
	if apply {
		s.Applied = applied
	}
	s.grantsMu.Unlock()
	return nil
}

// JudgeProfile judges every item against base and builds the layer from
// those that apply. Session items override matching saved items. Every item
// reaches swarm members but a passenv item not marked for them; the
// workspace's cache directory is created, and granted, when an env item
// points into it.
func JudgeProfile(ws Workspace, saved []Item, base sandbox.Config, session ...Item) ([]ItemState, tools.SandboxLayer) {
	items := slices.Concat(saved, session)
	judge := NewJudge(ws)
	var cacheErr error
	for _, item := range items {
		if item.Kind == KindEnv && !item.IsManaged() && UsesCache(item.Value) {
			cacheErr = os.MkdirAll(ws.Cache, 0o700)
			break
		}
	}
	states := make([]ItemState, len(items))
	var cfg, members sandbox.Config
	cache := false
	for i, item := range items {
		if i < len(saved) && slices.ContainsFunc(session, func(override Item) bool { return SameItem(item, override) }) {
			states[i].Problem = "overridden for this session"
			continue
		}
		state := judge.JudgeItem(item, base)
		if _, explicit := base.Env[item.Name]; item.Automatic && explicit {
			state.Problem = "overridden by an explicit base setting"
		}
		if state.Problem == "" && cacheErr != nil && item.Kind == KindEnv && UsesCache(item.Value) {
			state.Problem = fmt.Sprintf("the workspace cache directory could not be created: %v", cacheErr)
		}
		states[i] = state
		if state.Problem != "" {
			continue
		}
		switch item.Kind {
		case KindRead:
			path := ExpandHome(item.Path)
			cfg.ReadPaths = append(cfg.ReadPaths, path)
			members.ReadPaths = append(members.ReadPaths, path)
		case KindWrite:
			path := ExpandHome(item.Path)
			cfg.WritablePaths = append(cfg.WritablePaths, path)
			members.WritablePaths = append(members.WritablePaths, path)
		case KindEnv:
			value, _ := judge.ItemEnvPath(item)
			cfg.Env = withEnv(cfg.Env, item.Name, value)
			if !item.IsManaged() {
				members.Env = withEnv(members.Env, item.Name, value)
			}
			cache = cache || !item.IsManaged() && UsesCache(item.Value)
		case KindPassEnv:
			cfg.PassEnv = append(cfg.PassEnv, item.Name)
			if item.Members {
				members.PassEnv = append(members.PassEnv, item.Name)
			}
		}
	}
	if cache {
		cfg.WritablePaths = append(cfg.WritablePaths, ws.Cache)
		members.WritablePaths = append(members.WritablePaths, ws.Cache)
	}
	return states, tools.SandboxLayer{Config: cfg, Members: members}
}

// JudgeItem judges one item against base: its own checks, then whether a
// credential item was allowed as one and for the workspace's origin, the
// base's denied paths, which win over an item, a base that denies every
// write, and whether a path still exists, since the sandbox drops a grant of
// a missing one.
func (j Judge) JudgeItem(item Item, base sandbox.Config) ItemState {
	credential, err := j.Check(item)
	state := ItemState{Credential: credential}
	switch {
	case err != nil:
		state.Problem = err.Error()
	case credential && !item.Credential:
		state.Problem = "it exposes a credential and was not allowed as one; allow it again to keep it"
	case credential && item.Origin != j.ws.Origin:
		state.Problem = fmt.Sprintf("it was allowed for the origin %s and the workspace's origin is now %s; allow it again to keep it", OriginName(item.Origin), OriginName(j.ws.Origin))
	case (item.Kind == KindRead || item.Kind == KindWrite) && sandbox.DeniedBy(base.DenyPaths, ExpandHome(item.Path)):
		state.Problem = "a denied path of the sandbox covers it"
	case base.DenyWrite && (item.Kind == KindWrite || item.Kind == KindEnv && (item.Automatic || UsesCache(item.Value) || strings.HasPrefix(item.Value, StateVar+"/") || strings.HasPrefix(item.Value, ConfigVar+"/"))):
		state.Problem = ProblemWritesDenied
	case item.Kind == KindRead || item.Kind == KindWrite:
		if _, err := os.Stat(ExpandHome(item.Path)); err != nil {
			state.Problem = "it does not exist"
		}
	}
	return state
}

// OriginName formats a Git origin URL for display, returning "none" when empty.
func OriginName(origin string) string {
	if origin == "" {
		return "none"
	}
	return origin
}

// UsesCache reports whether an env value points into the workspace's cache
// directory.
func UsesCache(value string) bool {
	return value == CacheVar || strings.HasPrefix(value, CacheVar+"/")
}

func withEnv(env map[string]string, name, value string) map[string]string {
	if env == nil {
		env = map[string]string{}
	}
	env[name] = value
	return env
}

// LayerGrants reports whether a layer holds anything.
func LayerGrants(layer tools.SandboxLayer) bool {
	cfg := layer.Config
	return len(cfg.ReadPaths)+len(cfg.WritablePaths)+len(cfg.Env)+len(cfg.PassEnv) > 0
}

// Notices are the startup warnings about the profile: why none of it
// applies, or which items do not.
func (s *State) Notices() []string {
	if s == nil {
		return nil
	}
	s.grantsMu.RLock()
	defer s.grantsMu.RUnlock()
	switch {
	case s.Off != "":
		return nil
	case s.ReadErr != nil:
		return []string{"sandbox profile not applied: " + s.ReadErr.Error()}
	case s.ApplyErr != nil:
		return []string{"sandbox profile not applied: the sandbox refused it: " + s.ApplyErr.Error()}
	}
	var notices []string
	listed := s.listedLocked()
	for i, state := range s.Judged {
		if state.Problem != "" && state.Problem != ProblemWritesDenied && state.Problem != ProblemAlreadyReadable {
			notices = append(notices, fmt.Sprintf("sandbox profile item %d (%s) not applied: %s", i+1, listed[i], state.Problem))
		}
	}
	return notices
}

// Summary is the profile's part of the sandbox posture.
func (s *State) Summary() string {
	if s == nil {
		return ""
	}
	s.grantsMu.RLock()
	defer s.grantsMu.RUnlock()
	listed := s.listedLocked()
	switch {
	case s.ReadErr != nil:
		return "profile unreadable"
	case len(listed) == 0:
		return ""
	case s.Off != "":
		return "profile off"
	case s.ApplyErr != nil:
		return "profile refused"
	}
	applied := 0
	for _, state := range s.Judged {
		if state.Problem == "" {
			applied++
		}
	}
	summary := fmt.Sprintf("profile: %d %s", applied, PluralWord(applied, "item", "items"))
	var notes []string
	if len(s.Session) > 0 {
		notes = append(notes, fmt.Sprintf("%d this session only", len(s.Session)))
	}
	if skipped := len(listed) - applied; skipped > 0 {
		notes = append(notes, fmt.Sprintf("%d not applied", skipped))
	}
	if len(notes) > 0 {
		summary += " (" + strings.Join(notes, ", ") + ")"
	}
	return summary
}

// GrantedPaths lists the read and write paths the profile applies, spelled
// from the home directory, for the model's note on what it may reach.
func (s *State) GrantedPaths() (reads, writes []string) {
	if s == nil {
		return nil, nil
	}
	s.grantsMu.RLock()
	defer s.grantsMu.RUnlock()
	if s.ReadErr != nil || s.Off != "" || s.ApplyErr != nil {
		return nil, nil
	}
	listed := s.listedLocked()
	for i, state := range s.Judged {
		if state.Problem != "" {
			continue
		}
		switch item := listed[i]; item.Kind {
		case KindRead:
			reads = append(reads, HomeRelativePath(ExpandHome(item.Path)))
		case KindWrite:
			writes = append(writes, HomeRelativePath(ExpandHome(item.Path)))
		}
	}
	return reads, writes
}

// PluralWord returns one when n == 1 and many otherwise.
func PluralWord(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
