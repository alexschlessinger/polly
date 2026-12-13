package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/sandboxprofile"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

// /sandbox try runs a command as a sandbox trial (ToolRegistry.RunTrial) and
// proposes a profile item for each path the sandbox denied it. The user
// ticks what to allow, runs the command again with the ticked items, and
// allows them for the workspace or for this session alone. The rules of
// /sandbox allow judge every proposal, and every proposal starts unticked:
// the command is the workspace's own code, which can draw a denial of any
// path on purpose, so what a trial saw is evidence for the user to weigh,
// never a grant.

const (
	// sandboxTryTimeout bounds one trial.
	sandboxTryTimeout = 10 * time.Minute
	// sandboxTryGroupReads is how many denied reads inside one program's
	// directory make a single read proposal for the directory.
	sandboxTryGroupReads = 4
	// sandboxTryEvidence bounds the denied paths a proposal keeps to show.
	sandboxTryEvidence = 5
	// sandboxTryRows bounds the proposals one run lists.
	sandboxTryRows = 200
	// sandboxTryOffered bounds the failed commands /sandbox try offers.
	sandboxTryOffered = 20
)

// sandboxTry is one /sandbox try run: the command, the trials run so far, and
// what they proposed, with the user's ticks.
type SandboxTry struct {
	Command  string
	registry *tools.ToolRegistry
	Profile  *sandboxprofile.State
	// run runs one trial: the registry's RunTrial, or a stand-in in tests.
	Run func(ctx context.Context, command string, candidate sandbox.Config) (tools.TrialResult, error)
	// home is the canonical home directory and shared the directories in it
	// that programs of every kind keep their own directory in.
	home   string
	shared []sandbox.SharedHomeDir
	Trials []sandboxTrial
	Rows   []*SandboxProposal
	// unlisted counts the denials past sandboxTryRows.
	unlisted int
	// proposed marks the review of a model's proposal for /sandbox-init, which
	// the user's answers name as sandbox setup.
	Proposed bool
}

// name is what the run's messages call it.
func (t *SandboxTry) Name() string {
	if t.Proposed {
		return "sandbox setup"
	}
	return "sandbox try"
}

// sandboxTrial is what one trial saw.
type sandboxTrial struct {
	Result  tools.TrialResult
	elapsed time.Duration
	// tried is how many ticked items the trial ran with.
	Tried int
}

// sandboxProposal is one row of a review: an item that could be allowed,
// or a denial nothing can be proposed for, which says why.
type SandboxProposal struct {
	// kind is a profile item's kind, or "network". path is a read or write
	// item's, an env item's value resolved, or the denied address.
	Kind string
	Path string
	// resolved is the path the review judged, including existing symlinks.
	// A later judgment may not silently substitute a different target.
	resolved string
	// name and value are an env or passenv item's, and members marks a
	// passenv item for swarm members too.
	Name, value string
	members     bool
	// reason is the model's, for an item /sandbox-init's model suggested: shown
	// to the user as the model's words, never trusted.
	Reason string
	// refused says why the row cannot be allowed, and such a row is never
	// ticked: the rules of /sandbox allow refuse its item, or, with none
	// set, no item of a profile could cover the denial at all.
	Refused    string
	none       bool
	Credential bool
	// create marks a write whose directory does not exist. The sandbox drops
	// a grant of a missing path, so polly creates it, 0700, when the item is
	// tried or allowed.
	create bool
	Ticked bool
	// The evidence: the denied paths the row covers, how many reports, the
	// process, the first and last trial that saw it, and whether the command
	// wrote there and the sandbox threw the writes away (Linux).
	denied              []string
	reports             int
	process             string
	firstSeen, LastSeen int
	discarded           bool
	// tried is the last trial that ran with the item ticked; cleared is set
	// when that trial saw no denial the item covers.
	Tried   int
	Cleared bool
}

// newSandboxTry starts a /sandbox try run in the session state holds.
func NewSandboxTry(state *ConversationState, command string) (*SandboxTry, error) {
	if err := SandboxTryReady(state); err != nil {
		return nil, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("resolve home directory: %w", err)
	}
	home = sandboxprofile.CanonicalPath(home)
	return &SandboxTry{
		Command:  command,
		registry: state.ToolRegistry,
		Profile:  state.SandboxProfile,
		Run:      state.ToolRegistry.RunTrial,
		home:     home,
		shared:   sandbox.SharedHomeDirs(home),
	}, nil
}

// sandboxOffHint says how to get a sandbox when a launch has none:
// sandboxing is opt-in, so the usual cause is that nothing asked for it, and
// only a later launch can be sandboxed.
const SandboxOffHint = "relaunch with --sandbox default, or choose a sandbox in /setup to sandbox later launches"

// errSandboxOff is why a launch without a sandbox cannot run trials.
var errSandboxOff = errors.New("the sandbox is off for this launch, so there is nothing to try; " + SandboxOffHint)

// sandboxTryReady says why the session state holds cannot run trials, nil
// when it can.
func SandboxTryReady(state *ConversationState) error {
	if state == nil || state.SandboxProfile == nil || state.ToolRegistry == nil {
		return errSandboxOff
	}
	if state.SandboxProfile.ReadErr != nil {
		return fmt.Errorf("the workspace profile could not be read: %w", state.SandboxProfile.ReadErr)
	}
	if _, active, err := state.ToolRegistry.BaseSandboxPolicy(); err != nil {
		return err
	} else if !active {
		return errSandboxOff
	}
	return nil
}

// programDir is the directory a grant for a denied path names, and whether
// a program would keep a directory of its own there. Outside the home
// directory it is the path itself. Inside it, it is the entry directly below
// the directory holding the path, the home directory or one of its shared
// directories (sandbox.SharedHomeDirs): a program's own directory, such as
// ~/.cache/go-build for a file deep inside it, or ~/.npm for one of npm's.
// A grant never names a shared directory whole. why says when there is
// none: the path is the home directory or a shared directory.
func (t *SandboxTry) programDir(path string) (dir string, programDirs bool, why string) {
	path = filepath.Clean(path)
	if t.home == "" || !sandbox.PathWithin(path, t.home) {
		return path, false, ""
	}
	if path == t.home {
		return "", false, "it is the home directory itself; the command's output may say what it wanted there"
	}
	holder := sandbox.SharedHomeDir{Path: t.home}
	for _, shared := range t.shared {
		if shared.Path == path {
			return "", false, "it holds every program's files, and a grant names one program's directory inside it"
		}
		if sandbox.PathWithin(path, shared.Path) && len(shared.Path) > len(holder.Path) {
			holder = shared
		}
	}
	rel, err := filepath.Rel(holder.Path, path)
	if err != nil {
		return path, false, ""
	}
	first, _, _ := strings.Cut(rel, string(filepath.Separator))
	return filepath.Join(holder.Path, first), holder.ProgramDirs, ""
}

// candidate is the policy the ticked rows add to a trial, and those rows.
func (t *SandboxTry) candidate() (sandbox.Config, []*SandboxProposal) {
	var cfg sandbox.Config
	var ticked []*SandboxProposal
	cache := false
	for _, p := range t.Rows {
		if !p.Ticked || p.Refused != "" {
			continue
		}
		ticked = append(ticked, p)
		switch p.Kind {
		case sandboxprofile.KindRead:
			cfg.ReadPaths = append(cfg.ReadPaths, p.Path)
		case sandboxprofile.KindWrite:
			cfg.WritablePaths = append(cfg.WritablePaths, p.Path)
		case sandboxprofile.KindEnv:
			if cfg.Env == nil {
				cfg.Env = map[string]string{}
			}
			cfg.Env[p.Name] = p.Path
			cache = cache || sandboxprofile.UsesCache(p.value)
		case sandboxprofile.KindPassEnv:
			cfg.PassEnv = append(cfg.PassEnv, p.Name)
		}
	}
	if cache {
		cfg.WritablePaths = append(cfg.WritablePaths, t.Profile.WS.Cache)
	}
	return cfg, ticked
}

// ticked counts the ticked rows.
func (t *SandboxTry) Ticked() int {
	_, ticked := t.candidate()
	return len(ticked)
}

// prepare makes ready the ticked rows a trial or an allow is about to use.
// It judges each again, since what a path names may have changed since the
// trial that proposed it, creates the missing directories of those that
// pass, and judges those once more for what they now name. A row the rules
// now refuse is unticked and returned.
func (t *SandboxTry) Prepare() ([]*SandboxProposal, error) {
	judge, base := t.judge()
	_, ticked := t.candidate()
	var dropped []*SandboxProposal
	for _, p := range ticked {
		t.judgeRow(p, judge, base, sandbox.Denial{})
		if p.Refused == "" && p.create {
			if err := os.MkdirAll(p.Path, 0o700); err != nil {
				return dropped, fmt.Errorf("create %s: %w", sandboxprofile.HomeRelativePath(p.Path), err)
			}
			t.judgeRow(p, judge, base, sandbox.Denial{})
		}
		if p.Refused == "" && p.Kind == sandboxprofile.KindEnv && sandboxprofile.UsesCache(p.value) {
			// The sandbox drops a grant of a missing path, and the profile
			// creates the cache directory the same way when it loads.
			if err := os.MkdirAll(t.Profile.WS.Cache, 0o700); err != nil {
				return dropped, fmt.Errorf("create the workspace cache directory: %w", err)
			}
		}
		if p.Refused != "" {
			p.Ticked = false
			dropped = append(dropped, p)
		}
	}
	return dropped, nil
}

// judge returns the rules the rows are judged by and the base policy their
// grants would merge over.
func (t *SandboxTry) judge() (sandboxprofile.Judge, sandbox.Config) {
	base, _, _ := t.registry.BaseSandboxPolicy()
	return sandboxprofile.NewJudge(t.Profile.WS), base
}

// trial runs the command with the ticked rows and records what the sandbox
// denied it. It returns the rows it unticked because the rules now refuse
// them. A command that fails is a result; an error means it could not run.
func (t *SandboxTry) Trial(ctx context.Context) ([]*SandboxProposal, error) {
	dropped, err := t.Prepare()
	if err != nil {
		return dropped, err
	}
	candidate, ticked := t.candidate()
	ctx, cancel := context.WithTimeout(ctx, sandboxTryTimeout)
	defer cancel()
	start := time.Now()
	result, err := t.Run(ctx, t.Command, candidate)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return dropped, fmt.Errorf("the trial ran past %s and was stopped", sandboxTryTimeout)
		}
		return dropped, err
	}
	n := len(t.Trials) + 1
	t.Trials = append(t.Trials, sandboxTrial{Result: result, elapsed: time.Since(start), Tried: len(ticked)})
	for _, p := range ticked {
		// A trial clears a path's row by not denying it again; nothing it
		// sees speaks for a variable.
		p.Tried, p.Cleared = n, p.Kind == sandboxprofile.KindRead || p.Kind == sandboxprofile.KindWrite
	}
	t.record(n, result)
	return dropped, nil
}

// record takes in trial n's denials: each lands on the row for the grant
// that would cover it, a new row when none does yet. Reads keep their own
// path, since a program reads a file of configuration where it writes a
// whole directory, until several fall in one program's directory. A ticked
// row the trial saw again is not cleared.
func (t *SandboxTry) record(n int, result tools.TrialResult) {
	judge, base := t.judge()
	reads := make(map[string][]sandbox.Denial)
	var order []string
	for _, d := range result.Observation.Denials {
		kind, path, programDirs, none := t.target(d)
		if kind == sandboxprofile.KindRead && none == "" && path != filepath.Clean(d.Path) {
			if _, ok := reads[path]; !ok {
				order = append(order, path)
			}
			reads[path] = append(reads[path], d)
			continue
		}
		t.saw(n, kind, path, programDirs, none, d, judge, base)
	}
	for _, dir := range order {
		denials := reads[dir]
		distinct := make(map[string]bool)
		for _, d := range denials {
			distinct[filepath.Clean(d.Path)] = true
		}
		if len(distinct) < sandboxTryGroupReads && t.find(sandboxprofile.KindRead, dir) == nil {
			for _, d := range denials {
				t.saw(n, sandboxprofile.KindRead, filepath.Clean(d.Path), false, "", d, judge, base)
			}
			continue
		}
		for _, d := range denials {
			t.saw(n, sandboxprofile.KindRead, dir, false, "", d, judge, base)
		}
		// The reads the directory's row now covers go, unless ticked.
		t.Rows = slices.DeleteFunc(t.Rows, func(p *SandboxProposal) bool {
			return p.Kind == sandboxprofile.KindRead && !p.Ticked && p.Path != dir && sandbox.PathWithin(p.Path, dir)
		})
	}
}

// saw notes denial d of trial n on the row for kind and path, adding the
// row when there is none yet: judged, or with none, the reason no item can
// cover the denial.
func (t *SandboxTry) saw(n int, kind, path string, programDirs bool, none string, d sandbox.Denial, judge sandboxprofile.Judge, base sandbox.Config) {
	p := t.find(kind, path)
	if p == nil {
		if len(t.Rows) >= sandboxTryRows {
			t.unlisted++
			return
		}
		p = &SandboxProposal{Kind: kind, Path: path, Refused: none, none: none != ""}
		if none == "" {
			t.judgeRow(p, judge, base, d)
			if p.Kind == sandboxprofile.KindWrite && p.create && !programDirs && filepath.Clean(d.Path) == path && !d.Directory && d.Process != "mkdir" {
				// Nothing tells whether the command meant a file or a
				// directory here, and outside the directories programs keep
				// their own in, a file is as likely.
				p.create = false
				p.Refused = "it does not exist, and the trial cannot tell whether the command meant a file or a directory: create it, then try again"
			}
		}
		t.Rows = append(t.Rows, p)
	}
	if p.firstSeen == 0 {
		p.firstSeen = n
	}
	p.LastSeen = n
	p.reports += max(1, d.Count)
	p.discarded = p.discarded || d.Discarded
	if p.process == "" {
		p.process = d.Process
	}
	if clean := filepath.Clean(d.Path); !slices.Contains(p.denied, clean) && len(p.denied) < sandboxTryEvidence {
		p.denied = append(p.denied, clean)
	}
	p.Cleared = false
}

func (t *SandboxTry) find(kind, path string) *SandboxProposal {
	for _, p := range t.Rows {
		if p.Kind == kind && p.Path == path {
			return p
		}
	}
	return nil
}

// target is the row a denial belongs to: the kind of item, the path its
// grant would name (for reads, the program directory the caller groups
// them by), whether a program keeps a directory of its own there, and why
// no item can cover the denial, when none can.
func (t *SandboxTry) target(d sandbox.Denial) (kind, path string, programDirs bool, none string) {
	if d.Access == sandbox.AccessNetwork {
		if filepath.IsAbs(d.Path) {
			return "network", d.Path, false, "a profile grants no Unix sockets; the ssh preset passes the SSH agent's"
		}
		return "network", d.Path, false, "the --sandbox preset keeps the network off, and a profile does not turn it on"
	}
	kind = sandboxprofile.KindRead
	if d.Access == sandbox.AccessWrite {
		kind = sandboxprofile.KindWrite
	}
	if d.Cause == sandbox.CauseUnexplained {
		return kind, filepath.Clean(d.Path), false, "the policy polly knows allows it, so the platform refused it for a reason polly does not model"
	}
	dir, programDirs, why := t.programDir(d.Path)
	if why != "" {
		return kind, filepath.Clean(d.Path), false, why
	}
	return kind, dir, programDirs, ""
}

// judgeRow judges a row by the rules of /sandbox allow against base, and
// decides whether its path exists or polly creates it. d is the denial that
// proposed the row, the zero Denial when judging it again.
func (t *SandboxTry) judgeRow(p *SandboxProposal, judge sandboxprofile.Judge, base sandbox.Config, d sandbox.Denial) {
	paths := p.Kind == sandboxprofile.KindRead || p.Kind == sandboxprofile.KindWrite
	credential, err := judge.Check(p.item())
	resolved := ""
	if paths {
		resolved = sandboxprofile.CanonicalPath(p.Path)
	}
	changed := p.resolved != "" && (p.resolved != resolved || p.Credential != credential)
	p.Credential = credential
	switch {
	case err != nil:
		p.Refused = err.Error()
	case changed:
		p.Refused = "the path or its credential status changed since it was proposed; start a new review"
	case paths && sandbox.DeniedBy(base.DenyPaths, p.Path):
		p.Refused = "a denied path of the sandbox covers it"
	case base.DenyWrite && (p.Kind == sandboxprofile.KindWrite || p.Kind == sandboxprofile.KindEnv && sandboxprofile.UsesCache(p.value)):
		p.Refused = sandboxprofile.ProblemWritesDenied
	}
	if p.Refused != "" {
		return
	}
	if !paths {
		return
	}
	p.resolved = resolved
	info, err := os.Stat(p.Path)
	create := p.create
	p.create = false
	switch {
	case err == nil:
		if p.Kind == sandboxprofile.KindWrite && info.IsDir() {
			if err := judge.CheckNewWrite(p.Path); err != nil {
				p.Refused = err.Error()
			}
		}
	case !errors.Is(err, fs.ErrNotExist):
		p.Refused = err.Error()
	case create:
		p.create = true
	case p.Kind == sandboxprofile.KindRead:
		p.Refused = "it does not exist now"
	case !sandbox.PathWithin(p.Path, t.home):
		p.Refused = "it does not exist, and polly creates directories only in the home directory"
	case d.Discarded && !d.Directory && filepath.Clean(d.Path) == p.Path:
		p.Refused = "it does not exist, and the command wrote a file there, which polly does not create: create it, then try again"
	default:
		p.create = true
	}
}

// toggle ticks or unticks row i and says why when it cannot.
func (t *SandboxTry) Toggle(i int) error {
	if i < 0 || i >= len(t.Rows) {
		return fmt.Errorf("there is no row %d", i+1)
	}
	p := t.Rows[i]
	if p.Refused != "" {
		return fmt.Errorf("%s cannot be allowed: %s", p.Label(), p.Refused)
	}
	p.Ticked = !p.Ticked
	return nil
}

// tickReads ticks every read row that exposes no credential, which each
// need a tick of their own, and reports how many it ticked.
func (t *SandboxTry) TickReads() int {
	n := 0
	for _, p := range t.Rows {
		if p.Kind == sandboxprofile.KindRead && p.Refused == "" && !p.Credential && !p.Ticked {
			p.Ticked = true
			n++
		}
	}
	return n
}

// allow applies the ticked rows by the rules of /sandbox allow: saved to the
// profile file when save is set, else for this session alone. It returns
// the lines that report it.
func (t *SandboxTry) Allow(save bool) ([]string, error) {
	if t.Ticked() == 0 {
		return nil, errors.New("nothing is ticked")
	}
	if !save && t.Profile.Off != "" {
		return nil, fmt.Errorf("the workspace profile is off this launch (%s), so nothing applies to this session; save to the profile for later launches instead", t.Profile.Off)
	}
	dropped, err := t.Prepare()
	if err != nil {
		return nil, err
	}
	var lines []string
	for _, p := range dropped {
		lines = append(lines, fmt.Sprintf("%s: %s refused: %s", t.Name(), p.Label(), p.Refused))
	}
	var items []sandboxprofile.Item
	_, ticked := t.candidate()
	for _, p := range ticked {
		item := p.item()
		if p.Credential {
			item.Credential, item.Origin = true, t.Profile.WS.Origin
		}
		items = append(items, item)
	}
	if len(items) == 0 {
		return lines, nil
	}
	add := func(current []sandboxprofile.Item) []sandboxprofile.Item {
		for _, item := range items {
			if i := slices.IndexFunc(current, func(c sandboxprofile.Item) bool { return sandboxprofile.SameItem(c, item) }); i >= 0 {
				current[i] = item
			} else {
				current = append(current, item)
			}
		}
		return current
	}
	where := "for this session only"
	if save {
		err = t.Profile.Update(t.registry, add, func(session []sandboxprofile.Item) []sandboxprofile.Item {
			return slices.DeleteFunc(session, func(held sandboxprofile.Item) bool {
				return slices.ContainsFunc(items, func(saved sandboxprofile.Item) bool { return sandboxprofile.SameItem(saved, held) })
			})
		})
		where = "and saved to the workspace profile"
	} else {
		err = t.Profile.Update(t.registry, nil, add)
	}
	if err != nil {
		return lines, err
	}
	names := make([]string, len(items))
	for i, item := range items {
		names[i] = item.String()
	}
	lines = append(lines, fmt.Sprintf("sandbox profile: allowed %s %s", strings.Join(names, ", "), where))
	for _, item := range items {
		state := t.Profile.StateOf(item)
		switch {
		case state.Problem != "":
			lines = append(lines, fmt.Sprintf("  %s does not apply: %s", item, state.Problem))
		case item.Credential && item.Kind == sandboxprofile.KindPassEnv:
			lines = append(lines, fmt.Sprintf("  %s is a credential: sandboxed commands%s see it while the workspace's origin stays %s", item, MembersToo(item), sandboxprofile.OriginName(item.Origin)))
		case item.Credential:
			lines = append(lines, fmt.Sprintf("  %s is a credential: sandboxed commands read it while the workspace's origin stays %s", item, sandboxprofile.OriginName(item.Origin)))
		}
	}
	if save && t.Profile.Off != "" {
		lines = append(lines, "  it applies from the next launch: this one runs with "+t.Profile.Off)
	}
	return lines, nil
}

// label names a row the way /sandbox allow takes it.
func (p *SandboxProposal) Label() string {
	return p.Kind + " " + p.Subject()
}

// subject is what a row's item names after its kind: the path, the variable
// and its value, or the variable passed.
func (p *SandboxProposal) Subject() string {
	switch p.Kind {
	case sandboxprofile.KindEnv:
		return p.Name + "=" + p.value
	case sandboxprofile.KindPassEnv:
		if p.members {
			return p.Name + " --members"
		}
		return p.Name
	}
	return sandboxprofile.HomeRelativePath(p.Path)
}

// item is the profile item the row would allow.
func (p *SandboxProposal) item() sandboxprofile.Item {
	switch p.Kind {
	case sandboxprofile.KindEnv:
		return sandboxprofile.Item{Kind: p.Kind, Name: p.Name, Value: p.value}
	case sandboxprofile.KindPassEnv:
		return sandboxprofile.Item{Kind: p.Kind, Name: p.Name, Members: p.members}
	}
	return sandboxprofile.Item{Kind: p.Kind, Path: sandboxprofile.HomeRelativePath(p.Path)}
}

// badge is the short note a row carries after its path: what the last
// trial with it saw, and what allowing it would be.
func (p *SandboxProposal) Badge() string {
	switch {
	case p.none:
		return "not proposed"
	case p.Refused != "":
		return "refused"
	}
	var parts []string
	switch {
	case p.Tried > 0 && p.Tried == p.LastSeen:
		parts = append(parts, "still denied")
	case p.Cleared:
		parts = append(parts, "✓ cleared")
	}
	switch {
	case p.Credential:
		parts = append(parts, "credential")
	case p.create:
		parts = append(parts, "new directory")
	}
	return strings.Join(parts, " · ")
}

// details explains a row: what the trials saw, what allowing it would do,
// and why it cannot be allowed when it cannot. They are polly's words; the
// model's reason for a row it suggested is shown apart (reasonLine).
func (p *SandboxProposal) Details() []string {
	var lines []string
	switch {
	case p.Kind == sandboxprofile.KindEnv && p.Refused == "":
		lines = append(lines, fmt.Sprintf("Sandboxed commands get %s set to %s.", p.Name, sandboxprofile.HomeRelativePath(p.Path)))
	case p.Kind == sandboxprofile.KindPassEnv && p.Refused == "":
		if _, set := os.LookupEnv(p.Name); !set {
			lines = append(lines, fmt.Sprintf("%s is not set in polly's environment now, so this passes nothing until it is.", p.Name))
		}
	}
	switch {
	case p.reports == 0:
	case p.discarded:
		lines = append(lines, fmt.Sprintf("The command wrote %d %s here in trial %d; they succeeded into the sandbox's private home and were thrown away when it ended.", p.reports, turnui.PluralWord(p.reports, "entry", "entries"), p.LastSeen))
	default:
		seen := fmt.Sprintf("Denied %d× in trial %d", p.reports, p.LastSeen)
		if p.firstSeen != p.LastSeen {
			seen = fmt.Sprintf("Denied %d× in trials %d–%d", p.reports, p.firstSeen, p.LastSeen)
		}
		if p.process != "" {
			seen += " (" + p.process + ")"
		}
		if len(p.denied) > 1 || len(p.denied) == 1 && p.denied[0] != p.Path {
			shown := make([]string, len(p.denied))
			for i, path := range p.denied {
				shown[i] = sandboxprofile.HomeRelativePath(path)
			}
			seen += ": " + strings.Join(shown, ", ")
			if len(p.denied) == sandboxTryEvidence {
				seen += ", …"
			}
		}
		lines = append(lines, seen+".")
	}
	switch {
	case p.Tried > 0 && p.Tried == p.LastSeen:
		lines = append(lines, fmt.Sprintf("Still denied in trial %d, which ran with it allowed.", p.Tried))
	case p.Cleared:
		lines = append(lines, fmt.Sprintf("Not denied in trial %d, which ran with it allowed.", p.Tried))
	}
	switch {
	case p.none:
		lines = append(lines, "Nothing to propose: "+p.Refused+".")
	case p.Refused != "":
		lines = append(lines, "Cannot be allowed: "+p.Refused+".")
	case p.Credential:
		lines = append(lines, "A credential: sandboxed commands could read it and, with the network on, send it anywhere. It needs a tick of its own.")
	case p.Kind == sandboxprofile.KindWrite:
		lines = append(lines, "Sandboxed commands could change anything kept here, including what the host later runs from it.")
	}
	if p.create {
		lines = append(lines, "It does not exist: polly creates it (mode 0700) when you try or allow it.")
	}
	return lines
}

// reasonLine is the model's reason for a row it suggested, "" for others.
func (p *SandboxProposal) ReasonLine() string {
	if p.Reason == "" {
		return ""
	}
	return "The model's reason: " + p.Reason
}

// summary is a trial's one-line result.
func (t *sandboxTrial) Summary(n int) string {
	line := fmt.Sprintf("trial %d · exit %d · %s", n, t.Result.ExitCode, t.elapsed.Round(100*time.Millisecond))
	if t.Tried > 0 {
		line += fmt.Sprintf(" · with %d %s", t.Tried, turnui.PluralWord(t.Tried, "item", "items"))
	}
	denied := len(t.Result.Observation.Denials)
	return line + fmt.Sprintf(" · %d %s", denied, turnui.PluralWord(denied, "denial", "denials"))
}

// notes are what a trial's observation says about itself: why it saw
// nothing, what it cannot see, and when it saw more than it lists.
func (t *SandboxTry) Notes() []string {
	if len(t.Trials) == 0 {
		return nil
	}
	obs := t.Trials[len(t.Trials)-1].Result.Observation
	var notes []string
	if obs.Incomplete != "" {
		notes = append(notes, "Denials were not all seen: "+obs.Incomplete+".")
	}
	if obs.Limit != "" {
		notes = append(notes, obs.Limit+".")
	}
	if obs.Truncated || t.unlisted > 0 {
		notes = append(notes, "The command drew more denials than are listed.")
	}
	return notes
}

// recentFailedCommands lists the session's bash commands that exited with a
// failure, the latest first, each once, at most sandboxTryOffered.
func RecentFailedCommands(ctx context.Context, state *ConversationState) ([]string, error) {
	if state == nil || state.Session == nil {
		return nil, nil
	}
	history, err := state.Session.GetHistory(ctx)
	if err != nil {
		return nil, err
	}
	commands := make(map[string]string)
	var failed []string
	for _, msg := range history {
		for _, call := range msg.ToolCalls {
			if call.Name != "bash" {
				continue
			}
			var args struct {
				Command string `json:"command"`
			}
			if json.Unmarshal([]byte(call.Arguments), &args) == nil && strings.TrimSpace(args.Command) != "" {
				commands[call.ID] = args.Command
			}
		}
		if msg.Role == messages.MessageRoleTool {
			if command, ok := commands[msg.ToolCallID]; ok && turnui.ExitCodeFromResult(msg) > 0 {
				failed = append(failed, command)
			}
		}
	}
	var offered []string
	for i := len(failed) - 1; i >= 0 && len(offered) < sandboxTryOffered; i-- {
		if !slices.Contains(offered, failed[i]) {
			offered = append(offered, failed[i])
		}
	}
	return offered, nil
}

func MembersToo(item sandboxprofile.Item) string {
	if item.Members {
		return " and swarm members"
	}
	return ""
}
