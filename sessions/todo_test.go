package sessions

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

func mustGetTodos(t *testing.T, session TodoSession) []PlanTodo {
	t.Helper()
	got, err := session.GetTodos(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestStandaloneTodosDurabilityAndRules(t *testing.T) {
	ctx := context.Background()
	store, path := openTestStore(t, ModeDisk, nil, 0)
	s, err := store.Acquire(ctx, "work", AcquireOptions{Auto: true})
	if err != nil {
		t.Fatal(err)
	}
	todos := s.(TodoSession)
	for _, text := range []string{"", "  ", "a\nb", "a\x00b", "\xff", strings.Repeat("x", 121)} {
		if err := todos.AddTodo(ctx, text); err == nil {
			t.Fatal("invalid title accepted")
		}
	}
	if err := todos.AddTodo(ctx, "  Investigate\t"); err != nil {
		t.Fatal(err)
	}
	if err := todos.AddTodo(ctx, "Follow up"); err != nil {
		t.Fatal(err)
	}
	if err := todos.SetTodoState(ctx, 1, TodoActive, ""); err != nil {
		t.Fatal(err)
	}
	if err := todos.SetTodoState(ctx, 1, TodoBlocked, "waiting for review"); err != nil {
		t.Fatal(err)
	}
	// Duplicate add is idempotent.
	if err := todos.AddTodo(ctx, "Investigate"); err != nil {
		t.Fatal(err)
	}
	if err := todos.RenameTodo(ctx, 2, "Investigate"); err == nil {
		t.Fatal("renamed two todos to the same title")
	}
	if err := todos.RenameTodo(ctx, 1, "Request feedback"); err != nil {
		t.Fatal(err)
	}
	want := []PlanTodo{{1, "Request feedback", TodoBlocked, "waiting for review"}, {2, "Follow up", TodoPending, ""}}
	if got := mustGetTodos(t, todos); !reflect.DeepEqual(got, want) {
		t.Fatalf("todos = %+v, want %+v", got, want)
	}
	if p := mustGetPlan(t, s.(PlanSession)); p != nil {
		t.Fatalf("todos created a plan: %+v", p)
	}
	if err := s.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := todos.AddTodo(ctx, "too late"); err == nil {
		t.Fatal("closed handle still modifies todos")
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = OpenStore(StoreConfig{Mode: ModeDisk, Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s, err = store.Acquire(ctx, "work", AcquireOptions{ExistingOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := mustGetTodos(t, s.(TodoSession)); !reflect.DeepEqual(got, want) {
		t.Fatalf("reopened todos = %+v, want %+v", got, want)
	}
}
