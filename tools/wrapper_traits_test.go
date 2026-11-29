package tools

import (
	"context"
	"testing"

	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

type customWrapperTool struct {
	Tool
}

func (w *customWrapperTool) Unwrap() Tool { return w.Tool }

type recallFuncTool struct {
	*Func
	stub string
}

func (r *recallFuncTool) RecallStub() string { return r.stub }

type overrideReadOnlyWrapper struct {
	Tool
	readOnly bool
}

func (w *overrideReadOnlyWrapper) Unwrap() Tool    { return w.Tool }
func (w *overrideReadOnlyWrapper) ReadsOnly() bool { return w.readOnly }

type overrideRecallWrapper struct {
	Tool
	stub string
}

func (w *overrideRecallWrapper) Unwrap() Tool       { return w.Tool }
func (w *overrideRecallWrapper) RecallStub() string { return w.stub }

type cyclicWrapperTool struct {
	Tool
	next Tool
}

func (w *cyclicWrapperTool) Unwrap() Tool { return w.next }

func TestToolWrapperPreservesOptionalTraits(t *testing.T) {
	inner := &recallFuncTool{
		Func: &Func{
			Name:        "parent_read",
			Coordinator: true,
			LongRunning: true,
			Exclusive:   true,
			ReadOnly:    true,
			ParentOnly:  true,
		},
		stub: "call parent_read again",
	}

	wrapped := &customWrapperTool{Tool: inner}
	nested := &customWrapperTool{Tool: wrapped}
	namespaced := &NamespacedTool{Tool: wrapped, namespacedName: "ns__parent_read"}

	for _, tool := range []Tool{inner, wrapped, nested, namespaced} {
		if !ReadsOnly(tool) {
			t.Fatalf("%T lost ReadsOnly", tool)
		}
		if stub, ok := RecallStub(tool); !ok || stub != inner.stub {
			t.Fatalf("%T RecallStub() = (%q, %v), want (%q, true)", tool, stub, ok, inner.stub)
		}
		if !ParentOnly(tool) {
			t.Fatalf("%T lost ParentOnly", tool)
		}
		if !Untimed(tool) {
			t.Fatalf("%T lost Untimed", tool)
		}
		if !ExclusiveBatch(tool) {
			t.Fatalf("%T lost ExclusiveBatch", tool)
		}
		if !Coordinates(tool) {
			t.Fatalf("%T lost Coordinates", tool)
		}
	}

	// Explicit overrides on an outer wrapper take precedence over the inner tool.
	if ReadsOnly(&overrideReadOnlyWrapper{Tool: inner, readOnly: false}) {
		t.Fatal("explicit ReadsOnly()=false override was ignored")
	}
	if stub, ok := RecallStub(&overrideRecallWrapper{Tool: inner, stub: ""}); ok || stub != "" {
		t.Fatalf("explicit empty RecallStub override returned (%q, %v)", stub, ok)
	}

	// SandboxDetails sees through arbitrary ToolWrapper chains.
	cfg := sandbox.Config{DenyWrite: true, DenyPaths: []string{"/secret"}}
	bash := newBashTool("").withSandboxConfig(&mockSandbox{}, cfg)
	wrappedBash := &customWrapperTool{Tool: &NamespacedTool{Tool: bash, namespacedName: "ns__bash"}}
	details := SandboxDetails(wrappedBash)
	if !details.Capable || !details.Active || details.Config == nil || !details.Config.DenyWrite {
		t.Fatalf("SandboxDetails(wrappedBash) = %+v, want capable active with DenyWrite", details)
	}
	if capable, active := SandboxState(wrappedBash); !capable || !active {
		t.Fatalf("SandboxState(wrappedBash) = (%v, %v), want (true, true)", capable, active)
	}

	// planningReader implements ToolWrapper and preserves inner traits.
	r := NewToolRegistry(nil)
	defer r.Close()
	r.Register(NewReadFileTool(r))
	readers := r.PlanningReaders()
	if len(readers) != 1 {
		t.Fatalf("PlanningReaders() len = %d, want 1", len(readers))
	}
	if !ReadsOnly(readers[0]) {
		t.Fatal("planningReader lost ReadsOnly")
	}
	if _, ok := unwrapTool(readers[0]).(*readFileTool); !ok {
		t.Fatalf("unwrapTool(planningReader) = %T, want *readFileTool", unwrapTool(readers[0]))
	}

	// Cyclic wrappers terminate cleanly without looping forever.
	a := &cyclicWrapperTool{Tool: &Func{Name: "cycle"}}
	b := &cyclicWrapperTool{Tool: &Func{Name: "cycle"}, next: a}
	a.next = b
	if ReadsOnly(a) || ParentOnly(a) || Untimed(a) || ExclusiveBatch(a) || Coordinates(a) {
		t.Fatal("cyclic wrapper unexpectedly reported a trait")
	}
	if _, ok := RecallStub(a); ok {
		t.Fatal("cyclic wrapper unexpectedly reported RecallStub")
	}
	if details := SandboxDetails(a); details.Capable || details.Active {
		t.Fatalf("cyclic wrapper SandboxDetails = %+v, want zero", details)
	}

	// ExecuteTool honors Untimed through custom wrappers.
	untimedWrapped := &customWrapperTool{Tool: &Func{
		Name:        "untimed_wrapped",
		LongRunning: true,
		Run: func(ctx context.Context, _ Args) (string, error) {
			if _, hasDeadline := ctx.Deadline(); hasDeadline {
				t.Error("wrapped untimed tool received a per-tool deadline")
			}
			return "ok", nil
		},
	}}
	r.Register(untimedWrapped)
	if _, err := r.ExecuteTool(context.Background(), untimedWrapped, nil, 1); err != nil {
		t.Fatalf("ExecuteTool(untimedWrapped) error = %v", err)
	}
}
