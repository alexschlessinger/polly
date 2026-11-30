package state

import (
	"encoding/json"
	"testing"

	"github.com/alexschlessinger/pollytool/sessions"
)

func TestAgentRequestPrivateFieldsHelpers(t *testing.T) {
	t.Parallel()
	var req AgentRequest
	if IsDisposable(req) {
		t.Fatal("zero AgentRequest should not be disposable")
	}
	SetDisposable(&req, true)
	if !IsDisposable(req) {
		t.Fatal("SetDisposable did not set disposable")
	}
	SetSandboxPresets(&req, []string{"workspace"})
	if got := SandboxPresets(req); len(got) != 1 || got[0] != "workspace" {
		t.Fatalf("SandboxPresets = %v", got)
	}
}

func TestEditQueueFIFOAndPass(t *testing.T) {
	t.Parallel()
	var q EditQueue[int]
	lead, turn := q.Join(1)
	if !lead || turn != nil {
		t.Fatalf("first join: lead=%v turn=%v", lead, turn)
	}
	lead2, turn2 := q.Join(2)
	lead3, turn3 := q.Join(3)
	if lead2 || lead3 {
		t.Fatal("queued callers unexpectedly became lead")
	}
	if active, waiting := q.Status(); !active || waiting != 2 {
		t.Fatalf("status = (%v, %d), want (true, 2)", active, waiting)
	}

	taken := q.Take(1)
	if len(taken) != 1 || taken[0].Item != 2 {
		t.Fatalf("Take(1) = %+v", taken)
	}
	taken[0].Complete()
	if ranByLead := <-turn2; !ranByLead {
		t.Fatal("expected turn2 to report completion by lead")
	}

	q.Pass()
	if ranByLead := <-turn3; ranByLead {
		t.Fatal("expected turn3 to inherit lead")
	}
	q.Pass()
	if active, waiting := q.Status(); active || waiting != 0 {
		t.Fatalf("final status = (%v, %d), want (false, 0)", active, waiting)
	}
}

func TestCacheDecodeAndAdvanceRoundTrip(t *testing.T) {
	t.Parallel()
	seed := &State{
		Format: &FormatRecord{Version: FormatVersion},
		Tasks:  map[string]*Task{"t1": {ID: "t1", Status: "pending"}},
	}
	raw := &sessions.CoordinationState{ParentID: "root", Revision: 1, Records: map[string]map[string]json.RawMessage{}}
	if err := Encode(raw, seed); err != nil {
		t.Fatal(err)
	}
	var cache Cache
	s, err := CacheDecode(&cache, raw)
	if err != nil {
		t.Fatal(err)
	}
	work := Editable(s, raw.Records, CacheUnheld(&cache))
	OwnTask(work, "t1").Status = "done"
	changed, err := Changes(work)
	if err != nil {
		t.Fatal(err)
	}
	Reindex(work)
	CacheAdvance(&cache, 1, 2, work, changed, "")
	if got := CacheAt(&cache, 2); got == nil || got.Tasks["t1"].Status != "done" {
		t.Fatalf("CacheAt(2) = %+v", got)
	}
}
