package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
)

func testRecallRef(kind artifacts.Kind, name, body string) artifacts.Ref {
	return artifacts.RefForBlob(artifacts.Blob{
		Kind:     kind,
		MIMEType: "text/plain",
		Name:     name,
		Data:     []byte(body),
	})
}

func readArtifactCall(id string, args map[string]any) messages.ChatMessageToolCall {
	raw, _ := json.Marshal(args)
	return messages.ChatMessageToolCall{ID: id, Name: llm.BuiltinReadArtifact, Arguments: string(raw)}
}

func restoreArtifactCall(id, artifactID, path string) messages.ChatMessageToolCall {
	raw, _ := json.Marshal(map[string]any{"id": artifactID, "path": path})
	return messages.ChatMessageToolCall{ID: id, Name: llm.BuiltinRestoreArtifact, Arguments: string(raw)}
}

func readTranscriptCall(id string, args map[string]any) messages.ChatMessageToolCall {
	raw, _ := json.Marshal(args)
	return messages.ChatMessageToolCall{ID: id, Name: llm.BuiltinReadTranscript, Arguments: string(raw)}
}

func listArtifactsCall(id string, args map[string]any) messages.ChatMessageToolCall {
	raw, _ := json.Marshal(args)
	return messages.ChatMessageToolCall{ID: id, Name: llm.BuiltinListArtifacts, Arguments: string(raw)}
}

func readArtifactToolDataResult(t *testing.T, call messages.ChatMessageToolCall, ref artifacts.Ref, content string) messages.ChatMessage {
	t.Helper()
	b, err := json.Marshal(ref)
	if err != nil {
		t.Fatal(err)
	}
	var data any
	if err := json.Unmarshal(b, &data); err != nil {
		t.Fatal(err)
	}
	msg := messages.ChatMessage{
		Role:       messages.MessageRoleTool,
		ToolCallID: call.ID,
		ToolName:   call.Name,
		Content:    content,
		Metadata:   map[string]any{"tool_data": data},
	}
	msg.SetToolSucceeded(true)
	return msg
}

func TestSummarizeRecallToolArgs(t *testing.T) {
	ref := testRecallRef(artifacts.KindText, "results.json", "hello")
	short := turnui.ShortArtifactID(ref.ID)

	cases := []struct {
		tool string
		args string
		want string
	}{
		{llm.BuiltinReadArtifact, fmt.Sprintf(`{"id":%q}`, ref.ID), short},
		{llm.BuiltinReadArtifact, fmt.Sprintf(`{"id":%q,"query":"FAIL"}`, ref.ID), fmt.Sprintf(`%s (query "FAIL")`, short)},
		{llm.BuiltinReadArtifact, fmt.Sprintf(`{"id":%q,"offset":201,"limit":200}`, ref.ID), fmt.Sprintf(`%s (lines 201-400)`, short)},
		{llm.BuiltinReadArtifact, fmt.Sprintf(`{"id":%q,"byte_offset":65536}`, ref.ID), fmt.Sprintf(`%s (from byte 65536)`, short)},
		{llm.BuiltinRestoreArtifact, fmt.Sprintf(`{"id":%q,"path":"out/fixture.json"}`, ref.ID), fmt.Sprintf(`out/fixture.json (from %s)`, short)},
		{llm.BuiltinReadTranscript, `{}`, ``},
		{llm.BuiltinReadTranscript, `{"query":"sandbox"}`, `(query "sandbox")`},
		{llm.BuiltinReadTranscript, `{"offset":120,"limit":201}`, `(lines 120-320)`},
		{llm.BuiltinReadTranscript, `{"byte_offset":4096}`, `(from byte 4096)`},
		{llm.BuiltinListArtifacts, `{}`, ``},
		{llm.BuiltinListArtifacts, `{"offset":1}`, ``},
		{llm.BuiltinListArtifacts, `{"offset":51}`, `from #51`},
	}
	for _, tc := range cases {
		if got := turnui.SummarizeToolArgs(tc.tool, tc.args); got != tc.want {
			t.Errorf("summarizeToolArgs(%s, %s) = %q, want %q", tc.tool, tc.args, got, tc.want)
		}
	}
}

func TestReadArtifactCollapsedProvenanceAndDeduplication(t *testing.T) {
	withDisplayTTY(t)
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	m := r.model
	m.beginTurn("work")
	ui := &gotuiTurnUI{repl: r, model: m, config: r.config, turnID: m.turnID}

	// Step 0: overflowed bash test run produces an artifact with generic name bash.txt.
	bashRef := testRecallRef(artifacts.KindText, "bash.txt", "FAIL TestSomething")
	testCall := bashCall("t1", "go test ./...")
	ui.ModelAttemptStarted(0, 0)
	ui.AppendToolStart([]messages.ChatMessageToolCall{testCall})
	ui.AppendToolEnd(testCall, "preview", time.Millisecond, errors.New("exit 1"))
	bashResult := messages.ChatMessage{
		Role:       messages.MessageRoleTool,
		ToolCallID: testCall.ID,
		ToolName:   testCall.Name,
		Content:    "preview",
		Parts:      []messages.ContentPart{{Type: "artifact", Artifact: &bashRef}},
	}
	bashResult.SetToolSucceeded(false)
	ui.AppendToolResult(testCall, bashResult)

	// Step 1: read_artifact searches that bash output; even though read_artifact's
	// own tool_data carries name "bash.txt", the richer local bash command survives.
	searchCall := readArtifactCall("r1", map[string]any{"id": bashRef.ID, "query": "FAIL"})
	ui.ModelAttemptStarted(1, 0)
	ui.AppendToolStart([]messages.ChatMessageToolCall{searchCall})
	if got := chunkHeaders(onlyChunks(t, m)); !slices.Equal(got, []string{"tests failed", `searching output of go test ./... for "FAIL"`}) {
		t.Fatalf("live headers = %q", got)
	}
	ui.AppendToolEnd(searchCall, "1: FAIL TestSomething", time.Millisecond, nil)
	ui.AppendToolResult(searchCall, readArtifactToolDataResult(t, searchCall, bashRef, "1: FAIL TestSomething"))

	if got := chunkHeaders(onlyChunks(t, m)); !slices.Equal(got, []string{"tests failed", `searched output of go test ./... for "FAIL"`}) {
		t.Fatalf("settled headers = %q", got)
	}

	// Step 2: paging the same artifact deduplicates silently into one read.
	pageCall := readArtifactCall("r2", map[string]any{"id": bashRef.ID, "offset": 201, "limit": 200})
	ui.ModelAttemptStarted(2, 0)
	ui.AppendToolStart([]messages.ChatMessageToolCall{pageCall})
	ui.AppendToolEnd(pageCall, "201: ok", time.Millisecond, nil)
	ui.AppendToolResult(pageCall, readArtifactToolDataResult(t, pageCall, bashRef, "201: ok"))

	if got := chunkHeaders(onlyChunks(t, m)); !slices.Equal(got, []string{"tests failed", "read output of go test ./..."}) {
		t.Fatalf("deduplicated headers = %q", got)
	}

	// Step 3: reading a second, worker-published artifact updates from short hash to
	// its filename when tool_data arrives, and groups both into "read 2 artifacts".
	workerRef := testRecallRef(artifacts.KindText, "nested/results.json", `{"ok":true}`)
	workerCall := readArtifactCall("r3", map[string]any{"id": workerRef.ID})
	ui.ModelAttemptStarted(3, 0)
	ui.AppendToolStart([]messages.ChatMessageToolCall{workerCall})
	wantLive := fmt.Sprintf("reading artifact %s", turnui.ShortArtifactID(workerRef.ID))
	if got := chunkHeaders(onlyChunks(t, m)); !slices.Equal(got, []string{"tests failed", wantLive}) {
		t.Fatalf("worker live headers = %q, want %q", got, wantLive)
	}
	ui.AppendToolEnd(workerCall, "1: ok", time.Millisecond, nil)
	ui.AppendToolResult(workerCall, readArtifactToolDataResult(t, workerCall, workerRef, "1: ok"))

	if got := chunkHeaders(onlyChunks(t, m)); !slices.Equal(got, []string{"tests failed", "read 2 artifacts"}) {
		t.Fatalf("two-artifact headers = %q", got)
	}
	if origin := m.artifactOrigins[workerRef.ID]; origin.label != "results.json" {
		t.Fatalf("worker artifact origin = %+v, want results.json", origin)
	}

	// Step 4: restore_artifact ends the shared run like an edit.
	restoreCall := restoreArtifactCall("w1", workerRef.ID, "out/fixture.json")
	ui.ModelAttemptStarted(4, 0)
	ui.AppendToolStart([]messages.ChatMessageToolCall{restoreCall})
	if got := chunkHeaders(onlyChunks(t, m)); !slices.Equal(got, []string{"tests failed", "read 2 artifacts", "restoring fixture.json"}) {
		t.Fatalf("restore live headers = %q", got)
	}
	ui.AppendToolEnd(restoreCall, "restored", time.Millisecond, nil)
	if got := chunkHeaders(onlyChunks(t, m)); !slices.Equal(got, []string{"tests failed", "read 2 artifacts", "restored fixture.json"}) {
		t.Fatalf("restore settled headers = %q", got)
	}

	// Step 5: a subsequent read of the worker artifact already knows its filename live.
	workerPage := readArtifactCall("r4", map[string]any{"id": workerRef.ID, "offset": 201, "limit": 200})
	ui.ModelAttemptStarted(5, 0)
	ui.AppendToolStart([]messages.ChatMessageToolCall{workerPage})
	if got := chunkHeaders(onlyChunks(t, m)); !slices.Equal(got, []string{"tests failed", "read 2 artifacts", "restored fixture.json", "reading results.json:201–400"}) {
		t.Fatalf("subsequent worker live headers = %q", got)
	}
	ui.AppendToolEnd(workerPage, "201: ok", time.Millisecond, nil)
	if got := chunkHeaders(onlyChunks(t, m)); !slices.Equal(got, []string{"tests failed", "read 2 artifacts", "restored fixture.json", "read results.json:201–400"}) {
		t.Fatalf("subsequent worker settled headers = %q", got)
	}
}

func TestRecallToolsChunkHeaders(t *testing.T) {
	refA := testRecallRef(artifacts.KindText, "report.md", "body a")
	shortA := turnui.ShortArtifactID(refA.ID)

	for _, tc := range []struct {
		name  string
		steps [][]messages.ChatMessageToolCall
		fail  []string
		deny  []string
		want  []string
	}{
		{
			name:  "unknown artifact fallback",
			steps: [][]messages.ChatMessageToolCall{{readArtifactCall("a", map[string]any{"id": refA.ID})}},
			want:  []string{"read artifact " + shortA},
		},
		{
			name:  "unknown artifact query",
			steps: [][]messages.ChatMessageToolCall{{readArtifactCall("a", map[string]any{"id": refA.ID, "query": "panic"})}},
			want:  []string{fmt.Sprintf(`searched artifact %s for "panic"`, shortA)},
		},
		{
			name:  "unknown artifact byte offset",
			steps: [][]messages.ChatMessageToolCall{{readArtifactCall("a", map[string]any{"id": refA.ID, "byte_offset": 65536})}},
			want:  []string{fmt.Sprintf("read artifact %s (from byte 65536)", shortA)},
		},
		{
			name:  "failed artifact search uses base verb",
			steps: [][]messages.ChatMessageToolCall{{readArtifactCall("a", map[string]any{"id": refA.ID, "query": "panic"})}},
			fail:  []string{"a"},
			want:  []string{fmt.Sprintf(`search artifact %s for "panic" · failed`, shortA)},
		},
		{
			name:  "read transcript plain",
			steps: [][]messages.ChatMessageToolCall{{readTranscriptCall("t", map[string]any{})}},
			want:  []string{"read transcript"},
		},
		{
			name:  "read transcript search",
			steps: [][]messages.ChatMessageToolCall{{readTranscriptCall("t", map[string]any{"query": "sandbox"})}},
			want:  []string{`searched transcript for "sandbox"`},
		},
		{
			name:  "read transcript line range",
			steps: [][]messages.ChatMessageToolCall{{readTranscriptCall("t", map[string]any{"offset": 120, "limit": 201})}},
			want:  []string{"read transcript (lines 120–320)"},
		},
		{
			name: "multiple transcript reads deduplicate",
			steps: [][]messages.ChatMessageToolCall{
				{readTranscriptCall("t1", map[string]any{"offset": 1, "limit": 200})},
				{readTranscriptCall("t2", map[string]any{"offset": 201, "limit": 200})},
			},
			want: []string{"read transcript"},
		},
		{
			name:  "list artifacts",
			steps: [][]messages.ChatMessageToolCall{{listArtifactsCall("l", map[string]any{})}},
			want:  []string{"listed artifacts"},
		},
		{
			name: "mixed reads artifacts transcript and commands",
			steps: [][]messages.ChatMessageToolCall{
				{readCall("a"), readCall("b")},
				{readArtifactCall("ar", map[string]any{"id": refA.ID})},
				{readTranscriptCall("tr", map[string]any{"query": "err"})},
				{listArtifactsCall("li", map[string]any{})},
				{bashCall("sh", "ls")},
			},
			want: []string{fmt.Sprintf(`read 2 files, read artifact %s, searched transcript for "err", listed artifacts and ran a command`, shortA)},
		},
		{
			name: "edit and restore share an edit run",
			steps: [][]messages.ChatMessageToolCall{
				{editCall("e"), restoreArtifactCall("rs", refA.ID, "dir/out.json")},
			},
			want: []string{"edited e.go and restored out.json"},
		},
		{
			name:  "denied restore uses base verb",
			steps: [][]messages.ChatMessageToolCall{{restoreArtifactCall("rs", refA.ID, "dir/out.json")}},
			deny:  []string{"rs"},
			want:  []string{"restore out.json · denied"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := chunkTurn{steps: tc.steps, fail: tc.fail, deny: tc.deny}.run(t)
			if got := chunkHeaders(onlyChunks(t, m)); !slices.Equal(got, tc.want) {
				t.Fatalf("headers = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestReadArtifactImageLiveAndSettled(t *testing.T) {
	withDisplayTTY(t)
	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	m := r.model
	imgRef := artifacts.RefForBlob(artifacts.Blob{
		Kind:       artifacts.KindImage,
		MIMEType:   "image/png",
		Name:       "shots/shot.png",
		ImageToken: "[image #1]",
		Data:       []byte("fake-png"),
	})
	m.rememberArtifactAttachments(messages.ChatMessage{
		Role:  messages.MessageRoleUser,
		Parts: []messages.ContentPart{{Type: "image_artifact", Reference: "[image #1]", Artifact: &imgRef}},
	})

	m.beginTurn("look again")
	ui := &gotuiTurnUI{repl: r, model: m, config: r.config, turnID: m.turnID}
	call := readArtifactCall("r1", map[string]any{"id": imgRef.ID})
	ui.ModelAttemptStarted(0, 0)
	ui.AppendToolStart([]messages.ChatMessageToolCall{call})
	if got := chunkHeaders(onlyChunks(t, m)); !slices.Equal(got, []string{"viewing shot.png"}) {
		t.Fatalf("live image read_artifact headers = %q, want [viewing shot.png]", got)
	}
	ui.AppendToolEnd(call, "Attached image", time.Millisecond, nil)
	if got := chunkHeaders(onlyChunks(t, m)); !slices.Equal(got, []string{"viewed shot.png"}) {
		t.Fatalf("settled image read_artifact headers = %q, want [viewed shot.png]", got)
	}
}

func TestRecallExpandedInlineRows(t *testing.T) {
	ref := testRecallRef(artifacts.KindText, "results.json", "body")
	short := turnui.ShortArtifactID(ref.ID)

	render := func(call messages.ChatMessageToolCall, origin *artifactOrigin) string {
		row := toolDisclosureRow{callID: call.ID, label: turnui.ToolLabel(call), settled: true}
		row.setCall(call)
		if origin != nil {
			row.applyArtifactOrigin(*origin)
		}
		row.setLine(inlineToolPresentation(turnui.ToolPresentation{Outcome: turnui.ToolOutcomeOK, Lines: "8 lines"}))
		return plainStyledText(row.inlineLineAt(100, "/repo"))
	}

	cases := []struct {
		name   string
		call   messages.ChatMessageToolCall
		origin *artifactOrigin
		want   string
	}{
		{
			name:   "resolved read_artifact range",
			call:   readArtifactCall("1", map[string]any{"id": ref.ID, "offset": 1, "limit": 200}),
			origin: &artifactOrigin{label: "output of go test ./...", kind: artifacts.KindText, specific: true},
			want:   "  ✓ read artifact output of go test ./...:1–200 · 8 lines",
		},
		{
			name:   "resolved read_artifact query",
			call:   readArtifactCall("2", map[string]any{"id": ref.ID, "query": "regression"}),
			origin: &artifactOrigin{label: "results.json", kind: artifacts.KindText, specific: true},
			want:   `  ✓ read artifact results.json (query "regression") · 8 lines`,
		},
		{
			name: "unresolved read_artifact avoids duplicate artifact word",
			call: readArtifactCall("3", map[string]any{"id": ref.ID}),
			want: fmt.Sprintf("  ✓ read artifact %s · 8 lines", short),
		},
		{
			name: "restore_artifact uses relative path",
			call: restoreArtifactCall("4", ref.ID, "/repo/out/fixture.json"),
			want: "  ✓ restore out/fixture.json · 8 lines",
		},
		{
			name: "read_transcript query",
			call: readTranscriptCall("5", map[string]any{"query": "sandbox"}),
			want: `  ✓ read transcript (query "sandbox") · 8 lines`,
		},
		{
			name: "list_artifacts offset",
			call: listArtifactsCall("6", map[string]any{"offset": 51}),
			want: "  ✓ list artifacts from #51 · 8 lines",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := render(tc.call, tc.origin); got != tc.want {
				t.Fatalf("inline row = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestHydrateResolvesArtifactOriginsBeyondResumedWindow(t *testing.T) {
	bashRef := testRecallRef(artifacts.KindText, "bash.txt", "huge test output")
	msgRef := testRecallRef(artifacts.KindText, "message.txt", "huge user prompt")
	grepRef := testRecallRef(artifacts.KindText, "grep.txt", "huge grep output")
	swarmRef := testRecallRef(artifacts.KindText, "swarm_read.json", `{"tasks":[]}`)

	var history []messages.ChatMessage
	// Turn 0 (older than resumedTurnLimit) produces several artifacts.
	bashC := messages.ChatMessageToolCall{ID: "b0", DisplayID: "d-b0", Name: "bash", Arguments: `{"command":"go test ./cmd/polly"}`}
	grepC := messages.ChatMessageToolCall{ID: "g0", DisplayID: "d-g0", Name: "grep", Arguments: `{"pattern":"TODO"}`}
	swarmC := messages.ChatMessageToolCall{ID: "s0", DisplayID: "d-s0", Name: "swarm_read", Arguments: `{"view":"tasks"}`}
	history = append(history,
		messages.ChatMessage{Role: messages.MessageRoleUser, Content: "big prompt", Parts: []messages.ContentPart{{Type: "artifact", Artifact: &msgRef}}},
		messages.ChatMessage{Role: messages.MessageRoleAssistant, ToolCalls: []messages.ChatMessageToolCall{bashC, grepC, swarmC}},
		func() messages.ChatMessage {
			msg := messages.ChatMessage{Role: messages.MessageRoleTool, ToolCallID: bashC.ID, ToolName: bashC.Name, Content: "preview", Parts: []messages.ContentPart{{Type: "artifact", Artifact: &bashRef}}, Metadata: map[string]any{messages.MetadataKeyDisplayID: bashC.DisplayID}}
			msg.SetToolSucceeded(true)
			return msg
		}(),
		func() messages.ChatMessage {
			msg := messages.ChatMessage{Role: messages.MessageRoleTool, ToolCallID: grepC.ID, ToolName: grepC.Name, Content: "preview", Parts: []messages.ContentPart{{Type: "artifact", Artifact: &grepRef}}, Metadata: map[string]any{messages.MetadataKeyDisplayID: grepC.DisplayID}}
			msg.SetToolSucceeded(true)
			return msg
		}(),
		func() messages.ChatMessage {
			msg := messages.ChatMessage{Role: messages.MessageRoleTool, ToolCallID: swarmC.ID, ToolName: swarmC.Name, Content: "preview", Parts: []messages.ContentPart{{Type: "artifact", Artifact: &swarmRef}}, Metadata: map[string]any{messages.MetadataKeyDisplayID: swarmC.DisplayID}}
			msg.SetToolSucceeded(true)
			return msg
		}(),
		messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "done 0"},
	)

	// Push turn 0 outside resumedTurnLimit.
	for i := 1; i <= resumedTurnLimit; i++ {
		history = append(history,
			messages.ChatMessage{Role: messages.MessageRoleUser, Content: fmt.Sprintf("turn %d", i)},
			messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: fmt.Sprintf("reply %d", i)},
		)
	}

	// Final visible turn reads the old artifacts in separate assistant messages
	// split by edits so each gets its own chunk header.
	readBash := readArtifactCall("rb", map[string]any{"id": bashRef.ID})
	readMsg := readArtifactCall("rm", map[string]any{"id": msgRef.ID})
	readGrep := readArtifactCall("rg", map[string]any{"id": grepRef.ID})
	readSwarm := readArtifactCall("rs", map[string]any{"id": swarmRef.ID})
	okTool := func(c messages.ChatMessageToolCall) messages.ChatMessage {
		msg := messages.ChatMessage{Role: messages.MessageRoleTool, ToolCallID: c.ID, ToolName: c.Name, Content: "1: ok"}
		msg.SetToolSucceeded(true)
		return msg
	}
	history = append(history,
		messages.ChatMessage{Role: messages.MessageRoleUser, Content: "inspect old artifacts"},
		messages.ChatMessage{Role: messages.MessageRoleAssistant, ToolCalls: []messages.ChatMessageToolCall{readBash}},
		okTool(readBash),
		messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "checked bash"},
		messages.ChatMessage{Role: messages.MessageRoleAssistant, ToolCalls: []messages.ChatMessageToolCall{readMsg}},
		okTool(readMsg),
		messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "checked msg"},
		messages.ChatMessage{Role: messages.MessageRoleAssistant, ToolCalls: []messages.ChatMessageToolCall{readGrep}},
		okTool(readGrep),
		messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "checked grep"},
		messages.ChatMessage{Role: messages.MessageRoleAssistant, ToolCalls: []messages.ChatMessageToolCall{readSwarm}},
		okTool(readSwarm),
		messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "all checked"},
	)

	m := newReplModel()
	m.hydrateHistory(history, "ctx")

	var ids []int64
	for id := range m.toolDisclosures.all() {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	var headers []string
	for _, id := range ids {
		chunks := m.activityChunks(nil, []int64{id})
		headers = append(headers, chunkHeaders(chunks)...)
	}
	want := []string{
		"read output of go test ./cmd/polly",
		"read earlier message",
		`read output of grep "TODO"`,
		"read swarm_read.json",
	}
	if !slices.Equal(headers, want) {
		t.Fatalf("hydrated headers = %q, want %q", headers, want)
	}

	// childDisplayCopy retains artifactOrigins, and reset clears them.
	copied := childDisplayCopy(m)
	if copied.artifactOrigins[bashRef.ID].label != "output of go test ./cmd/polly" {
		t.Fatalf("childDisplayCopy lost artifactOrigins: %+v", copied.artifactOrigins)
	}
	if err := m.restoreQueuedImagesAfterReset(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if len(m.artifactOrigins) != 0 {
		t.Fatalf("reset left stale artifactOrigins: %+v", m.artifactOrigins)
	}
}
