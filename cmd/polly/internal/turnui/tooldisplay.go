package turnui

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"
)

const (
	AskUserToolName     = "ask_user"
	AskOutcomeAnswered  = "answered"
	AskOutcomeDismissed = "dismissed"
	SandboxTrialTool    = "sandbox_trial"
	SandboxProposeTool  = "sandbox_propose"
	PlanToolRead        = "read_plan"
	PlanToolWrite       = "write_plan"
	PlanToolPropose     = "propose_plan"
)

// ToolWasDenied reports whether a tool result represents a user denial rather
// than real tool output. The agent substitutes the llm.ToolDeniedContent
// sentinel for the result of an unapproved call; this predicate owns that
// contract so the renderers don't each hard-code the comparison.
func ToolWasDenied(result string) bool {
	return result == llm.ToolDeniedContent
}

// ToolDisplayName is the name shown for a tool call, with a placeholder for
// an unnamed one. The persisted display record (durableDisplayToolCall)
// stores it, and applyToolOrder pairs that record with a hydrated row by tool
// name (row.toolName, not the row's label, which also carries the argument
// summary), passing both sides through here so an unnamed call matches
// itself.
func ToolDisplayName(name string) string {
	if name == "" {
		return "tool"
	}
	return name
}

func ToolLabel(tc messages.ChatMessageToolCall) string {
	summary := SummarizeToolArgs(tc.Name, tc.Arguments)
	if summary == "" {
		return tc.Name
	}
	return tc.Name + " " + summary
}

func SummarizeToolArgs(toolName, argsJSON string) string {
	if argsJSON == "" {
		return ""
	}
	var rawArgs map[string]any
	if err := json.Unmarshal([]byte(argsJSON), &rawArgs); err != nil {
		return ""
	}
	args := tools.Args(rawArgs)

	switch toolName {
	case "bash", SandboxTrialTool:
		return summarizeBashCommand(args)
	case SandboxProposeTool:
		return summarizeSandboxProposeArgs(args)
	case AskUserToolName:
		return SummarizeAskUserArgs(args)
	case "update_todos":
		return summarizeTodoArgs(args)
	case PlanToolWrite:
		return summarizeWritePlanArgs(args)
	case PlanToolRead, PlanToolPropose:
		return ""
	case "read":
		return summarizeReadArgs(args)
	case "read_file":
		return summarizeReadFileArgs(args)
	case "write_file", "edit_file", "list_dir":
		return style.Truncate(args.String("path"), 120)
	case "write", "edit":
		return style.Truncate(args.String("file_path"), 120)
	case "glob", "grep":
		return style.Truncate(args.String("pattern"), 120)
	case "activate_skill":
		return style.Truncate(args.String("name"), 120)
	case "read_skill_file":
		return summarizeReadSkillFileArgs(args)
	case llm.BuiltinReadArtifact:
		return summarizeReadArtifactArgs(args)
	case llm.BuiltinRestoreArtifact:
		return summarizeRestoreArtifactArgs(args)
	case llm.BuiltinReadTranscript:
		return summarizeReadTranscriptArgs(args)
	case llm.BuiltinListArtifacts:
		return summarizeListArtifactsArgs(args)
	case "spawn_agent":
		return summarizeSpawnArgs(args)
	default:
		return summarizeGenericToolArgs(rawArgs)
	}
}

const genericToolSummaryWidth = 120

// Keep the requested change legible both before approval and on replay. A
// call row describes an intention; the dock reflects only committed changes.
func summarizeTodoArgs(args tools.Args) string {
	var label string
	switch args.String("operation") {
	case "add":
		label = "add · " + args.String("text")
	case "rename":
		label = fmt.Sprintf("rename #%d · %s", args.Int("number", 0), args.String("text"))
	case "status":
		label = fmt.Sprintf("#%d → %s", args.Int("number", 0), args.String("state"))
		if reason := args.String("reason"); reason != "" {
			label += " · " + reason
		}
	case "list":
		label = "view checklist"
		if after := args.Int("after", 0); after > 0 {
			label += fmt.Sprintf(" after #%d", after)
		}
	default:
		return summarizeGenericToolArgs(args)
	}
	return style.Truncate(turnfmt.CleanActivityText(label), genericToolSummaryWidth)
}

func PlanHeading(text, path string) string {
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "#"))
		if line != "" {
			return line
		}
	}
	return strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
}

func summarizeWritePlanArgs(args tools.Args) string {
	text := args.String("text")
	if heading := PlanHeading(text, ""); heading != "" {
		return style.Truncate(turnfmt.CleanActivityText(heading), genericToolSummaryWidth)
	}
	return fmt.Sprintf("%d bytes", len(text))
}

// summarizeSandboxProposeArgs names a proposal by how many items it holds
// and the command they are for.
func summarizeSandboxProposeArgs(args tools.Args) string {
	items, _ := args["items"].([]any)
	summary := fmt.Sprintf("%d %s", len(items), PluralWord(len(items), "item", "items"))
	if command := summarizeBashCommand(args); command != "" {
		summary += " for " + command
	}
	return style.Truncate(summary, genericToolSummaryWidth)
}

// SummarizeAskUserArgs names a question by its first meaningful line, without
// the Markdown that would be noise on a one-line row.
func SummarizeAskUserArgs(args tools.Args) string {
	return style.Truncate(askQuestionSummary(args.String("question")), genericToolSummaryWidth)
}

func askQuestionSummary(question string) string {
	for _, line := range strings.Split(question, "\n") {
		line = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "#"))
		if line == "" {
			continue
		}
		// Inline emphasis and code markers are noise on a one-line row;
		// underscores stay, since identifiers use them.
		return strings.NewReplacer("**", "", "__", "", "~~", "", "`", "", "*", "").Replace(line)
	}
	return ""
}

// summarizeSpawnArgs names a spawned agent by its label, or by the first
// line of its brief.
func summarizeSpawnArgs(args tools.Args) string {
	label := args.String("label")
	if strings.TrimSpace(label) == "" {
		label = args.String("task_name")
	}
	brief := args.String("message")
	if brief == "" {
		brief = args.String("task")
	} // Historical transcripts.
	return SpawnLabel(label, brief)
}

// SpawnLabel names a spawn by its label, else by the first line of its brief.
// The tool row, the child's tab, and the session picker all use it.
func SpawnLabel(label, task string) string {
	if label = strings.TrimSpace(label); label != "" {
		return style.Truncate(label, 60)
	}
	return style.Truncate(strings.TrimSpace(task), 60)
}

// summarizeGenericToolArgs gives custom and MCP tools a useful approval label
// without dumping arbitrary payloads into the terminal. Only scalar top-level
// values are shown; nested objects and arrays are represented by their shape.
// Sorting makes the result stable across Go's randomized map iteration order.
func summarizeGenericToolArgs(args map[string]any) string {
	if len(args) == 0 {
		return ""
	}

	keys := make([]string, 0, len(args))
	for key := range args {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		value := genericToolArgValue(args[key])
		if sensitiveToolArgKey(key) {
			value = "<redacted>"
		}
		parts = append(parts, compactToolArgKey(key)+"="+value)
	}
	return style.Truncate(strings.Join(parts, ", "), genericToolSummaryWidth)
}

func compactToolArgKey(key string) string {
	key = strings.Join(strings.Fields(key), " ")
	return style.Truncate(key, 32)
}

func genericToolArgValue(value any) string {
	switch v := value.(type) {
	case nil:
		return "null"
	case string:
		return strconv.Quote(v)
	case bool:
		return strconv.FormatBool(v)
	case float64:
		return strconv.FormatFloat(v, 'g', -1, 64)
	case map[string]any:
		return fmt.Sprintf("{%d fields}", len(v))
	case []any:
		return fmt.Sprintf("[%d items]", len(v))
	default:
		// JSON decoding should constrain values to the cases above. Keep the
		// fallback opaque in case that contract changes; never dump an unknown
		// nested payload into an approval prompt.
		return "<value>"
	}
}

func sensitiveToolArgKey(key string) bool {
	for _, word := range splitToolArgKey(key) {
		switch word {
		case "token", "key", "secret", "password", "auth", "authorization", "authentication", "credential", "credentials", "cookie", "cookies",
			"apikey", "accesskey", "privatekey", "secretkey", "signingkey":
			return true
		}
		// Cover common unsplit spellings such as accesstoken, clientsecret,
		// and cookiejar without treating ordinary keys like "author" or
		// "monkey" as sensitive.
		for _, marker := range []string{"token", "secret", "password", "credential", "cookie"} {
			if strings.Contains(word, marker) {
				return true
			}
		}
	}
	return false
}

func splitToolArgKey(key string) []string {
	var normalized strings.Builder
	var previous rune
	for _, r := range key {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			normalized.WriteByte(' ')
			previous = 0
			continue
		}
		if unicode.IsUpper(r) && previous != 0 && (unicode.IsLower(previous) || unicode.IsDigit(previous)) {
			normalized.WriteByte(' ')
		}
		normalized.WriteRune(unicode.ToLower(r))
		previous = r
	}
	return strings.Fields(normalized.String())
}

func summarizeReadArgs(args tools.Args) string {
	summary := style.Truncate(args.String("file_path"), 120)
	if offset := args.Int("offset", 0); offset > 0 {
		limit := args.Int("limit", 0)
		if limit > 0 {
			summary += fmt.Sprintf(" (lines %d-%d)", offset, offset+limit)
		} else {
			summary += fmt.Sprintf(" (from line %d)", offset)
		}
	}
	return summary
}

func summarizeReadFileArgs(args tools.Args) string {
	summary := style.Truncate(args.String("path"), 120)
	if detail := summarizePageArgs(args); detail != "" {
		summary += " " + detail
	}
	return summary
}

func summarizePageArgs(args tools.Args) string {
	if query := args.String("query"); query != "" {
		return fmt.Sprintf("(query %q)", style.Truncate(query, 40))
	}
	if _, hasByte := args["byte_offset"]; hasByte {
		if byteOffset := args.Int("byte_offset", 0); byteOffset > 0 {
			return fmt.Sprintf("(from byte %d)", byteOffset)
		}
	}
	if offset := args.Int("offset", 0); offset > 0 {
		if limit := args.Int("limit", 0); limit > 0 {
			return fmt.Sprintf("(lines %d-%d)", offset, offset+limit-1)
		}
		if offset > 1 {
			return fmt.Sprintf("(from line %d)", offset)
		}
	}
	return ""
}

const shortArtifactHexLen = 8

// ShortArtifactID shortens a canonical sha256:<64-hex> artifact ID to its
// first 8 hex characters. Returns "" for anything that is not a valid ID.
func ShortArtifactID(id string) string {
	id = strings.TrimSpace(id)
	if !artifacts.ValidID(id) {
		return ""
	}
	digest := strings.TrimPrefix(id, "sha256:")
	return digest[:shortArtifactHexLen]
}

func summarizeReadArtifactArgs(args tools.Args) string {
	id := strings.TrimSpace(args.String("id"))
	target := ShortArtifactID(id)
	if target == "" {
		target = style.Truncate(id, 24)
	}
	detail := summarizePageArgs(args)
	if target != "" && detail != "" {
		return target + " " + detail
	}
	if target != "" {
		return target
	}
	return detail
}

func summarizeRestoreArtifactArgs(args tools.Args) string {
	path := style.Truncate(args.String("path"), 120)
	short := ShortArtifactID(args.String("id"))
	switch {
	case path != "" && short != "":
		return path + " (from " + short + ")"
	case path != "":
		return path
	case short != "":
		return "from " + short
	default:
		return ""
	}
}

func summarizeReadTranscriptArgs(args tools.Args) string {
	return summarizePageArgs(args)
}

func summarizeListArtifactsArgs(args tools.Args) string {
	if offset := args.Int("offset", 0); offset > 1 {
		return fmt.Sprintf("from #%d", offset)
	}
	return ""
}

func summarizeReadSkillFileArgs(args tools.Args) string {
	skill := style.Truncate(args.String("skill"), 120)
	path := style.Truncate(args.String("path"), 120)
	if skill != "" && path != "" {
		return skill + "/" + path
	}
	return skill + path
}

func summarizeBashCommand(args tools.Args) string {
	cmd := args.String("command")
	if cmd == "" {
		return ""
	}

	lines := strings.SplitN(cmd, "\n", 20)
	first := lines[0]

	if idx := strings.Index(first, "<<"); idx >= 0 && len(lines) > 1 {
		prefix := strings.TrimSpace(first[:idx+2])
		for _, line := range lines[1:] {
			line = strings.TrimSpace(line)
			if line != "" && line != "EOF" && line != "'EOF'" {
				return style.Truncate(prefix+" "+line, 120)
			}
		}
	}

	return style.Truncate(first, 120)
}

// ToolLineBody joins a settled tool line's parts the same way in every
// frontend: "bash · 3 lines · 1.2s". The label leads because it is what the
// eye scans for; the metadata and the duration may each be empty.
func ToolLineBody(label, meta, duration string) string {
	parts := []string{label}
	if meta != "" {
		parts = append(parts, meta)
	}
	if duration != "" {
		parts = append(parts, duration)
	}
	return strings.Join(parts, " · ")
}

// ResultLineMeta summarizes how much output a successful tool handed the
// model, as a human count of lines. Empty output earns no annotation rather
// than a noisy "0 lines". A tool whose result is a value rather than a body
// says what it was instead, through ToolResultMeta.
func resultLineMeta(result string) string {
	result = strings.TrimRight(result, "\n")
	if strings.TrimSpace(result) == "" {
		return ""
	}
	if n := strings.Count(result, "\n") + 1; n != 1 {
		return fmt.Sprintf("%d lines", n)
	}
	return "1 line"
}

// ToolResultMeta is the success annotation for a named tool: ask_user reports
// the choice the user made, every other tool its result size.
func ToolResultMeta(toolName, result string) string {
	if toolName == AskUserToolName {
		if meta := askUserResultMeta(result); meta != "" {
			return meta
		}
	}
	return resultLineMeta(result)
}

// askUserAnswer is the parts of ask_user's JSON result the transcript shows.
type askUserAnswer struct {
	Outcome string `json:"outcome"`
	Choice  string `json:"choice"`
	Index   int    `json:"index"`
	Text    string `json:"text"`
	Why     string `json:"why"`
}

// parseAskUserAnswer reads a result only when it names an outcome, so a
// malformed or foreign result falls back to the ordinary output treatment.
func parseAskUserAnswer(result string) (askUserAnswer, bool) {
	var answer askUserAnswer
	if json.Unmarshal([]byte(strings.TrimSpace(result)), &answer) != nil || answer.Outcome == "" {
		return askUserAnswer{}, false
	}
	return answer, true
}

// AskUserQuestionOf is ask_user's Markdown prompt from a call's arguments.
func AskUserQuestionOf(arguments string) string {
	var args struct {
		Question string `json:"question"`
	}
	if json.Unmarshal([]byte(arguments), &args) != nil {
		return ""
	}
	return strings.TrimSpace(args.Question)
}

// askUserResultMeta is the chosen label, or "dismissed", from the tool's JSON
// result. A free-text answer carries its text.
func askUserResultMeta(result string) string {
	answer, ok := parseAskUserAnswer(result)
	if !ok {
		return ""
	}
	switch answer.Outcome {
	case AskOutcomeAnswered:
		meta := answer.Choice
		if answer.Text != "" {
			meta += ": " + answer.Text
		}
		return style.Truncate(meta, 60)
	case AskOutcomeDismissed:
		return "dismissed"
	}
	return ""
}

// AskUserAnswerLine is the line under the question in an open row: what the
// user chose, or that they dismissed the question.
func AskUserAnswerLine(result string) string {
	answer, ok := parseAskUserAnswer(result)
	if !ok {
		return ""
	}
	switch answer.Outcome {
	case AskOutcomeAnswered:
		if answer.Text != "" {
			return "→ " + answer.Choice + ": " + answer.Text
		}
		return "→ " + answer.Choice
	case AskOutcomeDismissed:
		return "→ dismissed"
	}
	return ""
}

// ToolFailureMeta extracts a compact descriptor from a failed tool call: the
// process exit code when the error chain carries one (bash and shell tools),
// nothing otherwise. Deliberately no output text — the ✗ line stays metadata
// only, and the model still receives the full error.
func toolFailureMeta(err error) string {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() >= 0 {
		return fmt.Sprintf("exit %d", exitErr.ExitCode())
	}
	return ""
}

// ApprovalViewMaxLines caps the [v]iew block so a giant generated script can't
// scroll the approval prompt's context away.
const ApprovalViewMaxLines = 24

// ExpandToolCall renders a tool call's full arguments for the approval [v]iew
// key: the verbatim command for bash, pretty-printed JSON with sensitive
// values redacted for everything else. Multi-line plain text, capped at
// ApprovalViewMaxLines; the caller owns styling.
func ExpandToolCall(tc messages.ChatMessageToolCall) string {
	if cmd, ok := BashCommandOf(tc); ok {
		return capLines(cmd, ApprovalViewMaxLines)
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(tc.Arguments), &raw); err != nil {
		// Malformed JSON would be executed as-is by the tool layer's own error
		// path; show the payload rather than pretend there are no arguments.
		return capLines(tc.Arguments, ApprovalViewMaxLines)
	}
	redactSensitiveArgs(raw)
	// Encoder rather than MarshalIndent: the latter HTML-escapes angle
	// brackets, garbling the redaction marker into unicode escapes.
	var pretty bytes.Buffer
	enc := json.NewEncoder(&pretty)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(raw); err != nil {
		return capLines(tc.Arguments, ApprovalViewMaxLines)
	}
	return capLines(strings.TrimRight(pretty.String(), "\n"), ApprovalViewMaxLines)
}

// BashCommandOf is the shell command a bash call runs, when the call is one:
// the one argument a reader wants to see, shown verbatim instead of the JSON
// envelope around it. Trailing newlines go; a blank command is no command.
func BashCommandOf(tc messages.ChatMessageToolCall) (string, bool) {
	if tc.Name != "bash" {
		return "", false
	}
	var raw struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal([]byte(tc.Arguments), &raw); err != nil || strings.TrimSpace(raw.Command) == "" {
		return "", false
	}
	return strings.TrimRight(raw.Command, "\n"), true
}

// redactSensitiveArgs replaces sensitive values anywhere in a decoded JSON
// argument tree, so a token nested inside a headers or config object is
// hidden just like one at the top level.
func redactSensitiveArgs(v any) {
	switch node := v.(type) {
	case map[string]any:
		for key, value := range node {
			if sensitiveToolArgKey(key) {
				node[key] = "<redacted>"
				continue
			}
			redactSensitiveArgs(value)
		}
	case []any:
		for _, item := range node {
			redactSensitiveArgs(item)
		}
	}
}

// capLines bounds s to max lines, noting how much was elided.
func capLines(s string, max int) string {
	lines := strings.Split(s, "\n")
	if len(lines) <= max {
		return s
	}
	kept := lines[:max]
	return strings.Join(kept, "\n") + fmt.Sprintf("\n… (+%d more lines)", len(lines)-max)
}

func PluralWord(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
