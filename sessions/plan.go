package sessions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// PlanSession is the optional capability of a leased session that tracks plan
// mode and the current or last plan file path.
type PlanSession interface {
	GetPlan(context.Context) (*Plan, error) // nil, nil when there is no plan
	SetPlan(ctx context.Context, plan Plan) error
}

// Plan records whether plan mode is active, the plan's file path on disk, and
// whether that file has already been accepted.
type Plan struct {
	Active   bool
	Path     string
	Accepted bool
}

// applySchemaV10 introduced session_plans and plan_todos; schema v12 simplifies
// both tables, so v10 is a no-op when session_plans already exists.
func applySchemaV10(ctx context.Context, conn *sql.Conn) error {
	var hasPlans int
	if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='session_plans'`).Scan(&hasPlans); err != nil {
		return err
	}
	if hasPlans > 0 {
		return nil
	}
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

// applySchemaV12 simplifies session_plans to (active, path, accepted) and
// decouples session_todos from plan_step. Re-running is harmless.
func applySchemaV12(ctx context.Context, conn *sql.Conn) error {
	var hasActive int
	if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('session_plans') WHERE name='active'`).Scan(&hasActive); err != nil {
		return err
	}
	if hasActive == 0 {
		var hasOldPlans int
		if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='session_plans'`).Scan(&hasOldPlans); err != nil {
			return err
		}
		if err := execAll(ctx, conn,
			`CREATE TABLE session_plans_v12 (
				session_id BLOB PRIMARY KEY NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
				active INTEGER NOT NULL CHECK(active IN (0,1)),
				path TEXT NOT NULL CHECK(length(path)>0),
				accepted INTEGER NOT NULL CHECK(accepted IN (0,1)),
				CHECK(NOT (active=1 AND accepted=1))
			) STRICT, WITHOUT ROWID`,
		); err != nil {
			return err
		}
		if hasOldPlans > 0 {
			if err := execAll(ctx, conn,
				`INSERT INTO session_plans_v12(session_id,active,path,accepted)
				 SELECT session_id, CASE WHEN mode='draft' THEN 1 ELSE 0 END, path, CASE WHEN mode='accepted' THEN 1 ELSE 0 END
				 FROM session_plans`,
				`DROP TABLE session_plans`,
			); err != nil {
				return err
			}
		}
		if err := execAll(ctx, conn, `ALTER TABLE session_plans_v12 RENAME TO session_plans`); err != nil {
			return err
		}
	}

	var hasPlanStep int
	if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('session_todos') WHERE name='plan_step'`).Scan(&hasPlanStep); err != nil {
		return err
	}
	var hasTodos int
	if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='session_todos'`).Scan(&hasTodos); err != nil {
		return err
	}
	if hasTodos == 0 || hasPlanStep > 0 {
		if err := execAll(ctx, conn,
			`CREATE TABLE session_todos_v12 (
				session_id BLOB NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
				number INTEGER NOT NULL CHECK(number>0),
				text TEXT NOT NULL CHECK(length(text)>0),
				state TEXT NOT NULL CHECK(state IN ('pending','active','blocked','done')),
				reason TEXT NOT NULL CHECK((state='blocked')=(length(reason)>0)),
				PRIMARY KEY(session_id,number)
			) STRICT, WITHOUT ROWID`,
		); err != nil {
			return err
		}
		if hasTodos > 0 {
			if err := execAll(ctx, conn,
				`INSERT INTO session_todos_v12(session_id,number,text,state,reason)
				 SELECT session_id,number,text,state,reason FROM session_todos`,
				`DROP TABLE session_todos`,
			); err != nil {
				return err
			}
		}
		if err := execAll(ctx, conn, `ALTER TABLE session_todos_v12 RENAME TO session_todos`); err != nil {
			return err
		}
	}
	return nil
}

func (s *sqliteSession) GetPlan(ctx context.Context) (*Plan, error) {
	var out *Plan
	err := s.leasedRead(ctx, func(ctx context.Context, conn *sql.Conn) error {
		var active, accepted int
		var path string
		err := conn.QueryRowContext(ctx, `SELECT active,path,accepted FROM session_plans WHERE session_id=?`, s.id).
			Scan(&active, &path, &accepted)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out = &Plan{Active: active != 0, Path: path, Accepted: accepted != 0}
		return nil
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

func (s *sqliteSession) SetPlan(ctx context.Context, plan Plan) error {
	if strings.TrimSpace(plan.Path) == "" {
		return fmt.Errorf("plan path is required")
	}
	if plan.Active && plan.Accepted {
		return fmt.Errorf("plan cannot be both active and accepted")
	}
	active, accepted := 0, 0
	if plan.Active {
		active = 1
	}
	if plan.Accepted {
		accepted = 1
	}
	return s.leasedMeta(ctx, func(ctx context.Context, conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `INSERT INTO session_plans(session_id,active,path,accepted) VALUES(?,?,?,?)
			ON CONFLICT(session_id) DO UPDATE SET active=excluded.active, path=excluded.path, accepted=excluded.accepted`,
			s.id, active, plan.Path, accepted)
		if err != nil {
			return err
		}
		return s.touchSession(ctx, conn)
	})
}
