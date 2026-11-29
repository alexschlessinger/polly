package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/tools"
)

const (
	artifactReadDefaultLines = tools.PageDefaultLines
	artifactReadMaxLines     = tools.PageMaxLines
	artifactReadMaxBytes     = tools.PageMaxBytes
	artifactScanMaxLine      = tools.PageScanMaxLine

	artifactListPageEntries = 50
	// artifactListMaxBytes bounds a catalog page, which as a recall tool's
	// result is never stored; the 50-entry page keeps worst-case output well
	// below it regardless.
	artifactListMaxBytes = 36 << 10
)

type readArtifactTool struct {
	tools.NativeTool
	store  artifacts.Store
	lookup func(string) (artifacts.Ref, bool)
	open   func(context.Context, string) (artifacts.Ref, io.ReadCloser, error)
}

func (t *readArtifactTool) GetName() string { return "read_artifact" }
func (t *readArtifactTool) ReadsOnly() bool { return true }
func (t *readArtifactTool) RecallStub() string {
	return "[read_artifact result elided to save space; the call above shows its arguments. Call read_artifact again to re-read.]"
}

var (
	readArtifactSchemaLocal  = buildReadArtifactSchema(false)
	readArtifactSchemaShared = buildReadArtifactSchema(true)
)

func buildReadArtifactSchema(shared bool) *schema.ToolSchema {
	description := "Read a bounded section of a text artifact, search it literally, page raw bytes, or return stored image/binary media. IDs must come from this conversation."
	if shared {
		description = "Read a bounded section of a text artifact, search it literally, page raw bytes, or return stored image/binary media. IDs may come from this conversation or evidence explicitly shared with it. Private artifacts remain inaccessible."
	}
	return schema.Tool(
		"read_artifact",
		description,
		schema.Params{
			"id":          schema.S("Artifact ID from a tool-result receipt, image reference, or shared publication"),
			"offset":      schema.Int("1-based starting line (default 1)"),
			"limit":       schema.Int("Maximum lines or matches (default 200, maximum 500)"),
			"query":       schema.S("Optional case-sensitive literal search"),
			"byte_offset": schema.Int("0-based byte position; returns a raw byte window instead of numbered lines (for artifacts with very long lines)"),
		},
		"id",
	)
}

func (t *readArtifactTool) GetSchema() *schema.ToolSchema {
	if t.open != nil {
		return readArtifactSchemaShared
	}
	return readArtifactSchemaLocal
}

func (t *readArtifactTool) Execute(ctx context.Context, args map[string]any) (string, error) {
	output, err := t.ExecuteOutput(ctx, args)
	return output.Text, err
}

func (t *readArtifactTool) ExecuteOutput(ctx context.Context, raw map[string]any) (output tools.ToolOutput, err error) {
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
		data, err := readArtifactData(r, ref.Bytes)
		if err != nil {
			return tools.ToolOutput{}, err
		}
		return tools.ToolOutput{
			Text:  tools.CapPageText(ctx, fmt.Sprintf("Attached %s artifact %s (%s, reference %s, %d bytes).", ref.Kind, ref.ID, ref.Name, ref.ImageToken, ref.Bytes)),
			Media: []tools.ToolMedia{{Data: data, MIMEType: ref.MIMEType, Name: ref.Name, Reference: ref.ImageToken}},
		}, nil
	}
	if ref.Kind != artifacts.KindText {
		return tools.ToolOutput{Text: tools.CapPageText(ctx, fmt.Sprintf("Artifact %s is %s (%s, %d bytes); binary payloads are not inserted into model context.", ref.ID, ref.Kind, ref.MIMEType, ref.Bytes))}, nil
	}

	if _, hasByteOffset := raw["byte_offset"]; hasByteOffset {
		for _, key := range []string{"offset", "limit", "query"} {
			if _, conflict := raw[key]; conflict {
				return tools.ToolOutput{}, fmt.Errorf("byte_offset cannot be combined with offset, limit, or query")
			}
		}
		byteOffset := int64(args.Int("byte_offset", -1))
		if byteOffset < 0 {
			return tools.ToolOutput{}, fmt.Errorf("byte_offset must be at least 0")
		}
		if byteOffset >= ref.Bytes {
			return tools.ToolOutput{Text: fmt.Sprintf("Artifact has no content at or after byte %d.", byteOffset)}, nil
		}
		text, err := byteWindowArtifactText(ctx, r, ref, byteOffset)
		return tools.ToolOutput{Text: text}, err
	}

	offset := args.Int("offset", 1)
	if offset < 1 {
		return tools.ToolOutput{}, fmt.Errorf("offset must be at least 1")
	}
	limit := args.Int("limit", artifactReadDefaultLines)
	if limit < 1 || limit > artifactReadMaxLines {
		return tools.ToolOutput{}, fmt.Errorf("limit must be between 1 and %d", artifactReadMaxLines)
	}
	text, err := tools.PageLines(ctx, r, "artifact", offset, limit, args.String("query"))
	return tools.ToolOutput{Text: tools.CapPageText(ctx, text)}, err
}

func (t *readArtifactTool) openArtifact(ctx context.Context, id string) (artifacts.Ref, io.ReadCloser, error) {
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

type listArtifactsTool struct {
	tools.NativeTool
	page func(offset, limit int) (refs []artifacts.Ref, total int)
}

func (t *listArtifactsTool) GetName() string { return "list_artifacts" }
func (t *listArtifactsTool) ReadsOnly() bool { return true }
func (t *listArtifactsTool) RecallStub() string {
	return "[list_artifacts result elided; call list_artifacts again for the current catalog.]"
}

var listArtifactsSchema = schema.Tool(
	"list_artifacts",
	"List the artifacts referenced by this conversation, in the order first referenced, including ones from context that is no longer shown. Read one with read_artifact.",
	schema.Params{
		"offset": schema.Int("1-based starting position in the list (default 1)"),
	},
)

func (t *listArtifactsTool) GetSchema() *schema.ToolSchema {
	return listArtifactsSchema
}

func (t *listArtifactsTool) Execute(ctx context.Context, raw map[string]any) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	offset := tools.Args(raw).Int("offset", 1)
	if offset < 1 {
		return "", fmt.Errorf("offset must be at least 1")
	}
	refs, total := t.page(offset, artifactListPageEntries)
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
		if out.Len()+len(entry) > artifactListMaxBytes {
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
	if name := sanitizeArtifactDescriptor(ref.Name); name != "" {
		b.WriteString("; " + name)
	}
	if ref.Kind == artifacts.KindImage {
		if token := sanitizeArtifactDescriptor(ref.ImageToken); token != "" {
			b.WriteString("; reference " + token)
		}
	}
	b.WriteByte('\n')
	return b.String()
}
