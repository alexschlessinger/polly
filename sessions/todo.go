package sessions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// TodoSession is the optional capability of a leased session that owns a
// standalone todo checklist.
type TodoSession interface {
	GetTodos(context.Context) ([]PlanTodo, error)
	AddTodo(ctx context.Context, text string) error
	RenameTodo(ctx context.Context, number int, text string) error
	SetTodoState(ctx context.Context, number int, state TodoState, reason string) error
	// RemoveTodo drops one item. The rest keep their numbers.
	RemoveTodo(ctx context.Context, number int) error
	// ClearTodos empties the checklist and restarts numbering. Session.Clear
	// leaves the checklist alone, so a host that starts a conversation over
	// calls both.
	ClearTodos(ctx context.Context) error
}

type PlanTodo struct {
	Number int // One-based ID, stable for as long as the item exists.
	Text   string
	State  TodoState
	Reason string // Nonempty only while blocked.
}

type TodoState string

const (
	TodoPending TodoState = "pending"
	TodoActive  TodoState = "active"
	TodoBlocked TodoState = "blocked"
	TodoDone    TodoState = "done"
)

// applySchemaV11 moved plan_todos to session_todos; schema v12 drops plan_step,
// so v11 only runs when legacy plan_todos still exists.
func applySchemaV11(ctx context.Context, conn *sql.Conn) error {
	var hasLegacy int
	if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='plan_todos'`).Scan(&hasLegacy); err != nil {
		return err
	}
	if hasLegacy == 0 {
		return nil
	}
	return execAll(ctx, conn,
		`CREATE TABLE IF NOT EXISTS session_todos (
			session_id BLOB NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
			number INTEGER NOT NULL CHECK(number>0), text TEXT NOT NULL CHECK(length(text)>0),
			state TEXT NOT NULL CHECK(state IN ('pending','active','blocked','done')),
			reason TEXT NOT NULL CHECK((state='blocked')=(length(reason)>0)),
			plan_step INTEGER NOT NULL CHECK(plan_step>=0),
			PRIMARY KEY(session_id,number)
		) STRICT, WITHOUT ROWID`,
		`CREATE UNIQUE INDEX IF NOT EXISTS session_todos_step_idx ON session_todos(session_id,plan_step) WHERE plan_step>0`,
		`CREATE UNIQUE INDEX IF NOT EXISTS session_todos_title_idx ON session_todos(session_id,text) WHERE plan_step=0`,
		`INSERT INTO session_todos(session_id,number,text,state,reason,plan_step)
		 SELECT session_id,number,text,state,reason,number FROM plan_todos`,
		`DROP TABLE plan_todos`,
	)
}

func (s *sqliteSession) GetTodos(ctx context.Context) ([]PlanTodo, error) {
	var todos []PlanTodo
	err := s.leasedRead(ctx, func(ctx context.Context, conn *sql.Conn) error {
		return queryEach(ctx, conn, `SELECT number,text,state,reason FROM session_todos WHERE session_id=? ORDER BY number`, []any{s.id}, func(rows *sql.Rows) error {
			var todo PlanTodo
			if err := rows.Scan(&todo.Number, &todo.Text, &todo.State, &todo.Reason); err != nil {
				return err
			}
			todos = append(todos, todo)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	return todos, nil
}

func validTodoReason(text string) bool {
	return utf8.ValidString(text) && !strings.ContainsFunc(text, func(r rune) bool {
		return unicode.IsControl(r) && r != '\t' && r != '\r' && r != '\n'
	})
}

func todoTitle(text string) (string, error) {
	const maxTitleBytes = 120
	text = strings.TrimSpace(text)
	if text == "" || !utf8.ValidString(text) || strings.ContainsFunc(text, unicode.IsControl) {
		return "", fmt.Errorf("todo title must be a nonempty line of text without control characters")
	}
	if len(text) > maxTitleBytes {
		return "", fmt.Errorf("todo title exceeds %d bytes; keep it terse", maxTitleBytes)
	}
	return text, nil
}

// A new item takes the number after the highest one in the list, so only the
// number of a removed last item is used again. Allocation and insertion share
// the leased write transaction.
func (s *sqliteSession) AddTodo(ctx context.Context, text string) error {
	text, err := todoTitle(text)
	if err != nil {
		return err
	}
	return s.leasedMeta(ctx, func(ctx context.Context, conn *sql.Conn) error {
		var exists int
		if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM session_todos WHERE session_id=? AND text=?`, s.id, text).Scan(&exists); err != nil {
			return err
		}
		if exists > 0 {
			return nil // A retry is not a new session mutation.
		}
		if _, err := conn.ExecContext(ctx,
			`INSERT INTO session_todos(session_id,number,text,state,reason)
			 SELECT ?,COALESCE(MAX(number),0)+1,?,'pending','' FROM session_todos WHERE session_id=?`,
			s.id, text, s.id); err != nil {
			return err
		}
		return s.touchSession(ctx, conn)
	})
}

func (s *sqliteSession) RenameTodo(ctx context.Context, number int, text string) error {
	text, err := todoTitle(text)
	if err != nil {
		return err
	}
	return s.leasedMeta(ctx, func(ctx context.Context, conn *sql.Conn) error {
		var duplicate int
		if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM session_todos WHERE session_id=? AND text=? AND number!=?`, s.id, text, number).Scan(&duplicate); err != nil {
			return err
		}
		if duplicate > 0 {
			return fmt.Errorf("todo %q already exists", text)
		}
		n, err := execAffected(ctx, conn, `UPDATE session_todos SET text=? WHERE session_id=? AND number=?`, text, s.id, number)
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("no todo %d to rename", number)
		}
		return s.touchSession(ctx, conn)
	})
}

// SetTodoState changes only progress. Items become active before they can be
// completed or blocked; resuming a blocked item clears its reason. Done is terminal.
func (s *sqliteSession) SetTodoState(ctx context.Context, number int, state TodoState, reason string) error {
	reason = strings.TrimSpace(reason)
	if (state == TodoBlocked) != (reason != "") || !validTodoReason(reason) {
		return fmt.Errorf("provide a nonempty text reason only for blocked todos")
	}
	return s.leasedMeta(ctx, func(ctx context.Context, conn *sql.Conn) error {
		var old TodoState
		err := conn.QueryRowContext(ctx, `SELECT state FROM session_todos WHERE session_id=? AND number=?`, s.id, number).Scan(&old)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("no todo %d", number)
		}
		if err != nil {
			return err
		}
		canStart := state == TodoActive && (old == TodoPending || old == TodoBlocked)
		canReport := old == TodoActive && (state == TodoDone || state == TodoBlocked)
		if old != state && !canStart && !canReport {
			return fmt.Errorf("todo %d cannot go from %s to %s", number, old, state)
		}
		if _, err := conn.ExecContext(ctx, `UPDATE session_todos SET state=?,reason=? WHERE session_id=? AND number=?`, state, reason, s.id, number); err != nil {
			return err
		}
		return s.touchSession(ctx, conn)
	})
}

func (s *sqliteSession) RemoveTodo(ctx context.Context, number int) error {
	return s.leasedMeta(ctx, func(ctx context.Context, conn *sql.Conn) error {
		n, err := execAffected(ctx, conn, `DELETE FROM session_todos WHERE session_id=? AND number=?`, s.id, number)
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("no todo %d to remove", number)
		}
		return s.touchSession(ctx, conn)
	})
}

func (s *sqliteSession) ClearTodos(ctx context.Context) error {
	return s.leasedMeta(ctx, func(ctx context.Context, conn *sql.Conn) error {
		n, err := execAffected(ctx, conn, `DELETE FROM session_todos WHERE session_id=?`, s.id)
		if err != nil || n == 0 {
			return err
		}
		return s.touchSession(ctx, conn)
	})
}
