package panes

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/rex"
)

type recordingRexRunner struct {
	run func(ctx context.Context, spec rex.CommandSpec) (rex.CommandResult, error)
}

func (r *recordingRexRunner) Run(ctx context.Context, spec rex.CommandSpec) (rex.CommandResult, error) {
	return r.run(ctx, spec)
}

func (r *recordingRexRunner) Start(context.Context, rex.CommandSpec) (rex.StreamProcess, error) {
	return nil, errors.New("unused")
}

func assertImmediateExitLayout(t *testing.T, label string, layout *rex.Layout) {
	t.Helper()
	if layout == nil {
		t.Fatalf("%s: nil layout", label)
	}
	if layout.Split != nil {
		assertImmediateExitLayout(t, label+".before", layout.Split.Before)
		assertImmediateExitLayout(t, label+".after", layout.Split.After)
		return
	}
	if layout.Block == nil {
		t.Fatalf("%s: layout node has neither block nor split", label)
	}
	raw, err := json.Marshal(layout.Block.Options)
	if err != nil {
		t.Fatalf("%s: marshal options: %v", label, err)
	}
	var opts rex.TerminalOptions
	if err := json.Unmarshal(raw, &opts); err != nil {
		t.Fatalf("%s: unmarshal options: %v", label, err)
	}
	if opts.Shell != "none" {
		t.Fatalf("%s: shell = %q, want none", label, opts.Shell)
	}
	if opts.Exit == nil || opts.Exit.OnCompletion == nil || !*opts.Exit.OnCompletion {
		t.Fatalf("%s: exit.on_completion = %+v, want true", label, opts.Exit)
	}
	if opts.Exit.QuickExitThresholdMS == nil || *opts.Exit.QuickExitThresholdMS != 0 {
		t.Fatalf("%s: exit.quick_exit_threshold_ms = %+v, want 0", label, opts.Exit)
	}
}

func TestRexRelayPanelsDisableQuickExitHold(t *testing.T) {
	var seenLayouts []*rex.Layout
	runner := &recordingRexRunner{
		run: func(_ context.Context, spec rex.CommandSpec) (rex.CommandResult, error) {
			method := ""
			if len(spec.Args) >= 2 {
				method = spec.Args[len(spec.Args)-2]
			}
			switch method {
			case "session.view":
				return rex.CommandResult{Stdout: []byte(`{
					"revision": 1,
					"session_id": "session:1",
					"windows": [{
						"window_id": "window:1",
						"layers": [{
							"layer_id": "layer:1",
							"kind": "tiled",
							"layout": {"rect": [0, 0, 1, 1], "block_id": "block:anchor"},
							"blocks": [{"block_id": "block:anchor"}]
						}]
					}]
				}`)}, nil
			case "session.new_layer":
				var req rex.NewLayerRequest
				if err := json.Unmarshal(spec.Stdin, &req); err != nil {
					t.Fatalf("decode new_layer: %v", err)
				}
				seenLayouts = append(seenLayouts, req.Layout)
				return rex.CommandResult{Stdout: []byte(`{"layer_id":"layer:2","block_ids":["block:float"],"revision":2}`)}, nil
			case "session.new_split":
				var req rex.NewSplitRequest
				if err := json.Unmarshal(spec.Stdin, &req); err != nil {
					t.Fatalf("decode new_split: %v", err)
				}
				seenLayouts = append(seenLayouts, req.Layout)
				return rex.CommandResult{Stdout: []byte(`{"anchor_id":"block:anchor","block_ids":["block:split"],"split_ids":["split:1"],"revision":3}`)}, nil
			case "session.new_window":
				var req rex.NewWindowRequest
				if err := json.Unmarshal(spec.Stdin, &req); err != nil {
					t.Fatalf("decode new_window: %v", err)
				}
				seenLayouts = append(seenLayouts, req.Layout)
				return rex.CommandResult{Stdout: []byte(`{"window_id":"window:2","block_ids":["block:w1","block:w2"],"revision":4}`)}, nil
			default:
				return rex.CommandResult{Stdout: []byte(`{}`)}, nil
			}
		},
	}

	host := &Rex{
		Anchor: "block:anchor",
		Client: rex.NewClient(rex.WithCommandRunner(runner)),
		placed: map[string]RexPlaced{},
	}
	ctx := context.Background()

	if _, err := host.Float(ctx, []string{"polly", "pane", "/tmp/s", "tok"}, "polly context", [4]float64{0.5, 0.5, 0.4, 0.4}, false); err != nil {
		t.Fatalf("Float: %v", err)
	}
	if _, err := host.Dock(ctx, []string{"polly", "pane", "/tmp/s", "tok"}, "polly context", "", 0.3); err != nil {
		t.Fatalf("Dock: %v", err)
	}
	if _, err := host.Tile(ctx, "polly agents", [][]string{{"polly", "pane", "/tmp/s", "t1"}, {"polly", "pane", "/tmp/s", "t2"}}); err != nil {
		t.Fatalf("Tile: %v", err)
	}
	if _, err := host.Grow(ctx, "block:w1", true, []string{"polly", "pane", "/tmp/s", "t3"}); err != nil {
		t.Fatalf("Grow: %v", err)
	}

	if len(seenLayouts) != 4 {
		t.Fatalf("captured %d layouts, want 4", len(seenLayouts))
	}
	names := []string{"Float", "Dock", "Tile", "Grow"}
	for i, layout := range seenLayouts {
		assertImmediateExitLayout(t, names[i], layout)
	}
}

func TestRexFloatFocusFlag(t *testing.T) {
	var seenFocus []bool
	var rawBodies []string
	runner := &recordingRexRunner{
		run: func(_ context.Context, spec rex.CommandSpec) (rex.CommandResult, error) {
			method := spec.Args[len(spec.Args)-2]
			switch method {
			case "session.view":
				return rex.CommandResult{Stdout: []byte(`{
					"revision": 1,
					"session_id": "session:1",
					"windows": [{
						"window_id": "window:1",
						"layers": [{
							"layer_id": "layer:1",
							"kind": "tiled",
							"layout": {"rect": [0, 0, 1, 1], "block_id": "block:anchor"},
							"blocks": [{"block_id": "block:anchor"}]
						}]
					}]
				}`)}, nil
			case "session.new_layer":
				rawBodies = append(rawBodies, string(spec.Stdin))
				var req rex.NewLayerRequest
				if err := json.Unmarshal(spec.Stdin, &req); err != nil {
					t.Fatalf("decode new_layer: %v", err)
				}
				seenFocus = append(seenFocus, req.Focus)
				return rex.CommandResult{Stdout: []byte(`{"layer_id":"layer:2","block_ids":["block:float"],"revision":2}`)}, nil
			default:
				return rex.CommandResult{Stdout: []byte(`{}`)}, nil
			}
		},
	}
	host := &Rex{
		Anchor: "block:anchor",
		Client: rex.NewClient(rex.WithCommandRunner(runner)),
		placed: map[string]RexPlaced{},
	}
	ctx := context.Background()
	if _, err := host.Float(ctx, []string{"polly", "pane", "/tmp/s", "t1"}, "polly todo", [4]float64{0.6, 0.1, 0.35, 0.3}, false); err != nil {
		t.Fatalf("Float(focus=false): %v", err)
	}
	if _, err := host.Float(ctx, []string{"polly", "pane", "/tmp/s", "t2"}, "polly setup", [4]float64{0.1, 0.2, 0.8, 0.5}, true); err != nil {
		t.Fatalf("Float(focus=true): %v", err)
	}
	if len(seenFocus) != 2 || seenFocus[0] || !seenFocus[1] {
		t.Fatalf("seen Focus = %v, want [false true]", seenFocus)
	}
	if raw := rawBodies[0]; jsonContainsKey(t, raw, "focus") {
		t.Fatalf("Float(focus=false) serialized focus field: %s", raw)
	}
	if raw := rawBodies[1]; !jsonContainsKey(t, raw, "focus") {
		t.Fatalf("Float(focus=true) omitted focus field: %s", raw)
	}
}

func jsonContainsKey(t *testing.T, body, key string) bool {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("unmarshal %q: %v", body, err)
	}
	_, ok := m[key]
	return ok
}

func TestRexFocusSkipsSelectWindowInSameWindow(t *testing.T) {
	selectCalls := 0
	runner := &recordingRexRunner{
		run: func(_ context.Context, spec rex.CommandSpec) (rex.CommandResult, error) {
			method := spec.Args[len(spec.Args)-2]
			switch method {
			case "session.focus_block":
				return rex.CommandResult{Stdout: []byte(`{"revision":1}`)}, nil
			case "com.superlogical.terminal.size":
				return rex.CommandResult{Stdout: []byte(`{"rows":40,"cols":120,"owner":"client:app"}`)}, nil
			case "client.list":
				return rex.CommandResult{Stdout: []byte(`{"clients":[{"client_id":"client:app","kind":"app"}]}`)}, nil
			case "session.view":
				return rex.CommandResult{Stdout: []byte(`{
					"revision": 1,
					"session_id": "session:1",
					"windows": [
						{
							"window_id": "window:1",
							"layers": [
								{"layer_id": "layer:1", "kind": "tiled", "blocks": [{"block_id": "block:anchor"}]},
								{"layer_id": "layer:2", "kind": "floating", "blocks": [{"block_id": "block:dialog"}]}
							]
						},
						{
							"window_id": "window:2",
							"layers": [
								{"layer_id": "layer:3", "kind": "tiled", "blocks": [{"block_id": "block:other"}]}
							]
						}
					]
				}`)}, nil
			case "client.perform":
				selectCalls++
				return rex.CommandResult{}, &rex.APIError{Method: "client.perform", Message: "Rex.app is not accepting actions. Turn on Remote Control."}
			default:
				return rex.CommandResult{Stdout: []byte(`{}`)}, nil
			}
		},
	}
	host := &Rex{
		Anchor: "block:anchor",
		Client: rex.NewClient(rex.WithCommandRunner(runner)),
		placed: map[string]RexPlaced{},
	}
	ctx := context.Background()

	// Focusing polly itself or a floating dialog in polly's own window must
	// not invoke SelectWindow (so Remote Control being off produces no warning).
	if err := host.Focus(ctx, "block:anchor"); err != nil {
		t.Fatalf("Focus(anchor) = %v, want nil", err)
	}
	if err := host.Focus(ctx, "block:dialog"); err != nil {
		t.Fatalf("Focus(dialog in same window) = %v, want nil", err)
	}
	if selectCalls != 0 {
		t.Fatalf("same-window Focus called SelectWindow %d times, want 0", selectCalls)
	}

	// Focusing a block in another window still calls SelectWindow and reports
	// BehindError when Remote Control is disabled.
	err := host.Focus(ctx, "block:other")
	if !IsBehind(err) || selectCalls != 1 {
		t.Fatalf("cross-window Focus = %v (selectCalls=%d), want BehindError after 1 call", err, selectCalls)
	}
}

// Focus leaves the app's tab alone for polly's own block. Coming back from
// another tab, as from the wall to answer an approval, must select polly's
// tab again: Front does, and says so when the app refuses.
func TestRexFrontSelectsPollysTabFromAnotherTab(t *testing.T) {
	var focused, selected []string
	refuse := false
	runner := &recordingRexRunner{
		run: func(_ context.Context, spec rex.CommandSpec) (rex.CommandResult, error) {
			method, body := spec.Args[len(spec.Args)-2], string(spec.Stdin)
			switch method {
			case "session.focus_block":
				focused = append(focused, body)
				return rex.CommandResult{Stdout: []byte(`{"revision":1}`)}, nil
			case "com.superlogical.terminal.size":
				return rex.CommandResult{Stdout: []byte(`{"rows":40,"cols":120,"owner":"client:app"}`)}, nil
			case "client.list":
				return rex.CommandResult{Stdout: []byte(`{"clients":[{"client_id":"client:app","kind":"app"}]}`)}, nil
			case "session.view":
				return rex.CommandResult{Stdout: []byte(`{
					"revision": 1,
					"session_id": "session:1",
					"windows": [
						{"window_id": "window:1", "layers": [{"layer_id": "layer:1", "kind": "tiled", "blocks": [{"block_id": "block:anchor"}]}]},
						{"window_id": "window:wall", "layers": [{"layer_id": "layer:2", "kind": "tiled", "blocks": [{"block_id": "block:agent"}]}]}
					]
				}`)}, nil
			case "client.perform":
				selected = append(selected, body)
				if refuse {
					return rex.CommandResult{}, &rex.APIError{Method: "client.perform", Message: "Rex.app is not accepting actions. Turn on Remote Control."}
				}
				return rex.CommandResult{Stdout: []byte(`{}`)}, nil
			default:
				return rex.CommandResult{Stdout: []byte(`{}`)}, nil
			}
		},
	}
	host := &Rex{
		Anchor: "block:anchor",
		Client: rex.NewClient(rex.WithCommandRunner(runner)),
		placed: map[string]RexPlaced{},
	}
	var _ Fronter = host
	ctx := context.Background()

	if err := host.Front(ctx); err != nil {
		t.Fatalf("Front = %v, want nil", err)
	}
	if len(focused) != 1 || !strings.Contains(focused[0], "block:anchor") {
		t.Fatalf("Front focused %v, want polly's own block", focused)
	}
	if len(selected) != 1 || !strings.Contains(selected[0], "window:1") || strings.Contains(selected[0], "window:wall") {
		t.Fatalf("Front selected %v, want polly's tab window:1", selected)
	}

	refuse = true
	if err := host.Front(ctx); !IsBehind(err) {
		t.Fatalf("Front with Remote Control off = %v, want BehindError", err)
	}
}
