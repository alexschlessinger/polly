package swarm

import (
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	swarmresult "github.com/alexschlessinger/pollytool/swarm/internal/result"
	"github.com/alexschlessinger/pollytool/tools"
)

const (
	completionToolName   = swarmresult.CompletionToolName
	resultCorrectionKey  = swarmresult.ResultCorrectionKey
	maxResultCorrections = swarmresult.MaxResultCorrections
	resultErrorBytes     = swarmresult.ResultErrorBytes
	resultIsFinal        = swarmresult.ResultIsFinal
)

type structuredResultState struct {
	inner           *swarmresult.Structured
	toolValueSchema map[string]any
	corrections     int
	correctionText  string
}

func newStructuredResult(e *Execution, task string, toolEnabled bool) (*structuredResultState, error) {
	inner, err := swarmresult.NewStructured(e, task, toolEnabled)
	if err != nil {
		return nil, err
	}
	return &structuredResultState{inner: inner, toolValueSchema: inner.ToolValueSchema()}, nil
}

func elideMiddle(text string, limit int) string { return swarmresult.ElideMiddle(text, limit) }

func addResultGuidance(req *llm.CompletionRequest, guidance string) {
	swarmresult.AddGuidance(req, guidance)
}

func (s *structuredResultState) decode(text string, wrapped bool) (any, error) {
	return s.inner.Decode(text, wrapped)
}
func (s *structuredResultState) register(registry *tools.ToolRegistry) { s.inner.Register(registry) }
func (s *structuredResultState) guidance(resultSchema map[string]any) string {
	return s.inner.Guidance(resultSchema)
}
func (s *structuredResultState) bind(cb *llm.AgentCallbacks) { s.inner.Bind(cb) }
func (s *structuredResultState) acceptSaved(c *StructuredCompletion) error {
	return s.inner.AcceptSaved(c)
}
func (s *structuredResultState) accepted() *StructuredCompletion { return s.inner.Accepted() }

func (s *structuredResultState) correctionMessage(text string) messages.ChatMessage {
	return swarmresult.CorrectionMessage(s.corrections, text)
}

func (s *structuredResultState) applyCheckpoint(state *State, e *Execution, appended []messages.ChatMessage) error {
	if s.inner != nil {
		return s.inner.ApplyCheckpoint(state, e, appended)
	}
	return swarmresult.ApplyCheckpointCorrections(state, e, appended, s.corrections, s.correctionText, "", false, nil, "")
}
