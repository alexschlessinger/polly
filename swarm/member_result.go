package swarm

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/tools"
)

var ErrEmptyResult = errors.New("member returned an empty final result")

// EmptyResultError identifies incomplete work without a meaningful final
// answer. Saved findings remain available.
type EmptyResultError struct {
	Session   string
	Execution string
	Reason    string
}

func (e *EmptyResultError) Error() string {
	reason := e.Reason
	if reason == "" {
		reason = "final response is empty after one retry"
	}
	return fmt.Sprintf("member %s incomplete: %s; published findings and completed work are retained (execution %s)", e.Session, reason, e.Execution)
}

func (e *EmptyResultError) Unwrap() error { return ErrEmptyResult }

const memberFinalNudge = "Your final response was empty. Return a concise, meaningful final answer describing the result or blocker. If you already published the findings or submitted a task result, summarize it and cite its publication or task ID. Do not repeat completed tool work."

func memberFinalInput() []messages.ChatMessage {
	return []messages.ChatMessage{{Role: messages.MessageRoleUser, Content: memberFinalNudge, Metadata: map[string]any{messages.MetadataKeyAgentSynthetic: true}}}
}

// bindMemberFinal preserves host continuations while bounding this runtime's
// repair to one nudge per logical execution, including yield and restore.
func (r *Runtime) bindMemberFinal(session sessions.CoordinationSession, execution string, generation, remaining int, responseTool string, cb *llm.AgentCallbacks) {
	prior := cb.ContinueAfterFinal
	priorUsage := cb.OnIterationUsage
	priorResult := cb.OnToolResult
	var responseToolSucceeded atomic.Bool
	used := 0
	cb.OnIterationUsage = func(iteration, input, output int) {
		used = iteration + 1
		responseToolSucceeded.Store(false)
		if priorUsage != nil {
			priorUsage(iteration, input, output)
		}
	}
	cb.OnToolResult = func(call messages.ChatMessageToolCall, result messages.ChatMessage) {
		if succeeded, known := result.ToolSucceeded(); known && succeeded && responseTool != "" && call.Name == responseTool {
			responseToolSucceeded.Store(true)
		}
		if priorResult != nil {
			priorResult(call, result)
		}
	}
	cb.ContinueAfterFinal = func(ctx context.Context, response *messages.ChatMessage) ([]messages.ChatMessage, error) {
		if prior != nil {
			input, err := prior(ctx, response)
			if err != nil || len(input) != 0 {
				return input, err
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if meaningfulMemberFinal(response) || responseToolSucceeded.Load() {
			return nil, nil
		}
		err := r.editOn(ctx, session, func(raw *sessions.CoordinationState, s *State) error {
			e := ownExecution(s, execution)
			if e == nil || e.Member != raw.ActorID || e.Generation != generation || e.Status != "running" {
				return errors.New("member final response was fenced")
			}
			if response != nil && len(response.ToolCalls) != 0 {
				// Preserve the agent's terminal denial/response-tool behavior:
				// another turn could repeat an approval the user just denied.
				return &EmptyResultError{Session: e.Member, Execution: e.ID, Reason: "tool calls ended without a successful final response"}
			}
			if e.EmptyFinalRetried {
				return &EmptyResultError{Session: e.Member, Execution: e.ID}
			}
			if used >= remaining {
				// Let the agent's normal continuation limit stamp and pause the
				// final. No retry was issued, so a later grant can still use it.
				return nil
			}
			// Reserve before returning the nudge. A canceled or crashed slice
			// cannot issue another repair after it is restored.
			e.EmptyFinalRetried = true
			return nil
		})
		if err != nil {
			return nil, err
		}
		return memberFinalInput(), nil
	}
}

func meaningfulMemberFinal(message *messages.ChatMessage) bool {
	if message == nil {
		return false
	}
	if strings.TrimSpace(memberFinalText(message)) != "" {
		return true
	}
	return len(memberFinalMedia(message)) != 0
}

func memberFinalText(message *messages.ChatMessage) string {
	if strings.TrimSpace(message.Content) != "" {
		return message.Content
	}
	var text []string
	for _, part := range message.Parts {
		switch part.Type {
		case "text", "file":
			if strings.TrimSpace(part.Text) != "" {
				text = append(text, part.Text)
			}
		}
	}
	return strings.Join(text, "\n")
}

func memberFinalMedia(message *messages.ChatMessage) []string {
	var media []string
	for _, part := range message.Parts {
		present := false
		switch part.Type {
		case "image_url":
			present = strings.TrimSpace(part.ImageURL) != ""
		case "image_base64":
			present = strings.TrimSpace(part.ImageData) != ""
		case "image_artifact":
			present = part.Artifact != nil && part.Artifact.ID != ""
		}
		// Generic artifact refs only point at stored content; they do not
		// establish a current answer.
		if !present {
			continue
		}
		kind := part.MimeType
		if kind == "" && part.Artifact != nil {
			kind = part.Artifact.MIMEType
		}
		if kind == "" {
			kind = "image"
		}
		if part.Artifact != nil && part.Artifact.ID != "" {
			kind += " (artifact " + part.Artifact.ID + ")"
		}
		media = append(media, kind)
	}
	return media
}

// memberFinalValue keeps coordination text useful without copying binary data
// or treating an artifact ref as the current result.
func memberFinalValue(message *messages.ChatMessage, session, responseTool string) string {
	if text := memberFinalText(message); strings.TrimSpace(text) != "" {
		return text
	}
	if media := memberFinalMedia(message); len(media) != 0 {
		return fmt.Sprintf("Final media saved in member session %s: %s.", session, strings.Join(media, "; "))
	}
	for _, call := range message.ToolCalls {
		if responseTool != "" && call.Name == responseTool {
			return fmt.Sprintf("Final result delivered through %s; see member session %s.", responseTool, session)
		}
	}
	return message.Content
}

// captureOutputs stores every regular file a member left in its output
// directory as an artifact of its session, without removing the originals.
// Finalization clears the directory only after the pins and terminal result
// are durable. Each reference is named by its slash-separated relative path.
// Capture shares the limits and the read policy of swarm_publish files and
// fails closed on anything that is not a regular file or that changes while
// it is read, so the parent never receives a partial or torn handoff. A
// missing directory captures nothing.
func captureOutputs(ctx context.Context, registry *tools.ToolRegistry, store artifacts.Store, scratch string) ([]artifacts.Ref, error) {
	return outputCapture{read: tools.ReadArtifactFile}.run(ctx, registry, store, scratch)
}

// outputCapture is the capture with its file reader, so a test can observe
// what happens to a file that changes under the read.
type outputCapture struct {
	read func(context.Context, *tools.ToolRegistry, string, int64) (artifacts.Blob, error)
}

func (o outputCapture) run(ctx context.Context, registry *tools.ToolRegistry, store artifacts.Store, scratch string) ([]artifacts.Ref, error) {
	if scratch == "" {
		return nil, nil
	}
	dir := tools.OutputDir(scratch)
	var paths []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == dir && errors.Is(err, fs.ErrNotExist) {
				return fs.SkipAll
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s is not a regular file", outputName(dir, path))
		}
		paths = append(paths, path)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("output capture: %w", err)
	}
	if len(paths) == 0 {
		return nil, nil
	}
	if len(paths) > publicationMaxFiles {
		return nil, fmt.Errorf("output capture: %d files exceed the limit of %d; remove files from the output directory before completing", len(paths), publicationMaxFiles)
	}
	if store == nil {
		return nil, errors.New("output capture requires an artifact store")
	}
	remaining := int64(publicationTotalFileBytes)
	refs := make([]artifacts.Ref, 0, len(paths))
	for _, path := range paths {
		// A file another process is still writing is not a result. The
		// stat pair brackets the read; a size or modification time that moved,
		// or a read that saw other bytes than the file had, fails the capture.
		before, err := os.Lstat(path)
		if err != nil {
			return nil, fmt.Errorf("output capture: %w", err)
		}
		blob, err := o.read(ctx, registry, path, min(int64(publicationFileBytes), remaining))
		if err != nil {
			return nil, fmt.Errorf("output capture: %w", err)
		}
		after, err := os.Lstat(path)
		if err != nil {
			return nil, fmt.Errorf("output capture: %w", err)
		}
		if !after.Mode().IsRegular() || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) || int64(len(blob.Data)) != before.Size() {
			return nil, fmt.Errorf("output capture: %s changed while it was being captured; stop the processes writing it before finishing", outputName(dir, path))
		}
		blob.Name = outputName(dir, path)
		ref, err := store.Put(ctx, blob)
		if err != nil {
			return nil, fmt.Errorf("output capture: store %s: %w", blob.Name, err)
		}
		remaining -= int64(len(blob.Data))
		refs = append(refs, ref)
	}
	return refs, nil
}

// clearOutputs runs only after the captured files belong to a durable terminal
// result, while the invocation still holds the context lock and reservation.
func clearOutputs(scratch string) error {
	dir := tools.OutputDir(scratch)
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("output cleanup: clear %s: %w", dir, err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("output cleanup: recreate %s: %w", dir, err)
	}
	return nil
}

// outputName is the logical name of a captured file: its slash-separated
// path relative to the output directory.
func outputName(dir, path string) string {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return filepath.Base(path)
	}
	return filepath.ToSlash(rel)
}

// pinOutputs publishes a member's captured outputs to the family, so the
// parent and the workers it shares them with open them like published
// artifacts. The member can pin only bytes its own session stored.
func (r *Runtime) pinOutputs(ctx context.Context, actor string, refs []artifacts.Ref) error {
	if len(refs) == 0 {
		return nil
	}
	if err := r.prepare(ctx); err != nil {
		return err
	}
	return r.editOn(ctx, r.parent, func(raw *sessions.CoordinationState, _ *State) error {
		raw.PinOwner = actor
		for _, ref := range refs {
			raw.Pins = append(raw.Pins, ref.ID)
		}
		return nil
	})
}

// outputsText lists a result's captured output files for a notice.
func outputsText(refs []artifacts.Ref) string {
	if len(refs) == 0 {
		return ""
	}
	parts := make([]string, 0, len(refs))
	for _, ref := range refs {
		parts = append(parts, fmt.Sprintf("%q (%s, %d bytes)", ref.Name, ref.ID, ref.Bytes))
	}
	return " Output files captured before release, for read_artifact or restore_artifact({id,path}): " + strings.Join(parts, ", ") + "."
}
