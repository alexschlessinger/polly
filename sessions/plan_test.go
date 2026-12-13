package sessions

import (
	"context"
	"database/sql"
	"reflect"
	"testing"
)

func mustGetPlan(t *testing.T, s PlanSession) *Plan {
	t.Helper()
	p, err := s.GetPlan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPlanDurabilityToggleAndRepeat(t *testing.T) {
	ctx := context.Background()
	store, path := openTestStore(t, ModeDisk, nil, 0)
	s, err := store.Acquire(ctx, "auto", AcquireOptions{Auto: true})
	if err != nil {
		t.Fatal(err)
	}
	ps := s.(PlanSession)
	if p := mustGetPlan(t, ps); p != nil {
		t.Fatalf("new session already has a plan: %+v", p)
	}
	if err := ps.SetPlan(ctx, Plan{Active: true, Path: ""}); err == nil {
		t.Fatal("accepted empty plan path")
	}
	if err := ps.SetPlan(ctx, Plan{Active: true, Path: "/plans/a.md", Accepted: true}); err == nil {
		t.Fatal("accepted plan that is both active and accepted")
	}

	first := Plan{Active: true, Path: "/plans/a.md"}
	if err := ps.SetPlan(ctx, first); err != nil {
		t.Fatal(err)
	}
	// No messages yet: this automatic session still has useful state.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = store.Acquire(ctx, "auto", AcquireOptions{ExistingOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	ps = s.(PlanSession)
	if got := mustGetPlan(t, ps); !reflect.DeepEqual(got, &first) {
		t.Fatalf("resumed draft = %+v, want %+v", got, &first)
	}

	// Toggle off without accepting keeps the draft path.
	exited := Plan{Active: false, Path: "/plans/a.md"}
	if err := ps.SetPlan(ctx, exited); err != nil {
		t.Fatal(err)
	}
	if got := mustGetPlan(t, ps); !reflect.DeepEqual(got, &exited) {
		t.Fatalf("exited = %+v, want %+v", got, &exited)
	}

	// Accept plan A, then start a second plan B in the same session.
	accepted := Plan{Active: false, Path: "/plans/a.md", Accepted: true}
	if err := ps.SetPlan(ctx, accepted); err != nil {
		t.Fatal(err)
	}
	if got := mustGetPlan(t, ps); !reflect.DeepEqual(got, &accepted) {
		t.Fatalf("accepted = %+v, want %+v", got, &accepted)
	}

	second := Plan{Active: true, Path: "/plans/b.md"}
	if err := ps.SetPlan(ctx, second); err != nil {
		t.Fatal(err)
	}
	if got := mustGetPlan(t, ps); !reflect.DeepEqual(got, &second) {
		t.Fatalf("second plan = %+v, want %+v", got, &second)
	}

	if err := s.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Rename(ctx, "renamed"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store, err = OpenStore(StoreConfig{Mode: ModeDisk, Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s = acquireNamed(t, store, "renamed")
	if got := mustGetPlan(t, s.(PlanSession)); !reflect.DeepEqual(got, &second) {
		t.Fatalf("reopened plan = %+v, want %+v", got, &second)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(ctx, "renamed"); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := store.db.QueryRow("SELECT count(*) FROM session_plans").Scan(&count); err != nil || count != 0 {
		t.Fatalf("session_plans count = %d, %v", count, err)
	}
	if got := mustGetPlan(t, acquireNamed(t, store, "renamed").(PlanSession)); got != nil {
		t.Fatalf("name reuse inherited plan: %+v", got)
	}
}

func TestMigratePlanAndTodosV10AndV11ToV12(t *testing.T) {
	ctx := context.Background()
	store, path := openTestStore(t, ModeDisk, nil, 0)
	s1 := acquireNamed(t, store, "draft-sess")
	s2 := acquireNamed(t, store, "accepted-sess")
	s3 := acquireNamed(t, store, "exited-sess")
	for _, s := range []Session{s1, s2, s3} {
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	// Simulate a legacy v10 database with session_plans + plan_todos.
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := execAll(ctx, conn,
		`DROP TABLE session_plans`,
		`DROP TABLE session_todos`,
	); err != nil {
		t.Fatal(err)
	}
	if err := applySchemaV10(ctx, conn); err != nil {
		t.Fatal(err)
	}
	rev := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if err := execAll(ctx, conn,
		`INSERT INTO session_plans SELECT id,'draft','/plans/d.md','/wd','','' FROM sessions WHERE name='draft-sess'`,
		`INSERT INTO session_plans SELECT id,'accepted','/plans/a.md','/wd','`+rev+`','# Plan' FROM sessions WHERE name='accepted-sess'`,
		`INSERT INTO session_plans SELECT id,'exited','/plans/e.md','/wd','','' FROM sessions WHERE name='exited-sess'`,
		`INSERT INTO plan_todos SELECT id,1,'Ship it','done','' FROM sessions WHERE name='accepted-sess'`,
		`INSERT INTO plan_todos SELECT id,2,'Verify it','blocked','review needed' FROM sessions WHERE name='accepted-sess'`,
		`PRAGMA user_version=10`,
	); err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	store, err = OpenStore(StoreConfig{Mode: ModeDisk, Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	checks := []struct {
		name string
		want Plan
	}{
		{"draft-sess", Plan{Active: true, Path: "/plans/d.md", Accepted: false}},
		{"accepted-sess", Plan{Active: false, Path: "/plans/a.md", Accepted: true}},
		{"exited-sess", Plan{Active: false, Path: "/plans/e.md", Accepted: false}},
	}
	for _, tc := range checks {
		s := acquireNamed(t, store, tc.name)
		if got := mustGetPlan(t, s.(PlanSession)); !reflect.DeepEqual(got, &tc.want) {
			t.Fatalf("%s migrated plan = %+v, want %+v", tc.name, got, &tc.want)
		}
		if tc.name == "accepted-sess" {
			wantTodos := []PlanTodo{{1, "Ship it", TodoDone, ""}, {2, "Verify it", TodoBlocked, "review needed"}}
			if got := mustGetTodos(t, s.(TodoSession)); !reflect.DeepEqual(got, wantTodos) {
				t.Fatalf("migrated todos = %+v, want %+v", got, wantTodos)
			}
		}
	}
}
