package publications

import (
	"slices"
	"strings"
	"testing"
	"time"

	swarmstate "github.com/alexschlessinger/pollytool/swarm/internal/state"
)

func TestCoalesceConfirmationsAndPending(t *testing.T) {
	t.Parallel()
	at := func(sec int64) time.Time { return time.Unix(1700000000+sec, 0).UTC() }
	s := &swarmstate.State{
		Members: map[string]*swarmstate.Member{
			"a":      {ID: "a", Execution: "ea"},
			"b":      {ID: "b", Execution: "eb"},
			"reader": {ID: "reader", Execution: "er"},
		},
		Executions: map[string]*swarmstate.Execution{
			"ea": {ID: "ea", Run: "run-1"},
			"eb": {ID: "eb", Run: "run-1"},
			"er": {ID: "er", Run: "run-1"},
		},
		Publications: map[string]*swarmstate.Publication{
			"p1": {ID: "p1", Author: "a", Run: "run-1", Key: "env/go", Value: "1.27", Text: "go 1.27", Posted: at(1)},
			"p2": {ID: "p2", Author: "b", Run: "run-1", Key: "env/go", Value: "1.27", DuplicateOf: "p1", Text: "confirmed 1.27", Posted: at(2)},
			"p3": {ID: "p3", Author: "a", Run: "run-1", Kind: KindHost, Key: "os/arch", Value: "arm64", Text: "apple silicon", Posted: at(3)},
		},
	}

	cur := Current(s)
	if len(cur) != 2 || cur[0].ID != "p1" || cur[1].ID != "p3" {
		t.Fatalf("Current = %+v", cur)
	}
	idx := NewConfirmationIndex(s)
	if got := idx.Confirmations(s, s.Publications["p1"]); !slices.Equal(got, []string{"p2"}) {
		t.Fatalf("Confirmations(p1) = %v, want [p2]", got)
	}
	if got := Confirmations(s, "p1"); !slices.Equal(got, []string{"p2"}) {
		t.Fatalf("Confirmations direct = %v", got)
	}
	pending := Pending(s, "reader", "run-1")
	if len(pending) != 2 || pending[0].ID != "p1" || pending[1].ID != "p3" {
		t.Fatalf("Pending(reader) = %+v", pending)
	}
	// Parent receives machine-scoped host facts, not run-scoped findings.
	parentPending := Pending(s, "root", "")
	if len(parentPending) != 1 || parentPending[0].ID != "p3" {
		t.Fatalf("Pending(root) = %+v", parentPending)
	}
	if got := Readers(s, s.Publications["p2"]); got == nil || len(got) != 0 {
		t.Fatalf("Readers(duplicate) = %#v, want non-nil empty", got)
	}
	digest := AdmittedText(s, &swarmstate.Publication{
		ID: "long", Author: "a", Run: "run-1", Text: strings.Repeat("x", DigestBytes+100), Posted: at(4),
	})
	if !strings.Contains(digest, "swarm_read") {
		t.Fatalf("long digest missing swarm_read pointer: %q", digest)
	}
}
