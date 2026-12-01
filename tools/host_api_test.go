package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDeriveAllowExactAllowNoneExcludeBuiltinsAndOwnTools(t *testing.T) {
	parent := NewToolRegistry([]Tool{
		&Func{Name: "alpha", Run: func(context.Context, Args) (string, error) { return "a", nil }},
		&Func{Name: "beta", Run: func(context.Context, Args) (string, error) { return "b", nil }},
		&Func{Name: "gamma", Run: func(context.Context, Args) (string, error) { return "g", nil }},
	}, WithNativeTools())
	defer parent.Close()

	// Default Derive inherits parent built-ins (view_image).
	withBuiltin := parent.Derive(AllowExact("alpha"))
	defer withBuiltin.Close()
	if got := toolNames(withBuiltin.All()); !slices.Equal(got, []string{"alpha", "view_image"}) {
		t.Fatalf("Derive(AllowExact) = %v, want [alpha view_image]", got)
	}

	// ExcludeBuiltins drops parent built-ins from the derived view.
	exact := parent.Derive(AllowExact("alpha", "gamma"), DenyTools("gamma"), ExcludeBuiltins())
	defer exact.Close()
	if got := toolNames(exact.All()); !slices.Equal(got, []string{"alpha"}) {
		t.Fatalf("Derive(AllowExact+Deny+ExcludeBuiltins) = %v, want [alpha]", got)
	}

	// AllowExact with wildcard characters does literal matching, not globbing.
	literalStar := parent.Derive(AllowExact("*"), ExcludeBuiltins())
	defer literalStar.Close()
	if got := toolNames(literalStar.All()); len(got) != 0 {
		t.Fatalf("AllowExact(*) matched %v, want none", got)
	}

	// AllowNone hides all inherited parent tools while still permitting private
	// tools marked always-allowed (as Agent installs recall built-ins).
	none := parent.Derive(AllowNone(), ExcludeBuiltins())
	defer none.Close()
	if got := toolNames(none.All()); len(got) != 0 {
		t.Fatalf("Derive(AllowNone, ExcludeBuiltins) = %v, want none", got)
	}
	none.Register(&Func{Name: "private_recall", Run: func(context.Context, Args) (string, error) { return "ok", nil }})
	none.MarkAlwaysAllowed("private_recall")
	if got := toolNames(none.All()); !slices.Equal(got, []string{"private_recall"}) {
		t.Fatalf("AllowNone with private always-allowed = %v, want [private_recall]", got)
	}

	// OwnTools returns only tools registered directly on the derived registry.
	derived := parent.Derive()
	defer derived.Close()
	if got := toolNames(derived.OwnTools()); len(got) != 0 {
		t.Fatalf("fresh derived OwnTools = %v, want empty", got)
	}
	derived.Register(&Func{Name: "private_tool", Run: func(context.Context, Args) (string, error) { return "p", nil }})
	if got := toolNames(derived.OwnTools()); !slices.Equal(got, []string{"private_tool"}) {
		t.Fatalf("derived OwnTools = %v, want [private_tool]", got)
	}
}

func TestWithNativeToolsOptIn(t *testing.T) {
	reg := NewToolRegistry(nil, WithNativeToolsOptIn(), WithUnsafeNoSandbox())
	defer reg.Close()

	if got := toolNames(reg.All()); len(got) != 0 {
		t.Fatalf("WithNativeToolsOptIn auto-registered %v, want none", got)
	}
	if !reg.HasNativeTool("view_image") || !reg.HasNativeTool("read_file") || !reg.HasNativeTool("bash") {
		t.Fatal("WithNativeToolsOptIn missing expected native constructors")
	}
	if _, err := reg.LoadToolAuto("view_image"); err != nil {
		t.Fatalf("LoadToolAuto(view_image): %v", err)
	}
	if got := toolNames(reg.All()); !slices.Equal(got, []string{"view_image"}) {
		t.Fatalf("after opt-in load: %v, want [view_image]", got)
	}
}

func TestLoadToolAutoCheckedStagesAndRollsBack(t *testing.T) {
	reg := NewToolRegistry(nil, WithNativeToolsOptIn(), WithUnsafeNoSandbox())
	defer reg.Close()

	// Rejected native load leaves registry untouched.
	rejectErr := errors.New("budget exceeded")
	if _, err := reg.LoadToolAutoChecked(context.Background(), "read_file", func(preview *ToolRegistry) error {
		if _, ok := preview.Get("read_file"); !ok {
			t.Fatal("preview missing staged read_file")
		}
		if _, ok := reg.Get("read_file"); ok {
			t.Fatal("live registry mutated before check returned")
		}
		return rejectErr
	}); !errors.Is(err, rejectErr) {
		t.Fatalf("rejected native load err = %v, want %v", err, rejectErr)
	}
	if _, ok := reg.Get("read_file"); ok {
		t.Fatal("rejected native tool leaked into live registry")
	}

	// Accepted native load commits cleanly.
	if _, err := reg.LoadToolAutoChecked(context.Background(), "read_file", func(preview *ToolRegistry) error {
		if _, ok := preview.Get("read_file"); !ok {
			return errors.New("missing in preview")
		}
		return nil
	}); err != nil {
		t.Fatalf("accepted native load: %v", err)
	}
	if _, ok := reg.Get("read_file"); !ok {
		t.Fatal("accepted native tool missing from live registry")
	}

	// Multi-server "#servername" spec routes through MCP loader in LoadToolAuto
	// instead of stat'ing the raw spec with "#servername" attached.
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "servers.json")
	if err := os.WriteFile(cfgPath, []byte(`{"mcpServers":{"only":{"command":"false"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := reg.LoadToolAuto(cfgPath + "#missing")
	if err == nil || strings.Contains(err.Error(), "file not found") {
		t.Fatalf("LoadToolAuto(#missing) err = %v, want MCP server lookup error (not file not found)", err)
	}
}
