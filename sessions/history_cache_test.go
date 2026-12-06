package sessions

import (
	"context"
	"sync"
	"testing"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/messages"
)

func TestStandaloneHistoryCachePreservedAcrossAppendsAndMetaWrites(t *testing.T) {
	ctx := context.Background()
	store, _ := openTestStore(t, ModeMemory, nil, 0)
	session := acquireNamed(t, store, "standalone-cache")
	s := session.(*sqliteSession)

	// Warm the cache on the first GetHistory.
	got, err := session.GetHistory(ctx)
	if err != nil || len(got) != 0 {
		t.Fatalf("initial GetHistory = %d, %v", len(got), err)
	}
	s.coordMu.Lock()
	if !s.coord.hist.valid || s.coord.hist.seq != 0 {
		s.coordMu.Unlock()
		t.Fatalf("expected warm history cache at seq 0, got %+v", s.coord.hist)
	}
	s.coordMu.Unlock()

	// AddMessages should extend the cache via pending payloads rather than invalidating it.
	if err := session.AddMessages(ctx, []messages.ChatMessage{
		{Role: messages.MessageRoleUser, Content: "hello", Metadata: map[string]any{"n": 1}},
		{Role: messages.MessageRoleAssistant, Content: "world"},
	}); err != nil {
		t.Fatal(err)
	}
	s.coordMu.Lock()
	if !s.coord.hist.valid || s.coord.hist.seq != 2 || len(s.coord.hist.pending) != 2 {
		hist := s.coord.hist
		s.coordMu.Unlock()
		t.Fatalf("expected valid cache with 2 pending payloads, got valid=%v seq=%d pending=%d", hist.valid, hist.seq, len(hist.pending))
	}
	s.coordMu.Unlock()

	// Non-transcript writes must not invalidate the cached history.
	if _, err := session.(TitleSession).SetTitle(ctx, "Cached Title", TitleSourceAgent); err != nil {
		t.Fatal(err)
	}
	if err := session.(TodoSession).AddTodo(ctx, "keep cache warm"); err != nil {
		t.Fatal(err)
	}
	if _, err := session.ArtifactStore().Put(ctx, artifacts.Blob{Kind: artifacts.KindText, Data: []byte("artifact")}); err != nil {
		t.Fatal(err)
	}
	md, err := session.GetMetadata(ctx)
	if err != nil {
		t.Fatal(err)
	}
	md.Model = "bench/test"
	if err := session.SetMetadata(ctx, md); err != nil {
		t.Fatal(err)
	}

	s.coordMu.Lock()
	if !s.coord.hist.valid || s.coord.hist.seq != 2 {
		hist := s.coord.hist
		s.coordMu.Unlock()
		t.Fatalf("metadata writes invalidated history cache: valid=%v seq=%d", hist.valid, hist.seq)
	}
	s.coordMu.Unlock()

	// Reading history decodes the pending tail and preserves JSON round-trip types (float64).
	got, err = session.GetHistory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Content != "hello" || got[1].Content != "world" {
		t.Fatalf("GetHistory = %+v", got)
	}
	if _, ok := got[0].Metadata["n"].(float64); !ok {
		t.Fatalf("expected JSON-decoded float64 metadata, got %T", got[0].Metadata["n"])
	}

	// Clear must invalidate the cache and return empty history.
	if err := session.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	got, err = session.GetHistory(ctx)
	if err != nil || len(got) != 0 {
		t.Fatalf("GetHistory after Clear = %d, %v", len(got), err)
	}
}

func TestHistoryCacheConcurrentAppendAndRead(t *testing.T) {
	ctx := context.Background()
	store, _ := openTestStore(t, ModeMemory, nil, 0)
	session := acquireNamed(t, store, "concurrent-cache")
	if _, err := session.GetHistory(ctx); err != nil {
		t.Fatal(err)
	}

	const writes = 40
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range writes {
			if err := session.AddMessage(ctx, messages.ChatMessage{
				Role:    messages.MessageRoleUser,
				Content: "msg",
				Metadata: map[string]any{
					"i": i,
				},
			}); err != nil {
				t.Errorf("AddMessage(%d): %v", i, err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		prev := 0
		for range writes * 2 {
			h, err := session.GetHistory(ctx)
			if err != nil {
				t.Errorf("GetHistory: %v", err)
				return
			}
			if len(h) < prev {
				t.Errorf("history shrank from %d to %d", prev, len(h))
				return
			}
			prev = len(h)
		}
	}()
	wg.Wait()

	final, err := session.GetHistory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(final) != writes {
		t.Fatalf("final history len = %d, want %d", len(final), writes)
	}
}

func TestHistorySnapshotZeroCloneAndClipSafety(t *testing.T) {
	ctx := context.Background()
	store, _ := openTestStore(t, ModeMemory, nil, 0)
	session := acquireNamed(t, store, "snapshot-cache")

	if err := session.AddMessages(ctx, []messages.ChatMessage{
		{Role: messages.MessageRoleUser, Content: "first", Metadata: map[string]any{"n": 1}},
		{Role: messages.MessageRoleAssistant, Content: "second"},
	}); err != nil {
		t.Fatal(err)
	}

	snap1, err := HistorySnapshot(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap1) != 2 || snap1[0].Content != "first" || snap1[1].Content != "second" {
		t.Fatalf("snap1 = %+v", snap1)
	}
	if cap(snap1) != len(snap1) {
		t.Fatalf("HistorySnapshot returned unclipped slice: len=%d cap=%d", len(snap1), cap(snap1))
	}

	// Warm hit returns the shared immutable backing slice without deep-cloning.
	snap2, err := HistorySnapshot(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	if &snap2[0] != &snap1[0] {
		t.Fatal("warm HistorySnapshot re-allocated instead of sharing cached slice")
	}

	// Appending to the clipped snapshot must allocate a new backing array and
	// never corrupt the session cache or subsequent appends.
	extended := append(snap2, messages.ChatMessage{Role: messages.MessageRoleUser, Content: "local-only"})
	if err := session.AddMessage(ctx, messages.ChatMessage{Role: messages.MessageRoleUser, Content: "persisted-third"}); err != nil {
		t.Fatal(err)
	}
	if extended[2].Content != "local-only" {
		t.Fatalf("session append clobbered extended snapshot: %+v", extended[2])
	}
	snap3, err := HistorySnapshot(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap3) != 3 || snap3[2].Content != "persisted-third" {
		t.Fatalf("snap3 = %+v", snap3)
	}

	// Concurrent snapshot reads and appends must remain race-free.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range 30 {
			if err := session.AddMessage(ctx, messages.ChatMessage{
				Role:     messages.MessageRoleUser,
				Content:  "concurrent",
				Metadata: map[string]any{"i": i},
			}); err != nil {
				t.Errorf("AddMessage: %v", err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		prev := len(snap3)
		for range 60 {
			h, err := HistorySnapshot(ctx, session)
			if err != nil {
				t.Errorf("HistorySnapshot: %v", err)
				return
			}
			if len(h) < prev || cap(h) != len(h) {
				t.Errorf("invalid snapshot: len=%d cap=%d prev=%d", len(h), cap(h), prev)
				return
			}
			prev = len(h)
		}
	}()
	wg.Wait()
}

func BenchmarkGetHistoryAfterWrites(b *testing.B) {
	ctx := context.Background()
	store, err := OpenStore(StoreConfig{Mode: ModeMemory})
	if err != nil {
		b.Fatal(err)
	}
	defer store.Close()

	session, err := store.Acquire(ctx, "bench-history", AcquireOptions{})
	if err != nil {
		b.Fatal(err)
	}
	defer session.Close()

	seed := make([]messages.ChatMessage, 500)
	for i := range seed {
		role := messages.MessageRoleUser
		if i%2 == 1 {
			role = messages.MessageRoleAssistant
		}
		seed[i] = messages.ChatMessage{
			Role:    role,
			Content: "seed message content for history caching benchmark with realistic length and metadata",
			Metadata: map[string]any{
				"turn_id": "turn-seed",
				"index":   i,
			},
		}
	}
	if err := session.AddMessages(ctx, seed); err != nil {
		b.Fatal(err)
	}
	if _, err := session.GetHistory(ctx); err != nil {
		b.Fatal(err)
	}

	b.Run("after_metadata_write", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			title := "title-a"
			if i%2 == 1 {
				title = "title-b"
			}
			if _, err := session.(TitleSession).SetTitle(ctx, title, TitleSourceAgent); err != nil {
				b.Fatal(err)
			}
			if _, err := session.GetHistory(ctx); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("after_add_message", func(b *testing.B) {
		b.ReportAllocs()
		msg := messages.ChatMessage{
			Role:    messages.MessageRoleUser,
			Content: "incremental user turn appended during benchmark",
		}
		for i := 0; i < b.N; i++ {
			if err := session.AddMessage(ctx, msg); err != nil {
				b.Fatal(err)
			}
			if _, err := session.GetHistory(ctx); err != nil {
				b.Fatal(err)
			}
		}
	})
}
