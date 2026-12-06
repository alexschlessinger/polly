package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/markdown"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/termimg"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/images"
	"github.com/alexschlessinger/pollytool/messages"
	tcell "github.com/gdamore/tcell/v3"
	ui "github.com/metaspartan/gotui/v5"
)

func TestRenderMarkdownWithLocalImages(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "chart.png")
	writeImageFixture(t, path, 8, 4)

	rendered, images, _ := markdown.RenderWithLocalImages("before\n\n![latency chart](chart.png)\n\nafter", dir, false)
	if len(images) != 1 {
		t.Fatalf("images = %d, want 1", len(images))
	}
	if images[0].Path != path || images[0].Alt != "latency chart" || images[0].DisplayPath != "chart.png" {
		t.Fatalf("image = %#v", images[0])
	}
	if images[0].Width != 8 || images[0].Height != 4 {
		t.Fatalf("image dimensions = %dx%d, want 8x4", images[0].Width, images[0].Height)
	}
	if got := strings.Count(rendered, string(style.ImageMarker(0))); got != style.ThumbnailRows {
		t.Fatalf("marker rows = %d, want %d\n%s", got, style.ThumbnailRows, rendered)
	}
	if !strings.Contains(rendered, "latency chart · chart.png") {
		t.Fatalf("rendered caption missing: %q", rendered)
	}

	plain := renderMarkdown("![latency chart](chart.png)")
	if strings.ContainsRune(plain, style.ImageMarker(0)) {
		t.Fatalf("ordinary markdown renderer leaked an image marker: %q", plain)
	}
}

func TestRenderMarkdownWithLocalImagesSanitizesPrivateMarkers(t *testing.T) {
	dir := t.TempDir()
	marker := string(style.ImageMarker(0))
	filename := "chart" + marker + ".png"
	path := filepath.Join(dir, filename)
	writeImageFixture(t, path, 8, 4)

	rendered, images, _ := markdown.RenderWithLocalImages(
		"before"+marker+"\n\n`code"+marker+"`\n\n![ok]("+filename+")", dir, false,
	)
	if len(images) != 1 || images[0].Path != path {
		t.Fatalf("resolved images = %#v", images)
	}
	if got := strings.Count(rendered, marker); got != style.ThumbnailRows {
		t.Fatalf("rendered Markdown contains %d marker runes, want %d generated slot rows", got, style.ThumbnailRows)
	}
	plain := plainStyledText(style.StripImageMarkers(rendered))
	if !strings.Contains(plain, "before") || !strings.Contains(plain, "code") {
		t.Fatalf("sanitizing markers damaged source text: %q", plain)
	}
	_, spans := transcriptBlockRowsWithImages(rendered, false, 80, images, true, 10, 20)
	if len(spans) != 1 {
		t.Fatalf("source marker produced %d image spans, want one: %#v", len(spans), spans)
	}
}

func TestExpandedReasoningCannotClaimAdjacentToolImage(t *testing.T) {
	withDisplayTTY(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "shot.png")
	writeImageFixture(t, path, 8, 4)

	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	m := r.model
	m.imageBaseDir = dir
	m.beginTurn("inspect image")
	tui := &gotuiTurnUI{repl: r, model: r.model, config: r.config}

	marker := string(style.ImageMarker(0))
	tui.ShowThinking("provider " + marker + " reasoning survives")
	reasoning := m.currentReasoningRecord()
	if reasoning == nil || !m.toggleReasoning(reasoning.id, 80) {
		t.Fatal("reasoning disclosure did not expand")
	}

	call := messages.ChatMessageToolCall{ID: "image", Name: "screenshot"}
	tui.AppendToolStart([]messages.ChatMessageToolCall{call})
	tui.AppendToolEnd(call, "wrote shot.png", time.Millisecond, nil)
	tui.AppendToolMedia(call, turnui.InspectionTranscriptImages(testToolImageResult(t, path, call.ID), nil))
	tool := m.currentToolDisclosure()
	if tool == nil || !m.lineOpenOf(tool) {
		t.Fatal("the tool record did not open with its line")
	}

	m.refreshReasoningRecords(80)
	var activity transcriptDisplayBlock
	for _, block := range m.transcriptDisplayEntries(80) {
		if len(block.reasoningIDs) > 0 && len(block.toolDisclosureIDs) > 0 {
			activity = block
			break
		}
	}
	if len(activity.images) != 1 {
		t.Fatalf("merged activity images = %#v, want one tool image", activity.images)
	}
	if got := strings.Count(activity.text, marker); got != style.InspectionThumbnailRows {
		t.Fatalf("merged activity contains %d slot markers, want %d image-viewed rows", got, style.InspectionThumbnailRows)
	}
	visible := strings.Join(transcriptRowsText(m.transcriptRows(80)), "\n")
	if !strings.Contains(visible, "provider") || !strings.Contains(visible, "reasoning survives") {
		t.Fatalf("tool image consumed expanded reasoning row: %q", visible)
	}
}

func TestRenderMarkdownLeavesRemoteAndMissingImagesAsLinks(t *testing.T) {
	dir := t.TempDir()
	rendered, images, _ := markdown.RenderWithLocalImages("![remote](https://example.com/a.png) ![missing](missing.png)", dir, false)
	if len(images) != 0 {
		t.Fatalf("images = %#v, want none", images)
	}
	if strings.ContainsRune(rendered, style.ImageMarker(0)) {
		t.Fatalf("rendered leaked an image marker: %q", rendered)
	}
	if !strings.Contains(rendered, "https://example.com/a.png") || !strings.Contains(rendered, "missing.png") {
		t.Fatalf("fallback links missing: %q", rendered)
	}
}

func TestTranscriptImageSlotsCollapseWithoutNativeBackend(t *testing.T) {
	img := style.Image{Path: "/tmp/chart.png", DisplayPath: "chart.png", Alt: "chart", Width: 8, Height: 4}
	text := style.RenderImages([]style.Image{img}, "")

	fallbackRows, fallbackSpans := transcriptBlockRowsWithImages(text, false, 80, []style.Image{img}, false, 10, 20)
	if len(fallbackRows) != 1 || len(fallbackSpans) != 0 {
		t.Fatalf("fallback rows/spans = %d/%d, want 1/0", len(fallbackRows), len(fallbackSpans))
	}

	nativeRows, nativeSpans := transcriptBlockRowsWithImages(text, false, 80, []style.Image{img}, true, 10, 20)
	if len(nativeRows) != 1+style.ThumbnailRows {
		t.Fatalf("native rows = %d, want %d", len(nativeRows), 1+style.ThumbnailRows)
	}
	if len(nativeSpans) != 1 || nativeSpans[0].row != 1 || nativeSpans[0].x != 0 || nativeSpans[0].cols != 40 || nativeSpans[0].rows != style.ThumbnailRows || !nativeSpans[0].fitByRows {
		t.Fatalf("native spans = %#v", nativeSpans)
	}
	for _, row := range nativeRows {
		for _, cell := range row {
			if _, marker := style.ImageMarkerIndex(cell.Rune); marker {
				t.Fatalf("private marker reached final cells: %#v", cell)
			}
		}
	}
}

func TestAssistantMarkdownAttachesImageSidecar(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "result.png")
	writeImageFixture(t, path, 4, 4)

	m := newReplModel()
	m.imageBaseDir = dir
	m.appendAssistant("![result](result.png)")
	m.renderPendingMarkdown()
	if len(m.transcript[m.currentAssistant].images) != 1 {
		t.Fatalf("assistant sidecar = %#v", m.transcript)
	}
}

// Tool output that quotes an image path or Markdown image syntax must not grow
// an image sidecar; only tool-generated media (inspection images) renders.
func TestToolOutputPathDoesNotAttachImageSidecar(t *testing.T) {
	withDisplayTTY(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "result.png")
	writeImageFixture(t, path, 4, 4)

	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	r.model.imageBaseDir = dir
	r.model.busy = true
	tui := &gotuiTurnUI{repl: r, model: r.model, config: r.config}
	call := messages.ChatMessageToolCall{ID: "image-call", Name: "screenshot"}
	tui.AppendToolStart([]messages.ChatMessageToolCall{call})
	tui.AppendToolEnd(call, "![result](result.png)\n"+path, time.Millisecond, nil)
	record := r.model.currentToolDisclosure()
	if record == nil || r.model.lineOpenOf(record) || len(record.rows) != 1 {
		t.Fatalf("tool record = %#v", record)
	}
	toolIndex := record.transcriptIndex
	if got := len(r.model.transcript[toolIndex].images); got != 0 {
		t.Fatalf("collapsed tool entry sidecars = %d, want 0", got)
	}
	if !r.model.toggleToolDisclosure(record.id) {
		t.Fatal("tool disclosure did not expand")
	}
	if got := len(r.model.transcript[toolIndex].images); got != 0 {
		t.Fatalf("expanded tool entry sidecars = %d, want 0", got)
	}
	if strings.Contains(r.model.transcript[toolIndex].text, string(style.ImageMarker(0))) {
		t.Fatalf("tool detail leaked an image marker: %q", r.model.transcript[toolIndex].text)
	}
}

func TestTypedToolImageUsesIndependentCollapsedDisclosure(t *testing.T) {
	withDisplayTTY(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "inspected.png")
	writeImageFixture(t, path, 8, 4)
	result := testToolImageResult(t, path, "view-call")
	images := turnui.InspectionTranscriptImages(result, nil)
	if len(images) != 1 || !images[0].Inspection || images[0].MaxCols != style.InspectionThumbnailCols || images[0].MaxRows != style.InspectionThumbnailRows {
		t.Fatalf("inspection images = %#v", images)
	}

	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	r.model.busy = true
	tui := &gotuiTurnUI{repl: r, model: r.model, config: r.config}
	call := messages.ChatMessageToolCall{ID: "view-call", Name: "view_image", Arguments: `{"source":"inspected.png"}`}
	tui.AppendToolStart([]messages.ChatMessageToolCall{call})
	tui.AppendToolEnd(call, "Attached image inspected.png.", time.Millisecond, nil)
	tui.AppendToolMedia(call, images)

	record := r.model.currentToolDisclosure()
	if record == nil || r.model.lineOpenOf(record) || len(record.rows) != 1 || len(record.rows[0].inspectionImages) != 1 {
		t.Fatalf("collapsed typed-image disclosure = %#v", record)
	}
	toolIndex := record.transcriptIndex
	if got := len(r.model.transcript[toolIndex].images); got != 0 {
		t.Fatalf("collapsed tool entry sidecars = %d, want 0", got)
	}
	if plain := plainStyledText(style.StripImageMarkers(r.model.transcript[toolIndex].text)); strings.Contains(plain, "viewed ·") {
		t.Fatalf("collapsed tool entry leaked inspection detail: %q", plain)
	}

	var collapsed transcriptDisplayBlock
	for _, block := range r.model.transcriptDisplayEntries(100) {
		if len(block.toolDisclosureIDs) > 0 && block.toolDisclosureIDs[0] == record.id {
			collapsed = block
			break
		}
	}
	if plain := plainStyledText(collapsed.text); !strings.Contains(plain, "▸ Viewed inspected.png") || strings.Contains(plain, "viewed · inspected.png") {
		t.Fatalf("collapsed activity row = %q", plain)
	}
	if len(collapsed.images) != 0 {
		t.Fatalf("collapsed Images disclosure sidecars = %#v", collapsed.images)
	}

	rows := r.model.transcriptRows(100)
	r.model.disclosurePlacements[turnfmt.ActivityAll] = r.model.visibleDisclosurePlacements(fullViewport(len(rows), 100), turnfmt.ActivityAll)
	if hits := r.model.disclosurePlacements[turnfmt.ActivityAll]; len(hits) != 1 || hits[0].X != 0 || hits[0].Cols != len("> Viewed inspected.png") {
		t.Fatalf("activity hitboxes = %#v, want one header over its triangle and label", r.model.disclosurePlacements[turnfmt.ActivityAll])
	}
	p := r.model.disclosurePlacements[turnfmt.ActivityAll][0]
	if !r.model.toggleDisclosureAt(p.X, p.Y, 0) {
		t.Fatal("activity line did not expand")
	}
	if !r.model.lineOpenOf(record) {
		t.Fatalf("line toggle left the line closed: %#v", record)
	}

	var expanded transcriptDisplayBlock
	for _, block := range r.model.transcriptDisplayEntries(100) {
		if len(block.toolDisclosureIDs) > 0 && block.toolDisclosureIDs[0] == record.id {
			expanded = block
			break
		}
	}
	plain := plainStyledText(style.StripImageMarkers(expanded.text))
	if !strings.Contains(plain, "▾ Viewed inspected.png") || !strings.Contains(plain, "viewed · inspected.png · 8×4") {
		t.Fatalf("expanded Images disclosure = %q", plain)
	}
	if len(expanded.images) != 1 || strings.Count(expanded.text, string(style.ImageMarker(0))) != style.InspectionThumbnailRows {
		t.Fatalf("expanded inspection sidecars/markers = %#v / %q", expanded.images, expanded.text)
	}
	imageRows, spans := transcriptBlockRowsWithImages(expanded.text, false, 100, expanded.images, true, 10, 20)
	if len(spans) != 1 || spans[0].x != 2 || spans[0].cols != 24 || spans[0].rows != style.InspectionThumbnailRows || len(imageRows) < 1+style.InspectionThumbnailRows {
		t.Fatalf("compact inspection geometry rows/spans = %d/%#v", len(imageRows), spans)
	}
	// The images fold with the line.
	if !r.model.toggleToolDisclosure(record.id) || r.model.lineOpenOf(record) {
		t.Fatalf("folding the line left it open: %#v", record)
	}
}

func TestInspectionImagesLayOutInHorizontalStrips(t *testing.T) {
	inspection := func(name string, width, height int) style.Image {
		return style.Image{
			Path: filepath.Join("/shots", name), Width: width, Height: height, Inspection: true,
			MaxCols: style.InspectionThumbnailCols, MaxRows: style.InspectionThumbnailRows,
		}
	}
	landscape, portrait, other := inspection("a.png", 8, 4), inspection("b.png", 4, 8), inspection("c.png", 8, 4)
	wide, wider := inspection("w.png", 40, 4), inspection("x.png", 40, 4)
	type slot struct{ image, row, x, cols, rows int }
	for _, tc := range []struct {
		name   string
		width  int
		images []style.Image
		rows   int
		slots  []slot
	}{
		{"one strip", 100, []style.Image{landscape, portrait, other}, 7, []slot{{0, 1, 2, 24, 6}, {1, 1, 28, 6, 6}, {2, 1, 46, 24, 6}}},
		{"wraps", 60, []style.Image{landscape, portrait, other}, 14, []slot{{0, 1, 2, 24, 6}, {1, 1, 28, 6, 6}, {2, 8, 2, 24, 6}}},
		{"short strip collapses", 100, []style.Image{wide, wider}, 3, []slot{{0, 1, 2, 40, 2}, {1, 1, 44, 40, 2}}},
		{"tallest thumbnail holds the strip", 100, []style.Image{wide, landscape}, 7, []slot{{0, 1, 2, 40, 2}, {1, 1, 44, 24, 6}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &replModel{replTranscriptState: replTranscriptState{nativeImages: true, imageCellWidth: 10, imageCellHeight: 20}}
			text := m.renderInspectionImages(tc.images, tc.width)
			rows, spans := transcriptBlockRowsWithImages(text, false, tc.width, tc.images, true, 10, 20)
			if len(rows) != tc.rows {
				t.Fatalf("rows = %d, want %d:\n%s", len(rows), tc.rows, plainStyledText(style.StripImageMarkers(text)))
			}
			for i, row := range rows {
				if got := style.CellsWidth(row); got > tc.width {
					t.Fatalf("row %d is %d wide, want at most %d", i, got, tc.width)
				}
				for _, cell := range row {
					if _, ok := style.ImageMarkerIndex(cell.Rune); ok {
						t.Fatalf("row %d kept a marker: %q", i, ui.CellsToString(row))
					}
				}
			}
			if len(spans) != len(tc.slots) {
				t.Fatalf("spans = %#v, want %d", spans, len(tc.slots))
			}
			for i, want := range tc.slots {
				got := spans[i]
				if got.imageIndex != want.image || got.row != want.row || got.x != want.x || got.cols != want.cols || got.rows != want.rows {
					t.Fatalf("span %d = %#v, want %#v", i, got, want)
				}
				caption := []rune(ui.CellsToString(rows[want.row-1]))
				if label := filepath.Base(tc.images[want.image].Path); !strings.HasPrefix(string(caption[want.x:]), label) {
					t.Fatalf("caption row %q does not put %s at column %d", string(caption), label, want.x)
				}
			}
		})
	}

	m := &replModel{replTranscriptState: replTranscriptState{imageCellWidth: 10, imageCellHeight: 20}}
	images := []style.Image{landscape, portrait}
	if got, want := m.renderInspectionImages(images, 100), style.RenderInspectionImages(images); got != want {
		t.Fatalf("caption-only fallback = %q, want the stacked captions %q", got, want)
	}
}

func TestImagesDisclosureTogglePreservesHeldViewport(t *testing.T) {
	withDisplayTTY(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const width = 32
	path := filepath.Join(t.TempDir(), "anchor.png")
	writeImageFixture(t, path, 8, 4)

	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	m := r.model
	m.beginTurn("inspect")
	tui := &gotuiTurnUI{repl: r, model: r.model, config: r.config, turnID: m.turnID}
	call := messages.ChatMessageToolCall{ID: "anchor-view", Name: "view_image"}
	tui.AppendToolStart([]messages.ChatMessageToolCall{call})
	tui.AppendToolEnd(call, "attached", time.Millisecond, nil)
	tui.AppendToolMedia(call, turnui.InspectionTranscriptImages(testToolImageResult(t, path, call.ID), nil))
	record := m.currentToolDisclosure()
	if record == nil {
		t.Fatal("image tool did not create a disclosure")
	}

	const sentinel = "held viewport sentinel"
	m.appendLine(sentinel)
	m.reasoningWidth = width
	rows := transcriptRowsText(m.transcriptRows(width))
	anchor := -1
	for i, row := range rows {
		if strings.Contains(row, sentinel) {
			anchor = i
			break
		}
	}
	if anchor < 0 {
		t.Fatalf("sentinel missing from rows: %#v", rows)
	}
	m.followBottom = false
	m.scrollAnchor = anchor
	assertHeld := func(stage string) {
		t.Helper()
		rows := transcriptRowsText(m.transcriptRows(width))
		if m.scrollAnchor < 0 || m.scrollAnchor >= len(rows) || !strings.Contains(rows[m.scrollAnchor], sentinel) {
			t.Fatalf("%s moved held viewport: anchor=%d rows=%#v", stage, m.scrollAnchor, rows)
		}
	}
	if !m.toggleDisclosureGroup(turnfmt.ActivityImages, []int64{record.id}, 0) {
		t.Fatal("Images expansion returned false")
	}
	assertHeld("expanding Images")
	if !m.toggleDisclosureGroup(turnfmt.ActivityImages, []int64{record.id}, 0) {
		t.Fatal("Images collapse returned false")
	}
	assertHeld("collapsing Images")
}

func TestHydratedUserPromptRestoresAttachmentThumbnails(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "attached.png")
	writeImageFixture(t, path, 6, 3)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	store := testArtifactStore(t)
	ref, err := store.Put(context.Background(), artifacts.Blob{
		Kind: artifacts.KindImage, MIMEType: "image/png", Name: "attached.png", Data: data,
	})
	if err != nil {
		t.Fatal(err)
	}
	m := newReplModel()
	m.artifactStore = store
	m.hydrateHistory([]messages.ChatMessage{
		{Role: messages.MessageRoleUser, Parts: []messages.ContentPart{
			{Type: "text", Text: "what is this"},
			{Type: "image_artifact", MimeType: ref.MIMEType, FileName: ref.Name, Artifact: &ref},
		}},
		{Role: messages.MessageRoleAssistant, Content: "a fixture"},
	}, "ctx")
	for _, entry := range m.transcript {
		if len(entry.images) == 1 && strings.Contains(plainStyledText(style.StripImageMarkers(entry.text)), "what is this") {
			return
		}
	}
	t.Fatal("hydrated prompt lost its attachment thumbnail")
}

func TestHydratedToolImageRestoresImagesViewedDisclosure(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "durable.png")
	writeImageFixture(t, path, 6, 3)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	store := testArtifactStore(t)
	ref, err := store.Put(context.Background(), artifacts.Blob{
		Kind: artifacts.KindImage, MIMEType: "image/png", Name: "durable.png", Data: data,
	})
	if err != nil {
		t.Fatal(err)
	}
	toolResult := messages.ChatMessage{
		Role: messages.MessageRoleTool, ToolCallID: "view-call", ToolName: "view_image",
		Content: "Attached image durable.png.",
		Parts: []messages.ContentPart{{
			Type: "image_artifact", MimeType: ref.MIMEType, FileName: ref.Name, Artifact: &ref,
		}},
	}
	toolResult.SetToolSucceeded(true)

	m := newReplModel()
	m.artifactStore = store
	m.hydrateHistory([]messages.ChatMessage{
		{Role: messages.MessageRoleUser, Content: "inspect it"},
		{Role: messages.MessageRoleAssistant, ToolCalls: []messages.ChatMessageToolCall{{ID: "view-call", Name: "view_image"}}},
		toolResult,
		{Role: messages.MessageRoleAssistant, Content: "done"},
	}, "ctx")

	var record *toolDisclosureRecord
	for _, candidate := range m.toolDisclosures.all() {
		if len(candidate.rows) == 1 && candidate.rows[0].callID == "view-call" {
			record = candidate
			break
		}
	}
	if record == nil || m.lineOpenOf(record) || len(record.rows[0].inspectionImages) != 1 {
		t.Fatalf("hydrated inspection disclosure = %#v", record)
	}
	if got := len(m.transcript[record.transcriptIndex].images); got != 0 {
		t.Fatalf("collapsed hydrated tool sidecars = %d, want 0", got)
	}
	activity := func() transcriptDisplayBlock {
		for _, block := range m.transcriptDisplayEntries(80) {
			if len(block.toolDisclosureIDs) > 0 && block.toolDisclosureIDs[0] == record.id {
				return block
			}
		}
		t.Fatal("hydrated image turn has no activity row")
		return transcriptDisplayBlock{}
	}
	header := plainStyledText(strings.SplitN(activity().text, "\n", 2)[0])
	// A saved turn names its one call as the live turn did.
	if header != "▸ Viewed durable.png" {
		t.Fatalf("hydrated image activity row = %q", header)
	}
	if !m.toggleDisclosureGroup(turnfmt.ActivityImages, []int64{record.id}, 0) {
		t.Fatal("hydrated Images disclosure did not expand")
	}
	expanded := activity()
	if got := len(expanded.images); got != 1 {
		t.Fatalf("expanded hydrated image sidecars = %d, want 1", got)
	}
	plain := plainStyledText(style.StripImageMarkers(expanded.text))
	if !strings.Contains(plain, "viewed · durable.png · 6×3") {
		t.Fatalf("hydrated inspection gallery = %q", plain)
	}
	if !m.toggleDisclosureGroup(turnfmt.ActivityImages, []int64{record.id}, 0) || len(activity().images) != 0 {
		t.Fatalf("hydrated Images disclosure did not collapse cleanly: %#v", activity().images)
	}
}

func TestTypedToolImageKeepsReceiptWhenPreviewCannotMaterialize(t *testing.T) {
	result := messages.ChatMessage{Parts: []messages.ContentPart{{
		Type: "image_url", ImageURL: "https://example.invalid/frame.png", FileName: "frame.png",
	}}}
	images := turnui.InspectionTranscriptImages(result, nil)
	if len(images) != 1 || !images[0].Inspection || images[0].Path != "" {
		t.Fatalf("fallback inspection images = %#v", images)
	}
	rendered := style.RenderImages(images, "    ")
	if plain := plainStyledText(rendered); !strings.Contains(plain, "viewed · frame.png") {
		t.Fatalf("fallback inspection receipt = %q", plain)
	}
	if strings.ContainsRune(rendered, style.ImageMarker(0)) {
		t.Fatalf("fallback receipt reserved an unusable image slot: %q", rendered)
	}
}

func TestInspectionCaptionSanitizesToolMediaName(t *testing.T) {
	img := style.Image{Inspection: true, Alt: "[frame]\n\x1b]evil.png"}
	caption := style.ImageCaptionText(img)
	for _, r := range caption {
		if r < 0x20 || r == 0x7f {
			t.Fatalf("control rune survived inspection caption: %q", caption)
		}
	}
	if plain := plainStyledText(style.ImageCaption(img)); !strings.Contains(plain, "[frame]  ]evil.png") {
		t.Fatalf("literal brackets were not preserved: %q", plain)
	}
}

func testToolImageResult(t *testing.T, path, callID string) messages.ChatMessage {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return messages.ChatMessage{
		Role:       messages.MessageRoleTool,
		ToolCallID: callID,
		ToolName:   "view_image",
		Content:    "Attached image " + filepath.Base(path) + ".",
		Parts: []messages.ContentPart{{
			Type:      "image_base64",
			ImageData: base64.StdEncoding.EncodeToString(data),
			MimeType:  "image/png",
			FileName:  filepath.Base(path),
		}},
	}
}

func clearTranscriptForTest(m *replModel) {
	m.transcript = nil
}

// TestTranscriptImagesFollowTheirEntry pins that an entry's images travel
// with it: across a delete ahead of it, through an empty-stream settle, and
// away on clearDisplay.
func TestTranscriptImagesFollowTheirEntry(t *testing.T) {
	m := newReplModel()
	m.appendLine("notice")
	m.appendAssistant("hello")
	// Settle the stream the way production does, so the later empty-stream
	// leg starts a genuinely fresh entry instead of extending this one.
	m.finishAssistantBlock("")
	m.appendQueuedInput(&queuedREPLInput{text: "queued"})

	img := style.Image{Path: "/tmp/x.png", Alt: "x"}
	last := len(m.transcript) - 1
	m.setTranscriptImages(last, []style.Image{img})
	m.deleteTranscriptEntry(0)
	if got := m.transcript[last-1].images; len(got) != 1 || got[0] != img {
		t.Fatalf("images did not follow their entry across the delete: %#v", got)
	}

	// An empty assistant stream deletes its transcript entry on settle.
	before := len(m.transcript)
	m.appendAssistant("\n")
	if len(m.transcript) != before+1 {
		t.Fatalf("empty-stream leg did not append a fresh entry")
	}
	m.finishAssistantBlock("")
	if len(m.transcript) != before {
		t.Fatalf("empty-stream settle did not delete its entry")
	}

	m.clearDisplay()
	if len(m.transcript) != 0 {
		t.Fatalf("clearDisplay left %d entries", len(m.transcript))
	}
}

func TestChangedImageAspectReflowsTranscriptSlot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "changing.png")
	writeImageFixture(t, path, 2400, 270)
	img, ok := markdown.ResolveLocalImage(path, "changing", "")
	if !ok {
		t.Fatal("wide image did not resolve")
	}
	m := newReplModel()
	m.nativeImages = true
	m.imageCellWidth = 10
	m.imageCellHeight = 20
	m.setTranscriptImages(m.appendTranscriptEntry(style.RenderImages([]style.Image{img}, "")), []style.Image{img})
	m.transcriptRows(80)
	if spans := m.visual.blocks[0].imageSpans; len(spans) != 1 || spans[0].cols != 50 || spans[0].rows != 3 || spans[0].fitByRows {
		t.Fatalf("initial wide spans = %#v", spans)
	}

	writeImageFixture(t, path, 270, 2400)
	future := time.Now().Add(time.Second)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
	m.transcriptRows(80)
	if spans := m.visual.blocks[0].imageSpans; len(spans) != 1 || spans[0].cols != 3 || spans[0].rows != 10 || !spans[0].fitByRows {
		t.Fatalf("changed tall spans = %#v", spans)
	}
}

func TestVisibleImagePlacementsRespectViewport(t *testing.T) {
	m := newReplModel()
	m.nativeImages = true
	m.visual.blocks = []transcriptVisualBlock{{
		key:        "transcript:4",
		rows:       make([][]ui.Cell, 14),
		images:     []style.Image{{Path: "/tmp/chart.png"}},
		imageSpans: []transcriptImageSpan{{imageIndex: 0, row: 2, x: 3, cols: 50, rows: 10}},
	}}

	placements := m.visibleImagePlacements(frameLayout{width: 80, transcriptHeight: 14}.transcriptViewport(14, 0, false, 0))
	if len(placements) != 1 {
		t.Fatalf("placements = %#v", placements)
	}
	got := placements[0]
	if got.Key != "transcript:4:image:0" || got.X != 3 || got.Y != 2 || got.Cols != style.ThumbnailCols || got.Rows != 10 || got.FitByRows {
		t.Fatalf("placement = %#v", got)
	}
	if clipped := m.visibleImagePlacements(frameLayout{width: 80, transcriptHeight: 8}.transcriptViewport(14, 0, false, 0)); len(clipped) != 1 || clipped[0].Clip != (termimg.Clip{Cols: 50, Rows: 6}) {
		t.Fatalf("partially clipped placement should be trimmed to the pane: %#v", clipped)
	}
	if covered := m.visibleImagePlacements(frameLayout{width: 80, transcriptHeight: 14}.transcriptViewport(14, 0, false, 3)); len(covered) != 1 || covered[0].Clip != (termimg.Clip{Cols: 50, Rows: 9}) {
		t.Fatalf("drawer-covered placement should stop above the overlay: %#v", covered)
	}
	// Scrolled so the slot's first rows are above the pane: the clip keeps the
	// visible tail and the placement origin stays negative.
	scrolled := m.visibleImagePlacements(frameLayout{width: 80, transcriptHeight: 14}.transcriptViewport(14, 6, false, 0))
	if len(scrolled) != 1 {
		t.Fatalf("scrolled placements = %#v", scrolled)
	}
	if got := scrolled[0]; got.Clip != (termimg.Clip{Y: 4, Cols: 50, Rows: 6}) || got.Y != -4 {
		t.Fatalf("scrolled placement = %#v", got)
	}
	if off := m.visibleImagePlacements(frameLayout{width: 80, transcriptHeight: 14}.transcriptViewport(14, 12, false, 0)); len(off) != 0 {
		t.Fatalf("fully scrolled-off placement should be dropped: %#v", off)
	}
}

func TestScrollingKeepsPartialThumbnailsDrawn(t *testing.T) {
	withDisplayTTY(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	r, screen := chromeTestREPL(t)
	screen.SetSize(80, 24)
	tty := &imageTestTTY{window: tcell.WindowSize{Width: 80, Height: 24, PixelWidth: 800, PixelHeight: 480}}
	r.images = termimg.NewManagerFor(screen, tty, termimg.ProtocolKitty)
	t.Cleanup(func() { r.images.Shutdown() })
	m := r.model
	m.nativeImages = true
	path := filepath.Join(t.TempDir(), "chart.png")
	writeImageFixture(t, path, 800, 160)
	images := []style.Image{{Path: path, DisplayPath: "chart.png", Width: 800, Height: 160}}
	m.setTranscriptImages(m.appendTranscriptEntry(style.RenderImages(images, "")), images)
	for i := range 12 {
		m.appendTranscriptEntry("filler " + strings.Repeat("x", i) + "\nsecond row")
	}
	r.render()

	width := m.visual.width
	if width <= 0 {
		t.Fatalf("render left no layout width: %+v", m.visual)
	}
	total := len(m.transcriptRows(width))
	drawn, clipped := 0, 0
	for anchor := 0; anchor <= total; anchor++ {
		m.followBottom = false
		m.scrollAnchor = anchor
		r.render()
		if len(m.imagePlacements) == 0 {
			continue
		}
		drawn++
		if m.imagePlacements[0].Clip != (termimg.Clip{}) {
			clipped++
		}
		// A placement the pane only partly shows must still reach the terminal.
		if got := r.images.ActiveCount(); got != len(m.imagePlacements) {
			t.Fatalf("anchor %d: active=%d placement=%+v", anchor, got, m.imagePlacements[0])
		}
	}
	if drawn == 0 || clipped == 0 {
		t.Fatalf("scrolling never exercised a partial thumbnail: drawn=%d clipped=%d", drawn, clipped)
	}
}

type imageTestTTY struct {
	bytes.Buffer
	window tcell.WindowSize
}

func (t *imageTestTTY) Start() error                          { return nil }
func (t *imageTestTTY) Stop() error                           { return nil }
func (t *imageTestTTY) Drain() error                          { return nil }
func (t *imageTestTTY) NotifyResize(chan<- bool)              {}
func (t *imageTestTTY) WindowSize() (tcell.WindowSize, error) { return t.window, nil }
func (t *imageTestTTY) Close() error                          { return nil }

func writeImageFixture(t *testing.T, path string, width, height int) {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(20 * x), G: uint8(30 * y), B: 180, A: 255})
		}
	}
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(file, img); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestResolveLocalTranscriptImageFoldsUnicodeSpaces(t *testing.T) {
	dir := t.TempDir()
	// macOS screenshot names use U+202F (narrow no-break space) before AM/PM;
	// model output normalizes it to U+0020, so the emitted path never
	// byte-matches the file on disk.
	realName := "Screenshot 2026-08-26 at 10.09.27\u202FPM.png"
	realPath := filepath.Join(dir, realName)
	writeImageFixture(t, realPath, 64, 32)

	plainSpacePath := filepath.Join(dir, "Screenshot 2026-08-26 at 10.09.27 PM.png")
	img, ok := markdown.ResolveLocalImage(plainSpacePath, "shot", "")
	if !ok {
		t.Fatal("plain-space spelling did not resolve to U+202F file")
	}
	if img.Path != realPath {
		t.Fatalf("resolved path = %q, want %q", img.Path, realPath)
	}
	if img.Width != 64 || img.Height != 32 {
		t.Fatalf("dims = %dx%d, want 64x32", img.Width, img.Height)
	}
}

func TestResolveLocalTranscriptImageExactMatchWinsOverFold(t *testing.T) {
	dir := t.TempDir()
	writeImageFixture(t, filepath.Join(dir, "a b.png"), 64, 32)
	writeImageFixture(t, filepath.Join(dir, "a\u202Fb.png"), 128, 16)

	img, ok := markdown.ResolveLocalImage(filepath.Join(dir, "a b.png"), "", "")
	if !ok {
		t.Fatal("exact path did not resolve")
	}
	if img.Width != 64 {
		t.Fatalf("exact match lost to fold match: width = %d, want 64", img.Width)
	}
}

func TestImageCellGeometryPreservesAspectRatio(t *testing.T) {
	wide := style.Image{Path: "/tmp/headcam.png", DisplayPath: "headcam.png", Width: 2400, Height: 270}
	cols, rows, fitByRows := termimg.CellGeometry(wide, 50, 10, 10, 20)
	if cols != 50 || rows != 3 || fitByRows {
		t.Fatalf("wide geometry = %dx%d fitByRows=%t, want 50x3 width-bound", cols, rows, fitByRows)
	}
	wideRows, wideSpans := transcriptBlockRowsWithImages(
		style.RenderImages([]style.Image{wide}, ""), false, 80,
		[]style.Image{wide}, true, 10, 20,
	)
	if len(wideRows) != 4 || len(wideSpans) != 1 || wideSpans[0].cols != 50 || wideSpans[0].rows != 3 {
		t.Fatalf("wide slot rows/spans = %d/%#v, want caption plus 50x3 slot", len(wideRows), wideSpans)
	}

	square := style.Image{Width: 100, Height: 100}
	cols, rows, fitByRows = termimg.CellGeometry(square, 50, 10, 10, 20)
	if cols != 20 || rows != 10 || !fitByRows {
		t.Fatalf("square geometry = %dx%d fitByRows=%t, want 20x10 height-bound", cols, rows, fitByRows)
	}

	fitted := images.Fit(image.NewNRGBA(image.Rect(0, 0, 2400, 270)), 500, 60)
	if got := fitted.Bounds().Size(); got.X != 500 || got.Y != 56 {
		t.Fatalf("fitted pixels = %v, want (500,56)", got)
	}
}

// clearTranscriptForTest empties the transcript, the test-side twin of
// clearDisplay's reset for tests that isolate one command's output without
// disturbing the rest of the model.

func TestOccludePlacementsTilesUncoveredCells(t *testing.T) {
	logo := termimg.Placement{Key: "logo", X: 0, Y: 0, Cols: 20, Rows: 12}
	thumb := termimg.Placement{Key: "thumb", X: 0, Y: 20, Cols: 10, Rows: 4}
	// Popup rows 8-11: the selected row starts at column 4, the rest are
	// indented two more cells, and row 11's text stops short of the logo edge.
	covers := []image.Rectangle{
		image.Rect(4, 8, 60, 9),
		image.Rect(6, 9, 60, 10),
		image.Rect(6, 10, 60, 11),
		image.Rect(6, 11, 15, 12),
	}
	got := occludePlacements([]termimg.Placement{logo, thumb}, covers)
	area := 0
	for _, p := range got[:len(got)-1] {
		if p.Clip.Cols <= 0 || p.Clip.Rows <= 0 {
			t.Fatalf("piece %s is unclipped: %+v", p.Key, p)
		}
		for _, cover := range covers {
			if p.Bounds().Overlaps(cover) {
				t.Fatalf("piece %s %v overlaps glyphs %v", p.Key, p.Bounds(), cover)
			}
		}
		area += p.Bounds().Dx() * p.Bounds().Dy()
	}
	// 240 logo cells minus the 16+14+14+9 cells the glyphs cover.
	if want := 240 - 53; area != want {
		t.Fatalf("pieces cover %d cells, want %d: %+v", area, want, got)
	}
	if got[0].Key != "logo" || got[0].Bounds() != image.Rect(0, 0, 20, 8) {
		t.Fatalf("first piece = %+v, want the full-width rows above the popup under the original key", got[0])
	}
	if last := got[len(got)-1]; last != thumb {
		t.Fatalf("untouched thumb changed: %+v", last)
	}
	if got := occludePlacements([]termimg.Placement{logo}, []image.Rectangle{image.Rect(0, 0, 30, 20)}); len(got) != 0 {
		t.Fatalf("fully covered placement kept: %+v", got)
	}
}
