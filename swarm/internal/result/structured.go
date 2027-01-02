// Package result implements member final-result validation, structured JSON
// schema completion, output-directory artifact capture, and recoverable pause
// error types for swarm executions.
package result

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/schema"
	swarmstate "github.com/alexschlessinger/pollytool/swarm/internal/state"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/google/jsonschema-go/jsonschema"
)

const (
	CompletionToolName   = "swarm_complete"
	ResultCorrectionKey  = "swarm_result_correction"
	MaxResultCorrections = 3
	// ResultErrorBytes bounds a validation error quoted back to the model. The
	// schema library embeds the offending value in several of its messages, and
	// a large value would otherwise return to the model in the receipt and again
	// in the correction, on top of the arguments it already sent.
	ResultErrorBytes = 512
	// ResultIsFinal goes into every correction. A model unsure whether its value
	// will parse this time may send a probe first ({"summary":"s"}); the probe
	// validates and is delivered as the result.
	ResultIsFinal = "The first value that validates is final, so never send a placeholder or a test value."
)

// resultShapeRules names the slips seen in refused values: a key spelled with
// the wrong case, a value sent as a JSON string, and placeholder text.
const resultShapeRules = "Spell keys exactly as the schema declares them, case included; send the object itself, never a JSON string of it; fill every field with real content, not placeholder text."

type completionCallKey struct{}

// Structured tracks typed completion validation and correction turns for one
// execution. Tool callbacks may run concurrently across a tool batch, so mu
// guards the mutable completion/correction fields.
type Structured struct {
	mu              sync.Mutex
	validator       *jsonschema.Resolved
	toolValueSchema map[string]any
	toolEnabled     bool
	task            string
	corrections     int
	pendingInput    string
	correctionText  string
	lastError       string
	candidate       *swarmstate.StructuredCompletion
	accepted        *swarmstate.StructuredCompletion
	acceptedText    string
	validatedCallID string
	validatedArgs   string
	validatedValue  any
}

// NewStructured compiles e.Request.Schema and initializes completion state.
func NewStructured(e *swarmstate.Execution, task string, toolEnabled bool) (*Structured, error) {
	data, err := json.Marshal(e.Request.Schema)
	if err != nil {
		return nil, err
	}
	var raw jsonschema.Schema
	if err = json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("result schema: %w", err)
	}
	compiled, err := raw.Resolve(nil)
	if err != nil {
		return nil, fmt.Errorf("result schema: %w", err)
	}
	var toolValueSchema map[string]any
	if err = json.Unmarshal(data, &toolValueSchema); err != nil {
		return nil, err
	}
	rebaseCompletionRefs(toolValueSchema)
	return &Structured{
		validator:       compiled,
		toolValueSchema: toolValueSchema,
		task:            task,
		toolEnabled:     toolEnabled,
		corrections:     e.ResultCorrections,
		pendingInput:    e.PendingResultCorrection,
	}, nil
}

// Local pointers must still address the original result schema after nesting
// it in tool parameters. Walk schema keywords only, never literal JSON values
// in const/default/examples. A nested $id establishes its own reference base.
func rebaseCompletionRefs(node map[string]any) {
	if id, _ := node["$id"].(string); id != "" {
		return
	}
	for _, key := range []string{"$ref", "$dynamicRef", "$recursiveRef"} {
		if ref, _ := node[key].(string); ref == "#" || strings.HasPrefix(ref, "#/") {
			node[key] = "#/properties/value" + strings.TrimPrefix(ref, "#")
		}
	}
	eachSubschema(node, func(child map[string]any) bool {
		rebaseCompletionRefs(child)
		return true
	})
}

// eachSubschema visits every schema nested directly in node: the values of
// the keyword maps and the schema-valued keywords, in a fixed order, never
// literal JSON in const, default or examples. Returning false stops traversal.
func eachSubschema(node map[string]any, visit func(map[string]any) bool) bool {
	child := func(value any) bool {
		if m, ok := value.(map[string]any); ok {
			return visit(m)
		}
		return true
	}
	for _, key := range []string{"properties", "patternProperties", "$defs", "definitions", "dependentSchemas", "dependencies"} {
		if children, ok := node[key].(map[string]any); ok {
			for _, name := range slices.Sorted(maps.Keys(children)) {
				if !child(children[name]) {
					return false
				}
			}
		}
	}
	for _, key := range []string{"items", "prefixItems", "allOf", "anyOf", "oneOf", "additionalItems", "additionalProperties", "unevaluatedItems", "unevaluatedProperties", "contains", "propertyNames", "not", "if", "then", "else", "contentSchema"} {
		if children, ok := node[key].([]any); ok {
			for _, c := range children {
				if !child(c) {
					return false
				}
			}
		} else if !child(node[key]) {
			return false
		}
	}
	return true
}

// Decode parses and validates a JSON value (wrapped under {"value": ...} for
// tool calls, or bare for no-tools completions).
func (s *Structured) Decode(text string, wrapped bool) (any, error) {
	v, err := schema.DecodeJSON(text)
	if err != nil {
		return nil, err
	}
	if wrapped {
		object, ok := v.(map[string]any)
		if !ok || len(object) != 1 {
			return nil, errors.New("expected exactly one argument: value")
		}
		v, ok = object["value"]
		if !ok {
			return nil, errors.New("missing value argument")
		}
	}
	if err = s.validator.Validate(v); err == nil {
		return v, nil
	}
	// A value sent as a JSON string is decoded once: the model wrapped the
	// value it meant to send. Coercion runs only when the root rejects
	// strings, so a string a schema accepts is never touched and one that
	// fails a content constraint keeps that error.
	if encoded, ok := v.(string); ok && s.rootTypeMismatch(v) != "" {
		if inner, decodeErr := schema.DecodeJSON(encoded); decodeErr == nil {
			innerErr := s.validator.Validate(inner)
			if innerErr == nil {
				return inner, nil
			}
			return nil, fmt.Errorf("value is a JSON string; decoding it gives a value that is also invalid: %w", s.resultError(inner, innerErr))
		}
	}
	return nil, s.resultError(v, err)
}

// resultError renders a validation failure without quoting the value: a root
// type mismatch is reported by type alone, anything else is the library's
// message with its middle elided, followed by the schema's spelling of any
// key that differs from it only by case. The tail survives because that is
// where the library puts its diagnosis and where the hint goes.
func (s *Structured) resultError(v any, err error) error {
	if msg := s.rootTypeMismatch(v); msg != "" {
		return errors.New(msg)
	}
	text := err.Error()
	return errors.New(ElideMiddle(text, ResultErrorBytes) + s.keyHint(text))
}

// keyHint names the schema's spelling of each key the validator refused. A
// key that differs only by case trips additionalProperties before required,
// so without it the model learns that "Detail" is unexpected but not that
// "detail" is missing. It reads the full message and is appended after the
// elision, at the tail that every later cut keeps.
func (s *Structured) keyHint(msg string) string {
	const marker = "unexpected additional properties ["
	start := strings.Index(msg, marker)
	if start < 0 {
		return ""
	}
	list := msg[start+len(marker):]
	end := strings.IndexByte(list, ']')
	if end < 0 {
		return ""
	}
	var wanted []string
	for list = list[:end]; list != ""; {
		list = strings.TrimLeft(list, " ")
		quoted, err := strconv.QuotedPrefix(list)
		if err != nil {
			break
		}
		list = list[len(quoted):]
		name, _ := strconv.Unquote(quoted)
		if want := schemaPropertyLike(s.toolValueSchema, name); want != "" && want != name {
			if q := strconv.Quote(want); !slices.Contains(wanted, q) {
				wanted = append(wanted, q)
			}
		}
	}
	if len(wanted) == 0 {
		return ""
	}
	slices.Sort(wanted)
	return " (did you mean " + strings.Join(wanted, ", ") + "?)"
}

// schemaPropertyLike finds a property declared anywhere in the schema whose
// name equals name ignoring case. An exact declaration wins, so a key that is
// merely misplaced gets no hint.
func schemaPropertyLike(node map[string]any, name string) string {
	if properties, ok := node["properties"].(map[string]any); ok {
		if _, exact := properties[name]; exact {
			return name
		}
		for _, key := range slices.Sorted(maps.Keys(properties)) {
			if strings.EqualFold(key, name) {
				return key
			}
		}
	}
	found := ""
	eachSubschema(node, func(child map[string]any) bool {
		found = schemaPropertyLike(child, name)
		return found == ""
	})
	return found
}

// spelled writes a small count as a word, so a failure reads as prose.
func spelled(n int) string {
	words := []string{"zero", "one", "two", "three", "four", "five", "six", "seven", "eight", "nine"}
	if n >= 0 && n < len(words) {
		return words[n]
	}
	return strconv.Itoa(n)
}

// rootTypeMismatch names the root type a value fails, or "" when the root
// declares no type or accepts the value's type.
func (s *Structured) rootTypeMismatch(v any) string {
	root := s.validator.Schema()
	if root == nil {
		return ""
	}
	want := root.Types
	if root.Type != "" {
		want = []string{root.Type}
	}
	if len(want) == 0 {
		return ""
	}
	got := jsonTypeName(v)
	for _, name := range want {
		if name == got || name == "number" && got == "integer" {
			return ""
		}
	}
	wanted := strings.Join(want, " or ")
	msg := "value has type " + got + ", want " + wanted
	if got == "string" {
		msg += " (send the " + wanted + " itself, not a JSON string)"
	}
	return msg
}

func jsonTypeName(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case float64:
		if x == float64(int64(x)) {
			return "integer"
		}
		return "number"
	case string:
		return "string"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	return fmt.Sprintf("%T", v)
}

// ElideMiddle keeps the head and tail of text within limit bytes, cutting on
// rune boundaries, with a marker counting the omitted bytes.
func ElideMiddle(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	head := limit / 2
	for head > 0 && !utf8.RuneStart(text[head]) {
		head--
	}
	tail := len(text) - (limit - limit/2)
	for tail < len(text) && !utf8.RuneStart(text[tail]) {
		tail++
	}
	return fmt.Sprintf("%s ... [%d bytes elided] ... %s", text[:head], tail-head, text[tail:])
}

// Register installs the exclusive swarm_complete tool on registry.
func (s *Structured) Register(registry *tools.ToolRegistry) {
	registry.Register(&tools.Func{
		Name: CompletionToolName, Exclusive: true, Strict: true, ParentOnly: true,
		Desc:   "Finish this execution with the requested typed value under the task's completion requirement. Complete the investigation first. The first value that validates is final and is what gets delivered: send the complete value, never a placeholder or a test value. Pass the value itself as the value argument, never a string containing its JSON, and spell its keys exactly as the schema declares them, case included. Make this your last call.",
		Params: schema.Params{"value": s.toolValueSchema}, Required: []string{"value"},
		Run: func(ctx context.Context, _ tools.Args) (string, error) {
			call, ok := ctx.Value(completionCallKey{}).(messages.ChatMessageToolCall)
			if !ok {
				return "", errors.New("completion requires its active execution")
			}
			if s.HasCandidate() {
				return "", errors.New("a completion value was already accepted in this batch")
			}
			value, err := s.Decode(call.Arguments, true)
			if err != nil {
				return "", fmt.Errorf("invalid completion value: %w", err)
			}
			s.mu.Lock()
			s.validatedCallID, s.validatedArgs, s.validatedValue = call.ID, call.Arguments, value
			s.mu.Unlock()
			return "Validated completion received; the runtime will deliver it or submit it for review according to the task requirement.", nil
		},
	})
	registry.MarkAlwaysAllowed(CompletionToolName)
}

// Guidance returns the system instruction explaining how to return a typed result.
func (s *Structured) Guidance(resultSchema map[string]any) string {
	if s.toolEnabled {
		return "Complete the assigned work using tools as needed. Finish this execution by calling swarm_complete with the requested value as your last call. Pass the value itself as the value argument, never a string containing its JSON. The runtime delivers or submits that value according to the task's completion requirement. Use swarm_publish only for findings or artifacts another worker needs during ongoing work; final results need no separate publication. Do not claim another task or finish with prose instead of swarm_complete."
	}
	encoded, _ := json.Marshal(resultSchema)
	return "Tools are disabled. Return only a JSON value matching this result schema, without Markdown fences or surrounding prose: " + string(encoded)
}

// AddGuidance appends guidance to req's leading system message (or prepends one).
func AddGuidance(req *llm.CompletionRequest, guidance string) {
	req.Messages = append([]messages.ChatMessage(nil), req.Messages...)
	if len(req.Messages) > 0 && req.Messages[0].Role == messages.MessageRoleSystem {
		req.Messages[0].Content += "\n\n" + guidance
	} else {
		req.Messages = append([]messages.ChatMessage{{Role: messages.MessageRoleSystem, Content: guidance}}, req.Messages...)
	}
}

// Bind wires structured completion capture and bounded correction retries onto cb.
func (s *Structured) Bind(cb *llm.AgentCallbacks) {
	admit := cb.AdmitInput
	cb.AdmitInput = func(ctx context.Context) ([]messages.ChatMessage, error) {
		var input []messages.ChatMessage
		if admit != nil {
			var err error
			input, err = admit(ctx)
			if err != nil {
				return nil, err
			}
		}
		s.mu.Lock()
		pending := s.pendingInput
		if pending != "" {
			// Failed admission stops the slice; durable pending input survives
			// until the checkpoint actually includes this message.
			s.pendingInput = ""
			input = append(input, CorrectionMessage(s.corrections, pending))
		}
		s.mu.Unlock()
		return input, nil
	}
	before := cb.BeforeToolExecute
	cb.BeforeToolExecute = func(ctx context.Context, call messages.ChatMessageToolCall, args map[string]any) context.Context {
		if before != nil {
			ctx = before(ctx, call, args)
		}
		if call.Name == CompletionToolName {
			ctx = context.WithValue(ctx, completionCallKey{}, call)
		}
		return ctx
	}
	usage := cb.OnIterationUsage
	cb.OnIterationUsage = func(iteration, input, output int) {
		s.mu.Lock()
		s.candidate, s.accepted = nil, nil
		s.validatedCallID, s.validatedArgs, s.validatedValue = "", "", nil
		s.lastError = "missing typed completion; finish with " + CompletionToolName
		s.mu.Unlock()
		if usage != nil {
			usage(iteration, input, output)
		}
	}
	result := cb.OnToolResult
	cb.OnToolResult = func(call messages.ChatMessageToolCall, receipt messages.ChatMessage) {
		if call.Name == CompletionToolName {
			if success, known := receipt.ToolSucceeded(); known && success {
				s.mu.Lock()
				cached := s.validatedCallID == call.ID && s.validatedArgs == call.Arguments && (s.validatedCallID != "" || s.validatedArgs != "")
				value := s.validatedValue
				s.validatedCallID, s.validatedArgs, s.validatedValue = "", "", nil
				s.mu.Unlock()
				var err error
				if !cached {
					value, err = s.Decode(call.Arguments, true)
				}
				s.mu.Lock()
				if err == nil {
					s.candidate = &swarmstate.StructuredCompletion{Task: s.task, CallID: call.ID, Value: value}
				} else {
					s.lastError = err.Error()
				}
				s.mu.Unlock()
			} else {
				errText := ElideMiddle(receipt.Content, ResultErrorBytes)
				s.mu.Lock()
				s.lastError = errText
				s.mu.Unlock()
			}
		}
		if result != nil {
			result(call, receipt)
		}
	}
	prior := cb.ContinueAfterFinal
	cb.ContinueAfterFinal = func(ctx context.Context, response *messages.ChatMessage) ([]messages.ChatMessage, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if prior != nil {
			input, err := prior(ctx, response)
			if err != nil || len(input) != 0 {
				return input, err
			}
		}
		if response != nil && response.StopReason == messages.StopReasonMaxTokens {
			return nil, errors.New("structured completion was truncated")
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.toolEnabled && response != nil {
			if len(response.ToolCalls) != 0 {
				return nil, errors.New("tool execution is disabled")
			}
			value, err := s.Decode(response.Content, false)
			if err == nil {
				s.candidate = &swarmstate.StructuredCompletion{Task: s.task, Value: value}
				s.acceptedText = response.Content
			} else {
				s.lastError = err.Error()
			}
		}
		if s.candidate != nil {
			s.accepted = s.candidate
			return nil, nil
		}
		if s.corrections >= MaxResultCorrections {
			return nil, fmt.Errorf("typed result invalid after %s corrections: %s", spelled(MaxResultCorrections), s.lastError)
		}
		// Reserve the correction with the failed final's checkpoint. If the
		// call budget is exhausted, explicit recovery admits the saved prompt
		// before another model call instead of granting another repair.
		s.corrections++
		// The model learns how many attempts remain: the last correction
		// says so, so it does not spend it on a probe.
		countdown := fmt.Sprintf("Correction %d of %d; ", s.corrections, MaxResultCorrections)
		switch remaining := MaxResultCorrections - s.corrections; {
		case remaining == 1:
			countdown += "1 more correction remains after this one, then an invalid result fails the task."
		case remaining > 1:
			countdown += fmt.Sprintf("%d more corrections remain after this one, then an invalid result fails the task.", remaining)
		default:
			countdown += "the next invalid result fails the task."
		}
		instruction := "Correct the result by calling swarm_complete with the complete value matching its schema. " + ResultIsFinal + " Reuse completed investigation; do not repeat successful tool work. " + resultShapeRules
		if !s.toolEnabled {
			instruction = "Correct the result to JSON matching the supplied schema, without prose or Markdown. " + ResultIsFinal + " " + resultShapeRules
		}
		s.correctionText = "Invalid final result: " + s.lastError + "\n" + countdown + " " + instruction
		return []messages.ChatMessage{CorrectionMessage(s.corrections, s.correctionText)}, nil
	}
}

// HasCandidate reports whether this batch delivered a validated completion.
func (s *Structured) HasCandidate() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.candidate != nil
}

// ToolValueSchema returns the rebased value schema used by swarm_complete.
func (s *Structured) ToolValueSchema() map[string]any { return s.toolValueSchema }

// AcceptSaved validates and restores a previously checkpointed completion.
func (s *Structured) AcceptSaved(c *swarmstate.StructuredCompletion) error {
	if err := s.validator.Validate(c.Value); err != nil {
		return err
	}
	s.mu.Lock()
	s.accepted = c
	s.mu.Unlock()
	return nil
}

// Accepted returns the validated completion accepted during the slice, if any.
func (s *Structured) Accepted() *swarmstate.StructuredCompletion {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.accepted
}

// CorrectionMessage constructs the synthetic user prompt carrying correction n.
func CorrectionMessage(n int, text string) messages.ChatMessage {
	return messages.ChatMessage{
		Role:    messages.MessageRoleUser,
		Content: text,
		Metadata: map[string]any{
			messages.MetadataKeyAgentSynthetic: true,
			ResultCorrectionKey:                n,
		},
	}
}

// ApplyCheckpoint commits structured completion or correction progress inside
// the checkpoint transaction.
func (s *Structured) ApplyCheckpoint(state *swarmstate.State, e *swarmstate.Execution, appended []messages.ChatMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return ApplyCheckpointCorrections(state, e, appended, s.corrections, s.correctionText, s.task, s.toolEnabled, s.accepted, s.acceptedText)
}

// ApplyCheckpointCorrections persists correction markers and accepted typed
// completions onto e within the checkpoint transaction.
func ApplyCheckpointCorrections(
	state *swarmstate.State,
	e *swarmstate.Execution,
	appended []messages.ChatMessage,
	corrections int,
	correctionText string,
	taskID string,
	toolEnabled bool,
	accepted *swarmstate.StructuredCompletion,
	acceptedText string,
) error {
	if e.Request.Schema == nil {
		return errors.New("structured execution lost its schema")
	}
	if corrections > e.ResultCorrections {
		e.ResultCorrections = corrections
		e.PendingResultCorrection = correctionText
	}
	// The correction is delivered once the message carrying it is appended,
	// matched by its marker, which comes back as a float from persisted
	// metadata.
	for _, m := range appended {
		if m.Role == messages.MessageRoleUser && tools.Args(m.Metadata).Int(ResultCorrectionKey, -1) == e.ResultCorrections {
			e.PendingResultCorrection = ""
		}
	}
	if accepted == nil {
		return nil
	}
	task := state.Tasks[taskID]
	member := state.Members[e.Member]
	if task == nil || member == nil || member.Task != taskID || task.Execution != e.ID || task.Owner != e.Member || task.Status != "running" {
		return errors.New("typed completion task ownership changed")
	}
	for _, m := range appended {
		if toolEnabled {
			if success, known := m.ToolSucceeded(); m.Role == messages.MessageRoleTool && m.ToolName == CompletionToolName && m.ToolCallID == accepted.CallID && known && success {
				e.Completion = accepted
				return nil
			}
		} else if m.Role == messages.MessageRoleAssistant && len(m.ToolCalls) == 0 && m.Content == acceptedText {
			e.Completion = accepted
			return nil
		}
	}
	return errors.New("typed completion is missing its successful receipt")
}
