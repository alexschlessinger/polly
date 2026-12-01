package typewriter

import (
	"strings"
	"testing"
	"time"
)

func TestStreamPacesGraphemesAndBoundsBurstDelay(t *testing.T) {
	start := time.Unix(1, 0)
	clusters := []string{"A", "e\u0301", "👩🏽‍💻", "界", "🇦🇺", "Z"}
	raw := strings.Join(clusters, "")
	boundaries := map[int]bool{0: true}
	end := 0
	for _, cluster := range clusters {
		end += len(cluster)
		boundaries[end] = true
	}
	var s Stream
	s.Append(len(raw), start)
	previous := 0
	for frame := 0; frame <= 12; frame++ {
		n := s.VisibleLen(raw, start.Add(time.Duration(frame)*10*time.Millisecond))
		if !boundaries[n] || n < previous {
			t.Fatalf("frame %d revealed a partial or regressing grapheme: %q", frame, raw[:n])
		}
		if frame == 0 && n != len(clusters[0]) {
			t.Fatalf("first paint = %q, want one immediate character", raw[:n])
		}
		previous = n
	}
	if previous != len(raw) {
		t.Fatal("burst did not catch up by its deadline")
	}
	// A long network pause must not make the next burst appear all at once.
	raw += " another sentence"
	next := start.Add(time.Hour)
	s.Append(len(raw), next)
	if n := s.VisibleLen(raw, next); n != previous {
		t.Fatalf("idle time was banked as reveal credit: %d -> %d", previous, n)
	}
	if n := s.VisibleLen(raw, next.Add(Delay)); n != len(raw) {
		t.Fatal("second burst missed its deadline")
	}
}

func TestStreamSustainedFastStreamCannotAccumulateLag(t *testing.T) {
	start := time.Unix(1, 0)
	var s Stream
	var raw strings.Builder
	previous := 0
	for step := 0; step < 200; step++ {
		now := start.Add(time.Duration(step) * 10 * time.Millisecond)
		raw.WriteString(strings.Repeat("x", 100))
		s.Append(raw.Len(), now)
		if step%3 != 0 { // Frames and provider chunks have different cadences.
			continue
		}
		n := s.VisibleLen(raw.String(), now)
		due := max(0, step-11) * 100
		if n < due || n < previous || n > raw.Len() {
			t.Fatalf("step %d: showed %d bytes, previous %d, deadline %d", step, n, previous, due)
		}
		previous = n
	}
	if n := s.VisibleLen(raw.String(), start.Add(3*time.Second)); n != raw.Len() || s.Pending() {
		t.Fatal("finished stream retained a reveal backlog")
	}
}
