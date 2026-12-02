package swarm

import (
	"context"
	"errors"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/internal/ids"
	"github.com/alexschlessinger/pollytool/sessions"
	swarmpub "github.com/alexschlessinger/pollytool/swarm/internal/publications"
	"github.com/alexschlessinger/pollytool/tools"
)

// Publication kinds retain their original default scopes: findings are local
// to a run; host facts are machine-wide. Explicit workspace/snapshot findings
// also reach the parent, without becoming evidence for later runs' workers.
const (
	PublicationKindFinding = swarmpub.KindFinding
	PublicationKindHost    = swarmpub.KindHost

	PublicationScopeRun       = swarmpub.ScopeRun
	PublicationScopeMachine   = swarmpub.ScopeMachine
	PublicationScopeWorkspace = swarmpub.ScopeWorkspace
	PublicationScopeSnapshot  = swarmpub.ScopeSnapshot

	publicationDigestBytes    = swarmpub.DigestBytes
	publicationMaxFiles       = swarmpub.MaxFiles
	publicationFileBytes      = swarmpub.FileBytes
	publicationTotalFileBytes = swarmpub.TotalFileBytes
	memberPublicationPreamble = swarmpub.MemberPreamble
	parentPublicationPreamble = swarmpub.ParentPreamble
)

func publicationKind(p *Publication) string      { return swarmpub.Kind(p) }
func publicationScope(p *Publication) string     { return swarmpub.Scope(p) }
func publicationPreamble(parent bool) string     { return swarmpub.Preamble(parent) }
func activePublications(s *State) []*Publication { return swarmpub.Active(s) }
func currentPublications(s *State) []*Publication {
	return swarmpub.Current(s)
}
func visiblePublications(s *State, run string, hostOnly bool) []*Publication {
	return swarmpub.Visible(s, run, hostOnly)
}
func publicationMark(s *State, reader string) PublicationMark {
	return swarmpub.Mark(s, reader)
}
func advancePublicationMark(s *State, reader string, p *Publication) error {
	return swarmpub.AdvanceMark(s, reader, p)
}
func pendingPublications(s *State, reader, run string) []*Publication {
	return swarmpub.Pending(s, reader, run)
}
func memberRun(s *State, m *Member) string { return swarmpub.MemberRun(s, m) }
func publicationReaders(s *State, p *Publication) []string {
	return swarmpub.Readers(s, p)
}
func admittedPublicationText(s *State, p *Publication) string {
	return swarmpub.AdmittedText(s, p)
}
func samePublicationFact(s *State, a, b *Publication) bool {
	return swarmpub.SameFact(s, a, b)
}
func newPublicationConfirmationIndex(s *State) swarmpub.ConfirmationIndex {
	return swarmpub.NewConfirmationIndex(s)
}
func publicationConfirmations(s *State, id string) []string {
	return swarmpub.Confirmations(s, id)
}
func capturePublicationFiles(ctx context.Context, registry *tools.ToolRegistry, store artifacts.Store, args tools.Args) ([]artifacts.Ref, error) {
	return swarmpub.CaptureFiles(ctx, registry, store, args)
}

// publicationsOperation is the workflow host's reading of publications: what
// an agent of the workflow's run can read, or one kind of it, so a script
// can put host facts into the briefs it writes.
func (r *Runtime) publicationsOperation(ctx context.Context, controller, kind string) (any, error) {
	switch kind {
	case "", PublicationKindFinding, PublicationKindHost:
	default:
		return nil, fail("invalid_args", "kind must be finding or host")
	}
	s, err := r.read(ctx)
	if err != nil {
		return nil, err
	}
	// The workflow's own run: a paused run of an earlier turn can still
	// exist beside it, so the runs are not searched.
	run := ""
	if w := s.Workflows[controller]; w != nil {
		run = w.Run
	}
	items := []any{}
	visible := visiblePublications(s, run, kind == PublicationKindHost)
	if len(visible) == 0 {
		return items, nil
	}
	confs := newPublicationConfirmationIndex(s)
	for _, p := range visible {
		if kind == PublicationKindFinding && publicationKind(p) != PublicationKindFinding {
			continue
		}
		items = append(items, presentPublicationWith(s, p, confs.Confirmations(s, p)))
	}
	return items, nil
}

func (r *Runtime) Publish(ctx context.Context, actor string, p Publication) (*Publication, error) {
	var result *Publication
	if err := r.prepare(ctx); err != nil {
		return nil, err
	}
	err := r.editOn(ctx, r.parent, func(raw *sessions.CoordinationState, s *State) error {
		if err := member(s, r.ID, actor); err != nil {
			return err
		}
		switch p.Kind {
		case "", PublicationKindFinding, PublicationKindHost:
		default:
			return fail("invalid_args", "kind must be finding or host")
		}
		if p.Supersedes != "" {
			old := s.Publications[p.Supersedes]
			if old == nil || old.Author != actor {
				return errors.New("only the author may supersede a publication")
			}
			// A correction keeps its predecessor's readers unless it says otherwise.
			if p.Kind == "" {
				p.Kind = old.Kind
			}
			if p.Scope == "" {
				p.Scope = old.Scope
			}
			if p.Key == "" {
				p.Key = old.Key
			}
			if p.Snapshot == "" && publicationScope(old) == PublicationScopeSnapshot {
				p.Snapshot = old.Snapshot
			}
		}
		if p.Kind == PublicationKindFinding {
			p.Kind = ""
		}
		if p.Snapshot != "" && s.Snapshots[p.Snapshot] == nil {
			return unavailableWorkspace()
		}
		p.ID = ids.New()
		p.Author = actor
		p.Run = r.currentRun(s).ID
		// A resumed member may still belong to an earlier run.
		if m := s.Members[actor]; m != nil && memberRun(s, m) != "" {
			p.Run = memberRun(s, m)
		}
		if err := swarmpub.PrepareScope(s, actor, &p, unavailableWorkspace); err != nil {
			return err
		}
		p.Posted = time.Now().UTC()
		p.DuplicateOf = ""
		p.AdmittedTo = nil
		if p.Key != "" && p.Supersedes == "" {
			for _, old := range currentPublications(s) {
				if samePublicationFact(s, old, &p) {
					p.DuplicateOf = old.ID
					break
				}
			}
		}
		put(s, "publication", &s.Publications, p.ID, &p)
		result = &p
		raw.PinOwner = actor
		for _, ref := range p.Artifacts {
			raw.Pins = append(raw.Pins, ref.ID)
		}
		return nil
	})
	if err == nil {
		r.changed()
	}
	return result, err
}
