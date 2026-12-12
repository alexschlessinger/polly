// Package recall implements the private built-in tools an agent uses to page
// and restore artifacts and to read back the durable conversation transcript.
package recall

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/llm/internal/imgproj"
	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/tools"
)

// Tool names for the private built-ins an agent installs.
const (
	ListArtifacts   = "list_artifacts"
	ReadArtifact    = "read_artifact"
	ReadTranscript  = "read_transcript"
	RestoreArtifact = "restore_artifact"
)

// Paging limits shared by the recall tools and their tests.
const (
	ReadDefaultLines = tools.PageDefaultLines
	ReadMaxLines     = tools.PageMaxLines
	ReadMaxBytes     = tools.PageMaxBytes
	ScanMaxLine      = tools.PageScanMaxLine

	ListPageEntries = 50
	// listMaxBytes bounds a catalog page, which as a recall tool's result is
	// never stored; the 50-entry page keeps worst-case output well below it.
	listMaxBytes = 36 << 10
)

// StaticSchemas returns the immutable tool schema singletons owned by recall.
func StaticSchemas() []*schema.ToolSchema {
	return []*schema.ToolSchema{
		readTranscriptSchema,
		readArtifactSchemaLocal,
		readArtifactSchemaShared,
		listArtifactsSchema,
		restoreArtifactSchema,
	}
}

// ReadArtifactTool reads bounded line/byte windows or media from authorized artifacts.
type ReadArtifactTool struct {
	tools.NativeTool
	store  artifacts.Store
	lookup func(string) (artifacts.Ref, bool)
	open   func(context.Context, string) (artifacts.Ref, io.ReadCloser, error)
}

// NewReadArtifactTool constructs a read_artifact tool bound to store and authorization hooks.
func NewReadArtifactTool(store artifacts.Store, lookup func(string) (artifacts.Ref, bool), open func(context.Context, string) (artifacts.Ref, io.ReadCloser, error)) *ReadArtifactTool {
	return &ReadArtifactTool{store: store, lookup: lookup, open: open}
}

func (t *ReadArtifactTool) GetName() string { return ReadArtifact }
func (t *ReadArtifactTool) ReadsOnly() bool { return true }
func (t *ReadArtifactTool) RecallStub() string {
	return "[read_artifact result elided to save space; the call above shows its arguments. Call read_artifact again to re-read.]"
}

var (
	readArtifactSchemaLocal  = buildReadArtifactSchema(false)
	readArtifactSchemaShared = buildReadArtifactSchema(true)
)

func pageReadSchemaParams(nounPlural string, extra schema.Params) schema.Params {
	params := schema.Params{
		"offset":      schema.Int("1-based starting line (default 1)"),
		"limit":       schema.Int("Maximum lines or matches (default 200, maximum 500)"),
		"query":       schema.S("Optional case-sensitive literal search"),
		"byte_offset": schema.Int("0-based byte position; returns a raw byte window instead of numbered lines (for " + nounPlural + " with very long lines)"),
	}
	for k, v := range extra {
		params[k] = v
	}
	return params
}

type pageReadArgs struct {
	hasByteOffset bool
	byteOffset    int64
	offset        int
	limit         int
	query         string
}

func parsePageReadArgs(raw map[string]any) (pageReadArgs, error) {
	args := tools.Args(raw)
	if _, hasByteOffset := raw["byte_offset"]; hasByteOffset {
		for _, key := range []string{"offset", "limit", "query"} {
			if _, conflict := raw[key]; conflict {
				return pageReadArgs{}, fmt.Errorf("byte_offset cannot be combined with offset, limit, or query")
			}
		}
		byteOffset := int64(args.Int("byte_offset", -1))
		if byteOffset < 0 {
			return pageReadArgs{}, fmt.Errorf("byte_offset must be at least 0")
		}
		return pageReadArgs{hasByteOffset: true, byteOffset: byteOffset}, nil
	}
	offset := args.Int("offset", 1)
	if offset < 1 {
		return pageReadArgs{}, fmt.Errorf("offset must be at least 1")
	}
	limit := args.Int("limit", ReadDefaultLines)
	if limit < 1 || limit > ReadMaxLines {
		return pageReadArgs{}, fmt.Errorf("limit must be between 1 and %d", ReadMaxLines)
	}
	return pageReadArgs{offset: offset, limit: limit, query: args.String("query")}, nil
}

func buildReadArtifactSchema(shared bool) *schema.ToolSchema {
	description := "Read a bounded section of a text artifact, search it literally, page raw bytes, or return stored image/binary media. IDs must come from this conversation."
	if shared {
		description = "Read a bounded section of a text artifact, search it literally, page raw bytes, or return stored image/binary media. IDs may come from this conversation or evidence explicitly shared with it. Private artifacts remain inaccessible."
	}
	return schema.Tool(
		ReadArtifact,
		description,
		pageReadSchemaParams("artifacts", schema.Params{
			"id": schema.S("Artifact ID from a tool-result receipt, image reference, or shared publication"),
		}),
		"id",
	)
}

func (t *ReadArtifactTool) GetSchema() *schema.ToolSchema {
	if t.open != nil {
		return readArtifactSchemaShared
	}
	return readArtifactSchemaLocal
}

func (t *ReadArtifactTool) Execute(ctx context.Context, args map[string]any) (string, error) {
	output, err := t.ExecuteOutput(ctx, args)
	return output.Text, err
}

func (t *ReadArtifactTool) ExecuteOutput(ctx context.Context, raw map[string]any) (output tools.ToolOutput, err error) {
	args := tools.Args(raw)
	id := strings.TrimSpace(args.String("id"))
	if !artifacts.ValidID(id) {
		return tools.ToolOutput{}, fmt.Errorf("invalid artifact ID")
	}
	ref, r, err := t.openArtifact(ctx, id)
	if err != nil {
		return tools.ToolOutput{}, err
	}
	defer func() {
		err = errors.Join(err, r.Close())
		if err != nil {
			output = tools.ToolOutput{}
		}
	}()
	if ref.Kind == artifacts.KindImage || ref.Kind == artifacts.KindBinary {
		data, err := imgproj.ReadArtifactData(r, ref.Bytes)
		if err != nil {
			return tools.ToolOutput{}, err
		}
		return tools.ToolOutput{
			Text:  tools.CapPageText(ctx, fmt.Sprintf("Attached %s artifact %s (%s, reference %s, %d bytes).", ref.Kind, ref.ID, ref.Name, ref.ImageToken, ref.Bytes)),
			Media: []tools.ToolMedia{{Data: data, MIMEType: ref.MIMEType, Name: ref.Name, Reference: ref.ImageToken}},
			Data:  ref,
		}, nil
	}
	if ref.Kind != artifacts.KindText {
		return tools.ToolOutput{
			Text: tools.CapPageText(ctx, fmt.Sprintf("Artifact %s is %s (%s, %d bytes); binary payloads are not inserted into model context.", ref.ID, ref.Kind, ref.MIMEType, ref.Bytes)),
			Data: ref,
		}, nil
	}

	page, err := parsePageReadArgs(raw)
	if err != nil {
		return tools.ToolOutput{}, err
	}
	if page.hasByteOffset {
		if page.byteOffset >= ref.Bytes {
			return tools.ToolOutput{Text: fmt.Sprintf("Artifact has no content at or after byte %d.", page.byteOffset), Data: ref}, nil
		}
		text, err := byteWindowArtifactText(ctx, r, ref, page.byteOffset)
		return tools.ToolOutput{Text: text, Data: ref}, err
	}
	text, err := tools.PageLines(ctx, r, "artifact", page.offset, page.limit, page.query)
	return tools.ToolOutput{Text: tools.CapPageText(ctx, text), Data: ref}, err
}

func (t *ReadArtifactTool) openArtifact(ctx context.Context, id string) (artifacts.Ref, io.ReadCloser, error) {
	if ref, ok := t.lookup(id); ok {
		r, err := t.store.Open(ctx, id)
		return ref, r, err
	}
	if t.open == nil {
		return artifacts.Ref{}, nil, fmt.Errorf("artifact %q is not referenced by this conversation", id)
	}
	ref, r, err := t.open(ctx, id)
	if err == nil && (r == nil || ref.ID != id || ref.Bytes < 0) {
		err = fmt.Errorf("invalid metadata for shared artifact %q", id)
	}
	if err != nil {
		if r != nil {
			err = errors.Join(err, r.Close())
		}
		return artifacts.Ref{}, nil, err
	}
	return ref, r, nil
}

// byteWindowArtifactText returns a raw byte window of a text artifact; paging
// with the reported next byte_offset recovers any content exactly, regardless
// of line structure.
func byteWindowArtifactText(ctx context.Context, r io.Reader, ref artifacts.Ref, byteOffset int64) (string, error) {
	text, err := tools.PageByteWindow(ctx, r, "artifact", ref.ID, ref.Bytes, byteOffset)
	if errors.Is(err, tools.ErrPageSizeMismatch) {
		return "", fmt.Errorf("stored size does not match transcript reference")
	}
	return text, err
}

// ListArtifactsTool lists artifacts referenced by a conversation in stable order.
type ListArtifactsTool struct {
	tools.NativeTool
	page func(offset, limit int) (refs []artifacts.Ref, total int)
}

// NewListArtifactsTool constructs a list_artifacts tool backed by page.
func NewListArtifactsTool(page func(offset, limit int) (refs []artifacts.Ref, total int)) *ListArtifactsTool {
	return &ListArtifactsTool{page: page}
}

func (t *ListArtifactsTool) GetName() string { return ListArtifacts }
func (t *ListArtifactsTool) ReadsOnly() bool { return true }
func (t *ListArtifactsTool) RecallStub() string {
	return "[list_artifacts result elided; call list_artifacts again for the current catalog.]"
}

var listArtifactsSchema = schema.Tool(
	ListArtifacts,
	"List the artifacts referenced by this conversation, in the order first referenced, including ones from context that is no longer shown. Read one with read_artifact.",
	schema.Params{
		"offset": schema.Int("1-based starting position in the list (default 1)"),
	},
)

func (t *ListArtifactsTool) GetSchema() *schema.ToolSchema {
	return listArtifactsSchema
}

func (t *ListArtifactsTool) Execute(ctx context.Context, raw map[string]any) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	offset := tools.Args(raw).Int("offset", 1)
	if offset < 1 {
		return "", fmt.Errorf("offset must be at least 1")
	}
	refs, total := t.page(offset, ListPageEntries)
	if total == 0 {
		return "No artifacts are referenced by this conversation.", nil
	}
	if offset > total {
		return fmt.Sprintf("Artifact list has no entries at or after offset %d (total %d).", offset, total), nil
	}
	var out strings.Builder
	fmt.Fprintf(&out, "%d artifact(s) referenced by this conversation, in the order first referenced:\n", total)
	shown := 0
	for _, ref := range refs {
		entry := artifactListEntry(offset+shown, ref)
		if out.Len()+len(entry) > listMaxBytes {
			break
		}
		out.WriteString(entry)
		shown++
	}
	if next := offset + shown; next <= total {
		fmt.Fprintf(&out, "[more entries; continue with offset=%d]", next)
	}
	return strings.TrimRight(out.String(), "\n"), nil
}

func artifactListEntry(position int, ref artifacts.Ref) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d. %s; %s; %d bytes", position, ref.ID, ref.Kind, ref.Bytes)
	if ref.Kind == artifacts.KindText && ref.Lines > 0 {
		fmt.Fprintf(&b, "; %d lines", ref.Lines)
	}
	if name := sanitizeDescriptor(ref.Name); name != "" {
		b.WriteString("; " + name)
	}
	if ref.Kind == artifacts.KindImage {
		if token := sanitizeDescriptor(ref.ImageToken); token != "" {
			b.WriteString("; reference " + token)
		}
	}
	b.WriteByte('\n')
	return b.String()
}

func sanitizeDescriptor(value string) string {
	value = strings.Join(strings.Fields(value), " ")
	if len(value) <= 256 {
		return value
	}
	end := 256
	for end > 0 && !utf8.RuneStart(value[end]) {
		end--
	}
	return value[:end]
}

// RestoreArtifactTool is a mutation, deliberately not a RecallTool. Its reader
// shares read_artifact's conversation/publication authorization, not its paging
// or media projection: restoration always copies the original stored bytes.
type RestoreArtifactTool struct {
	tools.NativeTool
	registry *tools.ToolRegistry
	reader   *ReadArtifactTool
}

// NewRestoreArtifactTool constructs a restore_artifact tool sharing reader's authorization.
func NewRestoreArtifactTool(registry *tools.ToolRegistry, reader *ReadArtifactTool) *RestoreArtifactTool {
	return &RestoreArtifactTool{registry: registry, reader: reader}
}

func (t *RestoreArtifactTool) GetName() string { return RestoreArtifact }

var restoreArtifactSchema = schema.Tool(
	RestoreArtifact,
	"Restore an authorized artifact's exact bytes into a NEW regular file. IDs must be referenced by this conversation or explicitly shared with it; private artifacts remain inaccessible. The destination directory must already exist and allow temporary sibling files. Refuses overwrites, validates size and SHA-256, and preserves no executable permissions. Does not execute the file.",
	schema.Params{
		"id":   schema.S("Artifact ID from this conversation or a shared publication"),
		"path": schema.S("New destination file path, relative to the execution root or absolute"),
	},
	"id", "path",
)

func (t *RestoreArtifactTool) GetSchema() *schema.ToolSchema {
	return restoreArtifactSchema
}

// BindExecutionContext must replace the registry pointer: keeping the source
// registry would retain its filesystem root and write authority in the child.
func (t *RestoreArtifactTool) BindExecutionContext(bound *tools.ToolRegistry, _ tools.ExecutionContext) (tools.Tool, error) {
	return &RestoreArtifactTool{registry: bound, reader: t.reader}, nil
}

func (t *RestoreArtifactTool) Execute(ctx context.Context, raw map[string]any) (string, error) {
	args := tools.Args(raw)
	id := strings.TrimSpace(args.String("id"))
	path := strings.TrimSpace(args.String("path"))
	if !artifacts.ValidID(id) {
		return "", tools.NewToolError("invalid artifact ID", "invalid_argument")
	}
	if path == "" {
		return "", tools.NewToolError("path is required", "invalid_argument")
	}
	if err := ctx.Err(); err != nil {
		return "", tools.NewToolError(err.Error(), "artifact_restore_failed")
	}
	ref, source, err := t.reader.openArtifact(ctx, id)
	if err != nil {
		return "", tools.NewToolError(err.Error(), "artifact_unavailable")
	}
	abs, err := tools.RestoreArtifact(ctx, t.registry, path, ref, source)
	if err != nil {
		return "", tools.NewToolError(err.Error(), "artifact_restore_failed")
	}
	return fmt.Sprintf("Restored artifact %s to %s (%d bytes; SHA-256 verified).", id, abs, ref.Bytes), nil
}
