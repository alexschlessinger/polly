package bench

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"github.com/alexschlessinger/pollytool/llm/streaming"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"
)

var _ contract.LLM = Provider{}

// installed maps a model name to the controller answering bench/<name>.
var installed sync.Map

// Config configures a synthetic benchmark model instance.
type Config struct {
	Seed          int64
	Headless      bool
	Speed         int
	ContextTokens int
	OutputTokens  int
}

// Stats holds atomic telemetry snapshots from a benchmark controller.
type Stats struct {
	Requests        int64
	ParentTurns     int64
	ChildTurns      int64
	Compactions     int64
	ToolCalls       int64
	ReasoningChunks int64
	ContentChunks   int64
	InputTokens     int64
	OutputTokens    int64
	SwarmSpawns     int64
}

// Controller drives and tracks a live bench/<name> model instance.
type Controller struct {
	cfg           Config
	contextTokens int
	outputTokens  int

	speed   atomic.Int32
	paused  atomic.Bool
	stopped atomic.Bool

	pauseMu sync.Mutex
	pauseCh chan struct{}

	requests        atomic.Int64
	parentTurns     atomic.Int64
	childTurns      atomic.Int64
	compactions     atomic.Int64
	toolCalls       atomic.Int64
	reasoningChunks atomic.Int64
	contentChunks   atomic.Int64
	inputTokens     atomic.Int64
	outputTokensSum atomic.Int64
	swarmSpawns     atomic.Int64
}

// Install registers bench/<name> and returns its live controller.
func Install(name string, cfg Config) *Controller {
	if cfg.Speed < 1 {
		cfg.Speed = 1
	} else if cfg.Speed > 64 {
		cfg.Speed = 64
	}
	if cfg.ContextTokens <= 0 {
		cfg.ContextTokens = 48000
	}
	if cfg.OutputTokens <= 0 {
		cfg.OutputTokens = 8000
	}
	c := &Controller{
		cfg:           cfg,
		contextTokens: cfg.ContextTokens,
		outputTokens:  cfg.OutputTokens,
		pauseCh:       make(chan struct{}),
	}
	c.speed.Store(int32(cfg.Speed))
	installed.Store(name, c)
	return c
}

// Uninstall removes bench/<name>.
func Uninstall(name string) { installed.Delete(name) }

func lookup(name string) (*Controller, bool) {
	v, ok := installed.Load(name)
	if !ok {
		return nil, false
	}
	return v.(*Controller), true
}

// SetSpeed updates the live pacing multiplier (1-64).
func (c *Controller) SetSpeed(speed int) {
	if speed < 1 {
		speed = 1
	} else if speed > 64 {
		speed = 64
	}
	c.speed.Store(int32(speed))
}

// Speed returns the current pacing multiplier.
func (c *Controller) Speed() int {
	return max(1, int(c.speed.Load()))
}

// SetPaused pauses or resumes streaming and tool pacing.
func (c *Controller) SetPaused(paused bool) {
	c.pauseMu.Lock()
	defer c.pauseMu.Unlock()
	was := c.paused.Swap(paused)
	if was && !paused {
		close(c.pauseCh)
		c.pauseCh = make(chan struct{})
	}
}

// Paused reports whether the controller is paused.
func (c *Controller) Paused() bool {
	return c.paused.Load()
}

// Stop wakes any paused waiters and marks the controller stopped.
func (c *Controller) Stop() {
	if c.stopped.Swap(true) {
		return
	}
	c.pauseMu.Lock()
	close(c.pauseCh)
	c.pauseCh = make(chan struct{})
	c.pauseMu.Unlock()
}

// Snapshot returns a point-in-time copy of controller counters.
func (c *Controller) Snapshot() Stats {
	return Stats{
		Requests:        c.requests.Load(),
		ParentTurns:     c.parentTurns.Load(),
		ChildTurns:      c.childTurns.Load(),
		Compactions:     c.compactions.Load(),
		ToolCalls:       c.toolCalls.Load(),
		ReasoningChunks: c.reasoningChunks.Load(),
		ContentChunks:   c.contentChunks.Load(),
		InputTokens:     c.inputTokens.Load(),
		OutputTokens:    c.outputTokensSum.Load(),
		SwarmSpawns:     c.swarmSpawns.Load(),
	}
}

// ResetStats zeroes cumulative counters without resetting sequence state.
func (c *Controller) ResetStats() {
	c.requests.Store(0)
	c.parentTurns.Store(0)
	c.childTurns.Store(0)
	c.compactions.Store(0)
	c.toolCalls.Store(0)
	c.reasoningChunks.Store(0)
	c.contentChunks.Store(0)
	c.inputTokens.Store(0)
	c.outputTokensSum.Store(0)
}

func (c *Controller) waitStep(ctx context.Context, base time.Duration) error {
	for c.paused.Load() {
		if c.stopped.Load() {
			return context.Canceled
		}
		c.pauseMu.Lock()
		ch := c.pauseCh
		stillPaused := c.paused.Load()
		c.pauseMu.Unlock()
		if !stillPaused {
			break
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
	if c.stopped.Load() {
		return context.Canceled
	}
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if base <= 0 {
		return nil
	}
	d := base / time.Duration(c.Speed())
	if d < 50*time.Microsecond {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// Provider answers bench/<name> requests using installed benchmark controllers.
type Provider struct{}

// NewProvider returns the benchmark provider.
func NewProvider() Provider { return Provider{} }

// ChatCompletionStream plays a simulated model response for req.
func (Provider) ChatCompletionStream(ctx context.Context, req *contract.CompletionRequest, processor contract.EventStreamProcessor) <-chan *messages.StreamEvent {
	return contract.RunStream(ctx, 0, 0, processor, adapter{}, func(ctx context.Context, core *streaming.StreamingCore) {
		c, ok := lookup(req.Model)
		if !ok {
			core.EmitError(fmt.Errorf("bench/%s: no benchmark controller is installed", req.Model))
			return
		}
		c.play(ctx, req, core)
	})
}

func (c *Controller) play(ctx context.Context, req *contract.CompletionRequest, core *streaming.StreamingCore) {
	if c.stopped.Load() {
		core.EmitError(context.Canceled)
		return
	}
	c.requests.Add(1)

	switch {
	case isCompactionRequest(req):
		c.playCompaction(ctx, req, core)
	case len(req.Tools) > 0 && !hasTool(req.Tools, "spawn_agent"):
		c.playChild(ctx, req, core)
	default:
		c.playParent(ctx, req, core)
	}
}

func isCompactionRequest(req *contract.CompletionRequest) bool {
	if len(req.Messages) == 0 {
		return false
	}
	if last := req.Messages[len(req.Messages)-1]; last.Role == messages.MessageRoleUser &&
		strings.HasPrefix(last.GetContent(), "This is an internal compaction instruction") {
		return true
	}
	if len(req.Tools) != 0 {
		return false
	}
	if req.Messages[0].Role == messages.MessageRoleSystem && strings.HasPrefix(req.Messages[0].GetContent(), "You compact a conversation") {
		return true
	}
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == messages.MessageRoleUser {
			return strings.HasPrefix(req.Messages[i].GetContent(), "<transcript>\n")
		}
	}
	return false
}

func hasTool(defs []tools.Tool, name string) bool {
	for _, d := range defs {
		if d != nil && d.GetName() == name {
			return true
		}
	}
	return false
}

func (c *Controller) finishUsage(req *contract.CompletionRequest, core *streaming.StreamingCore, emittedBytes int, isCompaction bool) {
	msgBytes := 0
	for _, m := range req.Messages {
		msgBytes += len(m.GetContent()) + len(m.Reasoning) + len(m.ToolCallID)
		for _, tc := range m.ToolCalls {
			msgBytes += len(tc.Name) + len(tc.Arguments)
		}
	}
	inTok := max(64, msgBytes/2)
	if !isCompaction {
		// Scale input tokens comfortably so long sessions reach compaction naturally.
		inTok = max(inTok, msgBytes/2+len(req.Tools)*18)
	}
	outTok := max(16, emittedBytes/4)
	cacheRead := (inTok * 3) / 5
	cacheWrite := inTok / 10
	cost := float64(inTok)*0.0000015 + float64(outTok)*0.000006

	c.inputTokens.Add(int64(inTok))
	c.outputTokensSum.Add(int64(outTok))
	core.SetTokenUsage(inTok, outTok)
	core.SetPromptCacheUsage(cacheRead, cacheWrite)
	core.SetReportedCost(cost)
}

type adapter struct{}

func (adapter) ProcessChunk(any, streaming.StreamStateInterface) error                   { return nil }
func (adapter) EnrichFinalMessage(*messages.ChatMessage, streaming.StreamStateInterface) {}

// ListModels advertises every installed benchmark controller with tool,
// reasoning, and pricing metadata so request preparation, context meters, and
// cost tracking behave as with a real model.
func ListModels(_ context.Context, _ *http.Client, t contract.ModelTarget) (contract.ModelCatalog, error) {
	yes := true
	info := func(name string, c *Controller) contract.ModelInfo {
		window := c.contextTokens
		output := c.outputTokens
		return contract.ModelInfo{
			ID:   name,
			Name: "bench " + name,
			Pricing: map[string]any{
				"input":  1.5,
				"output": 6.0,
			},
			PricingUnit: "per_1m_tokens",
			ModelCapabilities: contract.ModelCapabilities{
				Chat:             &yes,
				Tools:            &yes,
				Reasoning:        &yes,
				InputModalities:  []string{"text"},
				OutputModalities: []string{"text"},
				ContextTokens:    &window,
				OutputTokens:     &output,
			},
		}
	}
	var catalog contract.ModelCatalog
	if t.Model != "" {
		c, ok := lookup(t.Model)
		if !ok {
			return catalog, contract.ErrModelMetadataUnknown
		}
		catalog.Models = append(catalog.Models, info(t.Model, c))
		return catalog, nil
	}
	installed.Range(func(key, val any) bool {
		name, _ := key.(string)
		c, _ := val.(*Controller)
		if c != nil {
			catalog.Models = append(catalog.Models, info(name, c))
		}
		return true
	})
	return catalog, nil
}

var _ = errors.New
