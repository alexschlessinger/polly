package live

import (
	"cmp"
	"errors"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
)

const (
	MaxTranscriptMessages = 128
	MaxTranscriptBytes    = 256 << 10
	MaxMessageBytes       = 32 << 10
	MaxMessageItems       = 64
	MaxSettledTranscripts = 16
	maxPayloadBytes       = 8 << 10
)

// Transcript is a bounded, display-only tail, never model history or replay
// authority. Read it BEFORE ReadView and append Messages only when Ready,
// SessionID/Execution/Generation match and view.Sequence == BaseSequence. A
// mismatch requires a fresh saved view, not concatenating arbitrary intent.
// Epoch changes on every callback binding, including a resumed execution slice.
// Revision changes without waking agents; displays may coalesce polling ticks.
// Truncated requires a visible omission marker. Incomplete marks non-durable
// output retained at settlement, which must never look like a committed answer.
// The last message matching ProvisionalDisplayID is still a streaming attempt.
// All returned messages are independent copies with no inline binary payloads.
// The tail keeps at most 128 messages and 256 KiB of strings; each message has
// at most 32 KiB, 64 calls/parts/text blocks, and 8 KiB per payload string.
// Identities are capped at 256 bytes and reserved before payloads. Artifact
// parts whose complete handle cannot fit are omitted, never kept with a clipped
// handle. Eviction prefers old messages other than the latest tool declaration.
type Transcript struct {
	SessionID, Execution                  string
	Generation                            int
	Epoch, Revision                       uint64
	BaseSequence                          int64
	Ready, Settled, Incomplete, Truncated bool
	ProvisionalDisplayID                  string
	Messages                              []messages.ChatMessage
}

type transcriptEntry struct {
	index   int // raw generated index; -1 for an immediate tool result
	message messages.ChatMessage
	bytes   int
	pinned  bool // latest tool declaration survives ordinary tail eviction
}

// TranscriptTracker holds the bounded live transcript state for one invocation
// or frozen settled snapshot.
type TranscriptTracker struct {
	mu                 sync.Mutex
	snapshot           Transcript
	acked              int
	entries            []transcriptEntry
	provisional        *messages.ChatMessage
	provisionalBytes   int
	iteration, attempt int
}

// TranscriptBinding fences checkpoint acknowledgements to one bound epoch.
type TranscriptBinding struct {
	live  *TranscriptTracker
	epoch uint64
}

// Snapshot returns an independent copy of the tracked live transcript, or
// false if no epoch has been bound.
func (t *TranscriptTracker) Snapshot() (Transcript, bool) {
	if t == nil {
		return Transcript{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.snapshot.Epoch == 0 {
		return Transcript{}, false
	}
	out := t.snapshot
	out.Messages = make([]messages.ChatMessage, 0, len(t.entries)+1)
	for _, entry := range t.entries {
		out.Messages = append(out.Messages, entry.message.Clone())
	}
	if t.provisional != nil {
		out.ProvisionalDisplayID = t.provisional.DisplayID()
		out.Messages = append(out.Messages, t.provisional.Clone())
	}
	return out, true
}

// Settle marks t settled and returns a detached frozen copy suitable for
// retention, or nil if t was never bound.
func (t *TranscriptTracker) Settle() *TranscriptTracker {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.snapshot.Epoch == 0 {
		return nil
	}
	t.snapshot.Settled = true
	t.snapshot.Incomplete = len(t.entries) != 0 || t.provisional != nil
	t.snapshot.Revision++
	// Detach from the invocation allocation without copying the mutex. Settled
	// callbacks cannot mutate the retained messages, and readers clone them.
	return &TranscriptTracker{
		snapshot:    t.snapshot,
		entries:     t.entries,
		provisional: t.provisional,
	}
}

// RetainSettled settles live and stores its frozen copy in the bounded LRU
// map/order pair. The caller holds the outer map mutex.
func RetainSettled(settled *map[string]*TranscriptTracker, order *[]string, member string, live *TranscriptTracker) {
	frozen := live.Settle()
	if frozen == nil {
		return
	}
	if *settled == nil {
		*settled = make(map[string]*TranscriptTracker)
	}
	*order = slices.DeleteFunc(*order, func(id string) bool { return id == member })
	*order = append(*order, member)
	(*settled)[member] = frozen
	for len(*order) > MaxSettledTranscripts {
		delete(*settled, (*order)[0])
		*order = (*order)[1:]
	}
}

// Bind attaches live transcript callbacks to cb for a new slice epoch.
func (t *TranscriptTracker) Bind(cb *llm.AgentCallbacks, sessionID, execution string, generation int) *TranscriptBinding {
	t.mu.Lock()
	epoch := t.snapshot.Epoch + 1
	t.snapshot = Transcript{SessionID: sessionID, Execution: execution, Generation: generation, Epoch: epoch, Revision: 1}
	t.acked, t.entries, t.provisional, t.provisionalBytes = 0, nil, nil, 0
	t.mu.Unlock()
	binding := &TranscriptBinding{live: t, epoch: epoch}
	update := func(fn func()) {
		t.mu.Lock()
		defer t.mu.Unlock()
		if !binding.current() {
			return
		}
		fn()
		t.bound()
		t.snapshot.Revision++
	}
	BindAbortObserver(cb, func(iteration, attempt int, _ error) {
		update(func() {
			if t.iteration == iteration && t.attempt == attempt {
				t.clearProvisional()
			}
		})
	})
	request := cb.OnModelRequest
	cb.OnModelRequest = func(iteration, attempt int) {
		update(func() {
			t.iteration, t.attempt = iteration, attempt
			t.clearProvisional()
		})
		if request != nil {
			request(iteration, attempt)
		}
	}
	start := cb.OnMessageStart
	cb.OnMessageStart = func(id string) {
		update(func() {
			t.clearProvisional()
			msg, size, truncated := BoundedMessage(messages.ChatMessage{Role: messages.MessageRoleAssistant, Metadata: map[string]any{messages.MetadataKeyDisplayID: id}})
			t.provisional, t.provisionalBytes = &msg, size
			t.snapshot.Truncated = t.snapshot.Truncated || truncated
		})
		if start != nil {
			start(id)
		}
	}
	text := func(chunk string, apply func(*messages.ChatMessage, string) bool) {
		if chunk == "" {
			return
		}
		update(func() {
			if t.provisional == nil {
				return
			}
			// Bound before concatenation, so a huge provider chunk cannot create
			// an unbounded retained string (or retain its backing allocation).
			remaining := max(0, MaxMessageBytes-t.provisionalBytes)
			if remaining == 0 {
				t.snapshot.Truncated = true
				return
			}
			if len(chunk) > remaining {
				chunk = utf8Prefix(chunk, remaining)
				t.snapshot.Truncated = true
			}
			if !apply(t.provisional, chunk) {
				t.snapshot.Truncated = true
				return
			}
			msg, size, truncated := BoundedMessage(*t.provisional)
			t.provisional, t.provisionalBytes = &msg, size
			t.snapshot.Truncated = t.snapshot.Truncated || truncated
		})
	}
	content := cb.OnContent
	cb.OnContent = func(chunk string) {
		text(chunk, func(m *messages.ChatMessage, chunk string) bool {
			n := len(m.TextBlocks)
			sameFinal := n != 0 && m.TextBlocks[n-1].Phase == messages.PhaseFinalAnswer
			if len(m.Content) >= maxPayloadBytes && sameFinal && len(m.TextBlocks[n-1].Text) >= maxPayloadBytes {
				return false
			}
			m.Content += chunk
			if sameFinal {
				m.TextBlocks[n-1].Text += chunk
			} else {
				m.TextBlocks = append(m.TextBlocks, messages.AssistantText{Phase: messages.PhaseFinalAnswer, Text: chunk})
			}
			return true
		})
		if content != nil {
			content(chunk)
		}
	}
	reasoning := cb.OnReasoning
	cb.OnReasoning = func(chunk string) {
		text(chunk, func(m *messages.ChatMessage, chunk string) bool {
			if len(m.Reasoning) >= maxPayloadBytes {
				return false
			}
			m.Reasoning += chunk
			return true
		})
		if reasoning != nil {
			reasoning(chunk)
		}
	}
	commentary := cb.OnCommentary
	cb.OnCommentary = func(block messages.AssistantText, start bool) {
		text(block.Text, func(m *messages.ChatMessage, chunk string) bool {
			if n := len(m.TextBlocks); !start && n != 0 && m.TextBlocks[n-1].ID == block.ID && m.TextBlocks[n-1].Phase == messages.PhaseCommentary {
				if len(m.TextBlocks[n-1].Text) >= maxPayloadBytes {
					return false
				}
				m.TextBlocks[n-1].Text += chunk
			} else {
				if len(m.TextBlocks) >= MaxMessageItems {
					return false
				}
				m.TextBlocks = append(m.TextBlocks, messages.AssistantText{ID: block.ID, Phase: messages.PhaseCommentary, Text: chunk})
			}
			return true
		})
		if commentary != nil {
			commentary(block, start)
		}
	}
	accepted := cb.OnMessage
	cb.OnMessage = func(index int, msg messages.ChatMessage) {
		update(func() {
			// Admitted input is checkpointed BEFORE Agent appends/observes it.
			if index < t.acked {
				return
			}
			if t.provisional != nil && msg.DisplayID() == t.provisional.DisplayID() {
				t.clearProvisional()
			}
			t.put(index, msg)
		})
		if accepted != nil {
			accepted(index, msg)
		}
	}
	result := cb.OnToolResult
	cb.OnToolResult = func(call messages.ChatMessageToolCall, msg messages.ChatMessage) {
		update(func() { t.put(-1, msg) })
		if result != nil {
			result(call, msg)
		}
	}
	return binding
}

func (b *TranscriptBinding) current() bool {
	return b.live.snapshot.Epoch == b.epoch && !b.live.snapshot.Settled
}

// Acked returns the number of generated messages acknowledged by durable
// checkpoints on this binding's tracker.
func (b *TranscriptBinding) Acked() int {
	b.live.mu.Lock()
	defer b.live.mu.Unlock()
	return b.live.acked
}

// EntryCount returns the number of unacknowledged entries retained in the
// binding's tracker.
func (b *TranscriptBinding) EntryCount() int {
	b.live.mu.Lock()
	defer b.live.mu.Unlock()
	return len(b.live.entries)
}

// Snapshot returns an independent copy of the tracker's current live
// transcript.
func (b *TranscriptBinding) Snapshot() (Transcript, bool) {
	return b.live.Snapshot()
}

// Checkpoint holds the display mutex through the durable transaction AND its
// acknowledgement. No reader can observe a new base with an old live suffix.
func (b *TranscriptBinding) Checkpoint(c llm.AgentCheckpoint, commit func() (int64, error)) error {
	if b == nil {
		_, err := commit()
		return err
	}
	live := b.live
	live.mu.Lock()
	defer live.mu.Unlock()
	if !b.current() {
		return errors.New("live transcript checkpoint was fenced")
	}
	if len(c.Generated) < live.acked {
		return errors.New("live transcript checkpoint prefix regressed")
	}
	next, err := commit()
	if err != nil {
		return err
	}
	live.snapshot.BaseSequence = next
	live.snapshot.Ready = live.snapshot.Ready || c.Request
	ids := make(map[string]bool)
	for _, msg := range c.Generated[live.acked:] {
		if id := msg.DisplayID(); id != "" {
			ids[id] = true
		}
	}
	live.acked = len(c.Generated)
	live.entries = slices.DeleteFunc(live.entries, func(e transcriptEntry) bool {
		return e.index >= 0 && e.index < live.acked || ids[e.message.DisplayID()]
	})
	if live.provisional != nil && ids[live.provisional.DisplayID()] {
		live.clearProvisional()
	}
	if len(live.entries) == 0 && live.provisional == nil {
		live.snapshot.Truncated = false
	}
	live.snapshot.Revision++
	return nil
}

func (t *TranscriptTracker) clearProvisional() {
	t.provisional, t.provisionalBytes = nil, 0
}

func (t *TranscriptTracker) put(index int, input messages.ChatMessage) {
	msg, size, truncated := BoundedMessage(input)
	t.snapshot.Truncated = t.snapshot.Truncated || truncated
	if msg.Role == messages.MessageRoleAssistant {
		for n := range t.entries {
			t.entries[n].pinned = false
		}
	}
	entry := transcriptEntry{index: index, message: msg, bytes: size, pinned: len(msg.ToolCalls) > 0}
	for n, old := range t.entries {
		if index >= 0 && old.index == index || msg.DisplayID() != "" && old.message.DisplayID() == msg.DisplayID() {
			t.entries[n] = entry
			t.order()
			return
		}
	}
	t.entries = append(t.entries, entry)
	t.order()
}

func (t *TranscriptTracker) order() {
	ordered := true
	for i, entry := range t.entries {
		if entry.index < 0 || (i > 0 && t.entries[i-1].index > entry.index) {
			ordered = false
			break
		}
	}
	if ordered {
		return
	}
	// Immediate parallel results use declaration order until their canonical
	// generated indices arrive. Provider IDs can repeat or be absent even in
	// one batch; only legacy calls without a host identity use provider IDs.
	type toolIdentity struct {
		host bool
		id   string
	}
	key := func(displayID, providerID string) toolIdentity {
		if displayID != "" {
			return toolIdentity{host: true, id: displayID}
		}
		return toolIdentity{id: providerID}
	}
	order := make(map[toolIdentity]int)
	count := 0
	for _, entry := range t.entries {
		for _, call := range entry.message.ToolCalls {
			id := key(call.DisplayID, call.ID)
			if _, exists := order[id]; !exists && id.id != "" {
				order[id] = count
			}
			count++
		}
	}
	rank := func(msg messages.ChatMessage) int {
		if n, ok := order[key(msg.DisplayID(), msg.ToolCallID)]; ok {
			return n
		}
		return count // unmatched results remain in arrival order after known calls
	}
	slices.SortStableFunc(t.entries, func(a, b transcriptEntry) int {
		if a.index >= 0 && b.index >= 0 {
			return cmp.Compare(a.index, b.index)
		}
		if a.index >= 0 {
			return -1
		}
		if b.index >= 0 {
			return 1
		}
		return cmp.Compare(rank(a.message), rank(b.message))
	})
}

func (t *TranscriptTracker) bound() {
	bytes, count := t.provisionalBytes, len(t.entries)
	if t.provisional != nil {
		count++
	}
	for _, entry := range t.entries {
		bytes += entry.bytes
	}
	for count > MaxTranscriptMessages || bytes > MaxTranscriptBytes {
		n := slices.IndexFunc(t.entries, func(e transcriptEntry) bool { return !e.pinned })
		if n < 0 {
			n = 0
		}
		if len(t.entries) == 0 {
			break
		}
		bytes -= t.entries[n].bytes
		t.entries = slices.Delete(t.entries, n, n+1)
		count--
		t.snapshot.Truncated = true
	}
}

func utf8Prefix(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// BoundedMessage copies only bounded display scalars and artifact handles from
// input; no opaque provider state, nested graphs, inline images, or error
// objects can escape into the live transcript buffer.
func BoundedMessage(input messages.ChatMessage) (messages.ChatMessage, int, bool) {
	left, truncated := MaxMessageBytes, false
	takeLimit := func(s string, cap int) string {
		limit := min(left, cap)
		if len(s) > limit {
			s, truncated = utf8Prefix(s, limit), true
		}
		left -= len(s)
		return strings.Clone(s)
	}
	take := func(s string) string { return takeLimit(s, maxPayloadBytes) }
	identity := func(s string) string { return takeLimit(s, 256) }
	msg := messages.ChatMessage{Metadata: map[string]any{messages.MetadataKeyDisplayID: identity(input.DisplayID())}}
	msg.Role, msg.ToolCallID, msg.ToolName, msg.StopReason = identity(input.Role), identity(input.ToolCallID), identity(input.ToolName), messages.StopReason(identity(string(input.StopReason)))
	// Reserve every primary call identity before provider IDs, names or
	// payloads. At most 64 identities of 256 bytes fit within the message cap;
	// budgeting whole calls in one pass can erase the last calls' host IDs.
	for n, call := range input.ToolCalls {
		if n == MaxMessageItems {
			truncated = true
			break
		}
		bounded := messages.ChatMessageToolCall{DisplayID: identity(call.DisplayID)}
		if call.DisplayID == "" {
			bounded.ID = identity(call.ID)
		}
		msg.ToolCalls = append(msg.ToolCalls, bounded)
	}
	// Reserve all artifact handles before any optional descriptors. A clipped
	// ID is not a usable handle: omit the whole part instead, remembering its
	// source index so later payload copying cannot attach text to another ref.
	partSources := make([]int, 0, min(len(input.Parts), MaxMessageItems))
	for n, part := range input.Parts {
		if n == MaxMessageItems {
			truncated = true
			break
		}
		p := messages.ContentPart{}
		if part.ImageData != "" || part.ImageURL != "" {
			truncated = true
		}
		if ref := part.Artifact; ref != nil {
			if ref.ID == "" || len(ref.ID) > 256 || len(ref.ID) > left {
				truncated = true
				continue
			}
			p.Artifact = &artifacts.Ref{ID: identity(ref.ID), Bytes: ref.Bytes, Lines: ref.Lines}
		}
		msg.Parts = append(msg.Parts, p)
		partSources = append(partSources, n)
	}
	// Keep each part's type ahead of the potentially large human-readable
	// descriptors too, so ordinary artifact kinds survive truncation intact.
	for n, source := range partSources {
		part := input.Parts[source]
		msg.Parts[n].Type = identity(part.Type)
		if part.Artifact != nil {
			msg.Parts[n].Artifact.Kind = artifacts.Kind(identity(string(part.Artifact.Kind)))
		}
	}
	for n, source := range partSources {
		part, p := input.Parts[source], &msg.Parts[n]
		p.MimeType, p.FileName, p.Reference = identity(part.MimeType), identity(part.FileName), identity(part.Reference)
		if ref := part.Artifact; ref != nil {
			p.Artifact.MIMEType, p.Artifact.Name, p.Artifact.ImageToken, p.Artifact.Reference = identity(ref.MIMEType), identity(ref.Name), identity(ref.ImageToken), identity(ref.Reference)
		}
	}
	for n := range msg.ToolCalls {
		if msg.ToolCalls[n].DisplayID != "" {
			msg.ToolCalls[n].ID = identity(input.ToolCalls[n].ID)
		}
		msg.ToolCalls[n].Name = identity(input.ToolCalls[n].Name)
	}
	for _, key := range []string{messages.MetadataKeyIsError, messages.MetadataKeyToolSucceeded, messages.MetadataKeyAgentSynthetic, messages.MetadataKeyThinkingMillis, messages.MetadataKeyToolMillis} {
		switch value := input.Metadata[key].(type) {
		case bool, int, int64, float64:
			msg.Metadata[key] = value
		}
	}
	for n := range msg.ToolCalls {
		msg.ToolCalls[n].Arguments = take(input.ToolCalls[n].Arguments)
	}
	for n, source := range partSources {
		msg.Parts[n].Text = take(input.Parts[source].Text)
	}
	msg.Content, msg.Reasoning = take(input.Content), take(input.Reasoning)
	for n, block := range input.TextBlocks {
		if n == MaxMessageItems {
			truncated = true
			break
		}
		msg.TextBlocks = append(msg.TextBlocks, messages.AssistantText{ID: take(block.ID), Phase: messages.AssistantPhase(take(string(block.Phase))), Text: take(block.Text)})
	}
	for _, key := range []string{messages.MetadataKeyDisplayReasoning, messages.MetadataKeyError} {
		if value, ok := input.Metadata[key].(string); ok {
			msg.Metadata[key] = take(value)
		}
	}
	return msg, MaxMessageBytes - left, truncated
}
