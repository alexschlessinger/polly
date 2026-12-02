package sessions

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// PlanSession is the optional capability of a leased session that owns one
// plan. No operation starts work. Only a true result from AcceptPlan authorizes
// the accepting caller to start a new implementation turn.
type PlanSession interface {
	GetPlan(context.Context) (*Plan, error) // nil, nil when there is no plan
	StartPlan(ctx context.Context, path, base string) error
	ExitPlan(context.Context) error
	AcceptPlan(ctx context.Context, reviewedRevision, currentText string) (bool, error)
}

// Plan is a detached, consistent read of the plan and its progress. Path and
// Base identify the editable draft, but are never read to restore an accepted
// plan. Revision and Snapshot are set only at acceptance.
type Plan struct {
	Mode               PlanMode
	Path, Base         string
	Revision, Snapshot string
	Todos              []PlanTodo // Only initialized plan-linked items, in step order.
}

type PlanMode string

const (
	PlanDraft    PlanMode = "draft"
	PlanExited   PlanMode = "exited"
	PlanAccepted PlanMode = "accepted"
)

var ErrPlanRevision = errors.New("plan revision changed; review the current plan")

// Use a versioned migration: an older binary that does not enforce planning
// permissions must not silently resume a draft.
func applySchemaV10(ctx context.Context, conn *sql.Conn) error {
	return execAll(ctx, conn,
		`CREATE TABLE IF NOT EXISTS session_plans (
			session_id BLOB PRIMARY KEY NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
			mode TEXT NOT NULL CHECK(mode IN ('draft','exited','accepted')),
			path TEXT NOT NULL CHECK(length(path)>0), base TEXT NOT NULL,
			revision TEXT NOT NULL, snapshot TEXT NOT NULL,
			CHECK((mode='accepted' AND length(revision)=64 AND length(snapshot)>0) OR
			      (mode!='accepted' AND revision='' AND snapshot=''))
		) STRICT, WITHOUT ROWID`,
		`CREATE TABLE IF NOT EXISTS plan_todos (
			session_id BLOB NOT NULL REFERENCES session_plans(session_id) ON DELETE CASCADE,
			number INTEGER NOT NULL CHECK(number>0), text TEXT NOT NULL CHECK(length(text)>0),
			state TEXT NOT NULL CHECK(state IN ('pending','active','blocked','done')),
			reason TEXT NOT NULL CHECK((state='blocked')=(length(reason)>0)),
			PRIMARY KEY(session_id,number)
		) STRICT, WITHOUT ROWID`,
	)
}

func (s *sqliteSession) GetPlan(ctx context.Context) (*Plan, error) {
	var out *Plan
	err := s.leasedRead(ctx, func(ctx context.Context, conn *sql.Conn) error {
		var plan Plan
		err := conn.QueryRowContext(ctx, `SELECT mode,path,base,revision,snapshot FROM session_plans WHERE session_id=?`, s.id).
			Scan(&plan.Mode, &plan.Path, &plan.Base, &plan.Revision, &plan.Snapshot)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out = &plan
		if plan.Mode != PlanAccepted {
			return nil
		}
		plan.Todos, err = s.readTodos(ctx, conn, true)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Plan and todo mutations participate in the normal session picker ordering and TTL.
func (s *sqliteSession) touchSession(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, "UPDATE sessions SET "+touchSQL+" WHERE id=?", time.Now().UnixNano(), s.id)
	return err
}

// StartPlan enters or resumes planning; it cannot redirect an existing draft
// or replace an accepted plan. The store treats base as opaque path metadata.
func (s *sqliteSession) StartPlan(ctx context.Context, path, base string) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("plan draft path is required")
	}
	return s.leased(ctx, true, func(ctx context.Context, conn *sql.Conn) error {
		n, err := execAffected(ctx, conn, `INSERT INTO session_plans(session_id,mode,path,base,revision,snapshot) VALUES(?,'draft',?,?,'','')
			ON CONFLICT(session_id) DO UPDATE SET mode='draft' WHERE mode!='accepted' AND path=excluded.path AND base=excluded.base`, s.id, path, base)
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("cannot replace an existing plan; use its original draft or start a new session")
		}
		return s.touchSession(ctx, conn)
	})
}

func (s *sqliteSession) ExitPlan(ctx context.Context) error {
	return s.leased(ctx, true, func(ctx context.Context, conn *sql.Conn) error {
		n, err := execAffected(ctx, conn, `UPDATE session_plans SET mode='exited' WHERE session_id=? AND mode IN ('draft','exited')`, s.id)
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("no draft to exit")
		}
		return s.touchSession(ctx, conn)
	})
}

// AcceptPlan compares the exact, freshly read file bytes to the review token.
// It freezes only the snapshot; InitPlanTodos separately materializes its steps.
// Retrying the same review returns false, nil even if progress has since changed.
func (s *sqliteSession) AcceptPlan(ctx context.Context, reviewedRevision, currentText string) (bool, error) {
	if PlanRevision(currentText) != reviewedRevision {
		return false, ErrPlanRevision
	}
	if _, err := ParsePlanSteps(currentText); err != nil {
		return false, err
	}
	accepted := false
	err := s.leased(ctx, true, func(ctx context.Context, conn *sql.Conn) error {
		var mode PlanMode
		var revision string
		err := conn.QueryRowContext(ctx, `SELECT mode,revision FROM session_plans WHERE session_id=?`, s.id).Scan(&mode, &revision)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("no plan to accept")
		}
		if err != nil {
			return err
		}
		switch mode {
		case PlanAccepted:
			if revision != reviewedRevision {
				return ErrPlanRevision
			}
			return nil
		case PlanDraft:
		default:
			return fmt.Errorf("resume the draft before accepting it")
		}
		if _, err := conn.ExecContext(ctx, `UPDATE session_plans SET mode='accepted',revision=?,snapshot=? WHERE session_id=?`, reviewedRevision, currentText, s.id); err != nil {
			return err
		}
		accepted = true
		return s.touchSession(ctx, conn)
	})
	return accepted && err == nil, err
}

const MaxPlanBytes = 1 << 20
const maxPlanSteps = 256

// PlanRevision identifies exact bytes, including line endings and prose. It is
// not a hash of the normalized step titles.
func PlanRevision(text string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(text))) }

var (
	planHeading  = regexp.MustCompile(`^#{1,6}(?:[ \t]|$)`)
	stepsHeading = regexp.MustCompile(`^##[ \t]+Steps(?:[ \t]+#+)?[ \t]*$`)
	taskMarker   = regexp.MustCompile(`^\[[ xX]\](?:[ \t]+|$)`)
	planListItem = regexp.MustCompile(`^(?:[-+*]|[0-9]{1,9}[.)])(?:[ \t]+(.*)|$)`)
	planRule     = regexp.MustCompile(`^(?:(?:-[ \t]*){3,}|(?:\*[ \t]*){3,})$`)
)

func validPlanText(text string) bool {
	return utf8.ValidString(text) && !strings.ContainsFunc(text, func(r rune) bool {
		return unicode.IsControl(r) && r != '\t' && r != '\r' && r != '\n'
	})
}

// ParsePlanSteps implements the editable plan's deliberately small Markdown
// dialect. Steps are single-line, unindented list items under a single ATX
// "## Steps" heading. Another heading ends the list; nested items and prose
// are never lifted into outcomes. A task marker is presentation, not progress.
func ParsePlanSteps(text string) ([]string, error) {
	if len(text) > MaxPlanBytes {
		return nil, fmt.Errorf("plan exceeds %d bytes", MaxPlanBytes)
	}
	if !validPlanText(text) {
		return nil, fmt.Errorf("plan must be UTF-8 text without control characters")
	}
	var steps []string
	titles := make(map[string]bool)
	inSteps, found := false, false
	var fence string
	lineNo := 0
	for raw := range strings.SplitSeq(strings.TrimPrefix(text, "\uFEFF"), "\n") {
		lineNo++
		line := strings.TrimSuffix(raw, "\r")
		if strings.ContainsRune(line, '\r') {
			return nil, fmt.Errorf("plan line %d: unexpected carriage return", lineNo)
		}
		// Fences may be indented by up to three spaces. Closing fences
		// must use the same character and be at least as long as the opener.
		left := strings.TrimLeft(line, " ")
		if len(line)-len(left) <= 3 && len(left) >= 3 && (left[0] == '`' || left[0] == '~') {
			i := 1
			for i < len(left) && left[i] == left[0] {
				i++
			}
			if i >= 3 {
				if fence != "" {
					if left[0] == fence[0] && i >= len(fence) && strings.TrimSpace(left[i:]) == "" {
						fence = ""
					}
				} else if left[0] == '~' || !strings.ContainsRune(left[i:], '`') {
					fence = left[:i]
				}
				continue
			}
		}
		if fence != "" {
			continue
		}
		if planHeading.MatchString(line) {
			inSteps = stepsHeading.MatchString(line)
			if inSteps && found {
				return nil, fmt.Errorf("plan line %d: duplicate ## Steps heading", lineNo)
			}
			found = found || inSteps
			continue
		}
		if !inSteps || planRule.MatchString(line) {
			continue
		}
		item := planListItem.FindStringSubmatch(line)
		if item == nil {
			continue
		}
		title := strings.TrimSpace(item[1])
		title = strings.TrimSpace(strings.TrimPrefix(title, taskMarker.FindString(title)))
		if title == "" {
			return nil, fmt.Errorf("plan line %d: step title is empty", lineNo)
		}
		key := strings.ToLower(title)
		if titles[key] {
			return nil, fmt.Errorf("plan line %d: duplicate step title", lineNo)
		}
		if len(steps) == maxPlanSteps {
			return nil, fmt.Errorf("plan exceeds %d steps", maxPlanSteps)
		}
		titles[key] = true
		steps = append(steps, title)
	}
	if fence != "" {
		return nil, fmt.Errorf("plan has an unclosed Markdown fence")
	}
	if !found {
		return nil, fmt.Errorf("plan requires a ## Steps heading")
	}
	if len(steps) == 0 {
		return nil, fmt.Errorf("## Steps requires at least one top-level list item")
	}
	return steps, nil
}
