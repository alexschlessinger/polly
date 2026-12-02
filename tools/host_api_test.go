package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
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

func TestWithNativeToolsOptInPreservedByBindExecutionContext(t *testing.T) {
	root := t.TempDir()
	source := NewToolRegistry(nil, WithNativeToolsOptIn(), WithUnsafeNoSandbox())
	defer source.Close()

	ec, err := source.ExecutionPolicy(root, ExecutionGrant{ReadOnly: true})
	if err != nil {
		t.Fatalf("ExecutionPolicy: %v", err)
	}

	// Unselected source with zero loaded tools must not gain view_image on bind.
	boundEmpty, _, err := source.BindExecutionContext(ec, nil)
	if err != nil {
		t.Fatalf("BindExecutionContext(nil): %v", err)
	}
	defer boundEmpty.Close()
	if got := toolNames(boundEmpty.All()); len(got) != 0 {
		t.Fatalf("bound opt-in registry with no tools = %v, want none", got)
	}

	// Explicitly loaded view_image is rebound when selected and excluded when not.
	if _, err := source.LoadToolAuto("read_file"); err != nil {
		t.Fatalf("LoadToolAuto(read_file): %v", err)
	}
	if _, err := source.LoadToolAuto("view_image"); err != nil {
		t.Fatalf("LoadToolAuto(view_image): %v", err)
	}
	boundNone, _, err := source.BindExecutionContext(ec, []string{})
	if err != nil {
		t.Fatalf("BindExecutionContext([]): %v", err)
	}
	defer boundNone.Close()
	if got := toolNames(boundNone.All()); len(got) != 0 {
		t.Fatalf("bound opt-in registry with empty selection = %v, want none", got)
	}
	boundExcluded, _, err := source.BindExecutionContext(ec, []string{"read_file"})
	if err != nil {
		t.Fatalf("BindExecutionContext([read_file]): %v", err)
	}
	defer boundExcluded.Close()
	if got := toolNames(boundExcluded.All()); !slices.Equal(got, []string{"read_file"}) {
		t.Fatalf("bound opt-in registry selecting read_file = %v, want [read_file]", got)
	}
	boundIncluded, _, err := source.BindExecutionContext(ec, []string{"view_image"})
	if err != nil {
		t.Fatalf("BindExecutionContext([view_image]): %v", err)
	}
	defer boundIncluded.Close()
	if got := toolNames(boundIncluded.All()); !slices.Equal(got, []string{"view_image"}) {
		t.Fatalf("bound opt-in registry selecting view_image = %v, want [view_image]", got)
	}
}

func TestLoadToolAutoCheckedPreviewMirrorsFilters(t *testing.T) {
	t.Run("derived AllowNone hides staged tool in preview", func(t *testing.T) {
		parent := NewToolRegistry(nil, WithNativeToolsOptIn(), WithUnsafeNoSandbox())
		defer parent.Close()
		derived := parent.Derive(AllowNone(), ExcludeBuiltins())
		defer derived.Close()

		var previewSawReadFile bool
		if _, err := derived.LoadToolAutoChecked(context.Background(), "read_file", func(preview *ToolRegistry) error {
			_, previewSawReadFile = preview.Get("read_file")
			return nil
		}); err != nil {
			t.Fatalf("LoadToolAutoChecked: %v", err)
		}
		_, liveSawReadFile := derived.Get("read_file")
		if previewSawReadFile != liveSawReadFile || previewSawReadFile {
			t.Fatalf("preview saw read_file=%v, live saw read_file=%v; want both false", previewSawReadFile, liveSawReadFile)
		}
	})

	t.Run("active skill allowlist filters staged tool in preview", func(t *testing.T) {
		reg := NewToolRegistry(nil, WithNativeToolsOptIn(), WithUnsafeNoSandbox())
		defer reg.Close()
		reg.stageSkillAllowance([]string{"list_*"}, nil)
		reg.CommitPendingChanges()

		var previewSawReadFile bool
		if _, err := reg.LoadToolAutoChecked(context.Background(), "read_file", func(preview *ToolRegistry) error {
			_, previewSawReadFile = preview.Get("read_file")
			return nil
		}); err != nil {
			t.Fatalf("LoadToolAutoChecked(read_file): %v", err)
		}
		_, liveSawReadFile := reg.Get("read_file")
		if previewSawReadFile != liveSawReadFile || previewSawReadFile {
			t.Fatalf("disallowed tool: preview=%v live=%v, want both false", previewSawReadFile, liveSawReadFile)
		}

		var previewSawListDir bool
		if _, err := reg.LoadToolAutoChecked(context.Background(), "list_dir", func(preview *ToolRegistry) error {
			_, previewSawListDir = preview.Get("list_dir")
			return nil
		}); err != nil {
			t.Fatalf("LoadToolAutoChecked(list_dir): %v", err)
		}
		_, liveSawListDir := reg.Get("list_dir")
		if previewSawListDir != liveSawListDir || !previewSawListDir {
			t.Fatalf("allowed tool: preview=%v live=%v, want both true", previewSawListDir, liveSawListDir)
		}
	})
}

func TestLoadToolAutoCheckedHonorsCancellation(t *testing.T) {
	reg := NewToolRegistry(nil, WithNativeToolsOptIn(), WithUnsafeNoSandbox())
	defer reg.Close()

	// Pre-canceled context aborts native load before calling check.
	preCanceled, cancelPre := context.WithCancel(context.Background())
	cancelPre()
	checkCalled := false
	if _, err := reg.LoadToolAutoChecked(preCanceled, "read_file", func(*ToolRegistry) error {
		checkCalled = true
		return nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled native load err = %v, want context.Canceled", err)
	}
	if checkCalled {
		t.Fatal("check was called despite pre-canceled context")
	}
	if _, ok := reg.Get("read_file"); ok {
		t.Fatal("pre-canceled native tool was installed")
	}

	// Canceling context during check prevents committing native load.
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := reg.LoadToolAutoChecked(ctx, "read_file", func(*ToolRegistry) error {
		cancel()
		return nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled-during-check native load err = %v, want context.Canceled", err)
	}
	if _, ok := reg.Get("read_file"); ok {
		t.Fatal("canceled native tool was committed")
	}

	// Canceling context during check prevents committing shell tool load.
	scriptPath := filepath.Join(t.TempDir(), "echo_tool.sh")
	script := "#!/bin/sh\nif [ \"$1\" = \"--schema\" ]; then echo '{\"title\":\"ping\",\"description\":\"ping\",\"type\":\"object\",\"properties\":{}}'; exit 0; fi\necho ok\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	shellCtx, cancelShell := context.WithCancel(context.Background())
	if _, err := reg.LoadToolAutoChecked(shellCtx, scriptPath, func(*ToolRegistry) error {
		cancelShell()
		return nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled-during-check shell load err = %v, want context.Canceled", err)
	}
	if _, ok := reg.Get("echo_tool__ping"); ok {
		t.Fatal("canceled shell tool was committed")
	}
}

func TestLoadToolAutoCheckedPreviewUpdatesBashSchema(t *testing.T) {
	reg := NewToolRegistry(nil, WithNativeToolsOptIn(), WithUnsafeNoSandbox())
	defer reg.Close()

	if _, err := reg.LoadToolAuto("bash"); err != nil {
		t.Fatalf("LoadToolAuto(bash): %v", err)
	}
	bashBefore, ok := reg.Get("bash")
	if !ok {
		t.Fatal("bash missing after load")
	}
	beforeDesc := bashBefore.GetSchema().Description()
	if strings.Contains(beforeDesc, "read_file") {
		t.Fatalf("bash schema unexpectedly mentioned read_file before load: %q", beforeDesc)
	}

	// Rejected load: preview bash schema reflects staged read_file, while live
	// registry's bash schema stays unchanged.
	rejectErr := errors.New("reject")
	var previewDesc string
	if _, err := reg.LoadToolAutoChecked(context.Background(), "read_file", func(preview *ToolRegistry) error {
		bt, ok := preview.Get("bash")
		if !ok {
			t.Fatal("preview missing bash")
		}
		previewDesc = bt.GetSchema().Description()
		return rejectErr
	}); !errors.Is(err, rejectErr) {
		t.Fatalf("rejected read_file err = %v, want %v", err, rejectErr)
	}
	if !strings.Contains(previewDesc, "read_file") {
		t.Fatalf("preview bash schema did not reflect staged read_file: %q", previewDesc)
	}
	if afterReject := reg.GetSchemas(); len(afterReject) != 1 || afterReject[0].Description() != beforeDesc {
		t.Fatalf("live bash schema mutated after rejected load: %q", afterReject[0].Description())
	}

	// Accepted load: preview bash schema matches post-commit live bash schema,
	// and preview.OwnTools() contains only the staged tool.
	var acceptedPreviewDesc string
	var previewOwnNames []string
	if _, err := reg.LoadToolAutoChecked(context.Background(), "read_file", func(preview *ToolRegistry) error {
		bt, ok := preview.Get("bash")
		if !ok {
			t.Fatal("preview missing bash")
		}
		acceptedPreviewDesc = bt.GetSchema().Description()
		previewOwnNames = toolNames(preview.OwnTools())
		return nil
	}); err != nil {
		t.Fatalf("accepted read_file load: %v", err)
	}
	if !slices.Equal(previewOwnNames, []string{"read_file"}) {
		t.Fatalf("preview.OwnTools() = %v, want [read_file]", previewOwnNames)
	}
	bashAfter, ok := reg.Get("bash")
	if !ok {
		t.Fatal("bash missing after read_file load")
	}
	if got := bashAfter.GetSchema().Description(); acceptedPreviewDesc != got {
		t.Fatalf("preview bash schema != live post-commit schema:\npreview: %q\nlive:    %q", acceptedPreviewDesc, got)
	}
}

func TestLoadToolAutoCheckedPreviewBashSchemaDerivedAndStandalone(t *testing.T) {
	t.Run("derived registry hiding read_file keeps bash schema free of read_file in preview and post-commit", func(t *testing.T) {
		parent := NewToolRegistry(nil, WithNativeToolsOptIn(), WithUnsafeNoSandbox())
		defer parent.Close()
		if _, err := parent.LoadToolAuto("bash"); err != nil {
			t.Fatalf("parent LoadToolAuto(bash): %v", err)
		}
		if _, err := parent.LoadToolAuto("read_file"); err != nil {
			t.Fatalf("parent LoadToolAuto(read_file): %v", err)
		}
		child := parent.Derive(DenyTools("read_file"))
		defer child.Close()

		var previewDesc string
		if _, err := child.LoadToolAutoChecked(context.Background(), "view_image", func(preview *ToolRegistry) error {
			bt, ok := preview.Get("bash")
			if !ok {
				t.Fatal("preview missing bash")
			}
			previewDesc = bt.GetSchema().Description()
			return nil
		}); err != nil {
			t.Fatalf("child LoadToolAutoChecked(view_image): %v", err)
		}
		if strings.Contains(previewDesc, "read_file") {
			t.Fatalf("preview bash schema unexpectedly mentioned hidden read_file: %q", previewDesc)
		}
		childBash, ok := child.Get("bash")
		if !ok {
			t.Fatal("child missing bash after commit")
		}
		if got := childBash.GetSchema().Description(); previewDesc != got {
			t.Fatalf("preview bash schema != live post-commit child schema:\npreview: %q\nlive:    %q", previewDesc, got)
		}
		parentBash, ok := parent.Get("bash")
		if !ok {
			t.Fatal("parent missing bash")
		}
		if !strings.Contains(parentBash.GetSchema().Description(), "read_file") {
			t.Fatalf("parent bash schema unexpectedly lost read_file: %q", parentBash.GetSchema().Description())
		}
	})

	t.Run("derived registry loading read_file updates child bash schema without mutating parent", func(t *testing.T) {
		parent := NewToolRegistry(nil, WithNativeToolsOptIn(), WithUnsafeNoSandbox())
		defer parent.Close()
		if _, err := parent.LoadToolAuto("bash"); err != nil {
			t.Fatalf("parent LoadToolAuto(bash): %v", err)
		}
		child := parent.Derive()
		defer child.Close()

		var previewDesc string
		if _, err := child.LoadToolAutoChecked(context.Background(), "read_file", func(preview *ToolRegistry) error {
			bt, ok := preview.Get("bash")
			if !ok {
				t.Fatal("preview missing bash")
			}
			previewDesc = bt.GetSchema().Description()
			return nil
		}); err != nil {
			t.Fatalf("child LoadToolAutoChecked(read_file): %v", err)
		}
		if !strings.Contains(previewDesc, "read_file") {
			t.Fatalf("preview bash schema did not reflect staged read_file: %q", previewDesc)
		}
		childBash, ok := child.Get("bash")
		if !ok {
			t.Fatal("child missing bash after commit")
		}
		if got := childBash.GetSchema().Description(); previewDesc != got {
			t.Fatalf("preview bash schema != live post-commit child schema:\npreview: %q\nlive:    %q", previewDesc, got)
		}
		parentBash, ok := parent.Get("bash")
		if !ok {
			t.Fatal("parent missing bash")
		}
		if strings.Contains(parentBash.GetSchema().Description(), "read_file") {
			t.Fatalf("parent bash schema unexpectedly gained child-only read_file: %q", parentBash.GetSchema().Description())
		}
	})

	t.Run("standalone NewUnsafeBashTool omits sibling steering in preview and post-commit", func(t *testing.T) {
		reg := NewToolRegistry([]Tool{NewUnsafeBashTool("")}, WithNativeToolsOptIn(), WithUnsafeNoSandbox())
		defer reg.Close()

		var previewDesc string
		if _, err := reg.LoadToolAutoChecked(context.Background(), "read_file", func(preview *ToolRegistry) error {
			bt, ok := preview.Get("bash")
			if !ok {
				t.Fatal("preview missing bash")
			}
			previewDesc = bt.GetSchema().Description()
			return nil
		}); err != nil {
			t.Fatalf("LoadToolAutoChecked(read_file): %v", err)
		}
		if strings.Contains(previewDesc, "read_file") {
			t.Fatalf("standalone bash preview unexpectedly gained read_file steering: %q", previewDesc)
		}
		liveBash, ok := reg.Get("bash")
		if !ok {
			t.Fatal("live registry missing bash")
		}
		if got := liveBash.GetSchema().Description(); previewDesc != got {
			t.Fatalf("standalone preview bash schema != live post-commit schema:\npreview: %q\nlive:    %q", previewDesc, got)
		}
	})
}

func TestLoadToolAutoCheckedFencesAgainstClose(t *testing.T) {
	t.Run("native tool does not survive Close during check", func(t *testing.T) {
		reg := NewToolRegistry(nil, WithNativeToolsOptIn(), WithUnsafeNoSandbox())
		defer reg.Close()

		_, err := reg.LoadToolAutoChecked(context.Background(), "read_file", func(*ToolRegistry) error {
			return reg.Close()
		})
		if err == nil || !strings.Contains(err.Error(), "closed") {
			t.Fatalf("native load across Close err = %v, want registry closed error", err)
		}
		if _, ok := reg.Get("read_file"); ok {
			t.Fatal("native tool committed into closed registry")
		}
	})

	t.Run("shell tool does not survive Close during check", func(t *testing.T) {
		reg := NewToolRegistry(nil, WithNativeToolsOptIn(), WithUnsafeNoSandbox())
		defer reg.Close()

		scriptPath := filepath.Join(t.TempDir(), "echo_tool.sh")
		script := "#!/bin/sh\nif [ \"$1\" = \"--schema\" ]; then echo '{\"title\":\"ping\",\"description\":\"ping\",\"type\":\"object\",\"properties\":{}}'; exit 0; fi\necho ok\n"
		if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}

		_, err := reg.LoadToolAutoChecked(context.Background(), scriptPath, func(*ToolRegistry) error {
			return reg.Close()
		})
		if err == nil || !strings.Contains(err.Error(), "closed") {
			t.Fatalf("shell load across Close err = %v, want registry closed error", err)
		}
		if _, ok := reg.Get("echo_tool__ping"); ok {
			t.Fatal("shell tool committed into closed registry")
		}
	})
}

func TestDerivedInheritedBashPreservesHandleIdentityAndDetectsReplacement(t *testing.T) {
	parent := NewToolRegistry(nil, WithNativeToolsOptIn(), WithUnsafeNoSandbox())
	defer parent.Close()
	if _, err := parent.LoadToolAuto("bash"); err != nil {
		t.Fatalf("parent LoadToolAuto(bash): %v", err)
	}
	parentBash, ok := parent.Get("bash")
	if !ok {
		t.Fatal("parent missing bash")
	}

	child := parent.Derive(AllowExact("bash"))
	defer child.Close()

	fromGet, ok := child.Get("bash")
	if !ok {
		t.Fatal("child missing bash")
	}
	fromGetIfAllowed, _, allowed := child.GetIfAllowed("bash")
	if !allowed {
		t.Fatal("child GetIfAllowed(bash) not allowed")
	}
	var fromAll Tool
	for _, tool := range child.All() {
		if tool.GetName() == "bash" {
			fromAll = tool
			break
		}
	}
	if fromAll == nil {
		t.Fatal("child All() missing bash")
	}
	if fromGet != fromGetIfAllowed || fromGet != fromAll {
		t.Fatalf("derived bash handle identity unstable: Get=%p GetIfAllowed=%p All=%p", fromGet, fromGetIfAllowed, fromAll)
	}
	if fromGet == parentBash {
		t.Fatal("derived bash handle unexpectedly aliases parent handle")
	}

	execRes, err := child.ExecuteTool(context.Background(), fromGet, map[string]any{"command": "echo ok"}, 5*time.Second)
	if err != nil {
		t.Fatalf("ExecuteTool(derived bash) failed: %v", err)
	}
	if !execRes.Invoked || strings.TrimSpace(execRes.Output.Text) != "ok" {
		t.Fatalf("ExecuteTool(derived bash) = invoked:%v output:%q, want invoked:true output:ok", execRes.Invoked, execRes.Output.Text)
	}

	// The unadapted parent handle must not pass the derived registry's checkHandle.
	if _, err := child.ExecuteTool(context.Background(), parentBash, map[string]any{"command": "echo nope"}, 5*time.Second); err == nil || !strings.Contains(err.Error(), "replaced") {
		t.Fatalf("ExecuteTool(parent bash on child) err = %v, want replaced error", err)
	}

	// Multi-level derivation keeps its own stable adapted handle.
	grandchild := child.Derive(AllowExact("bash"))
	defer grandchild.Close()
	grandBash, ok := grandchild.Get("bash")
	if !ok {
		t.Fatal("grandchild missing bash")
	}
	if grandBash == fromGet {
		t.Fatal("grandchild bash handle unexpectedly aliases child handle")
	}
	if execRes, err := grandchild.ExecuteTool(context.Background(), grandBash, map[string]any{"command": "echo grand"}, 5*time.Second); err != nil || strings.TrimSpace(execRes.Output.Text) != "grand" {
		t.Fatalf("ExecuteTool(grandchild bash) = %+v, %v", execRes, err)
	}

	// Replacing bash on the parent must invalidate the previously resolved derived handle.
	parent.Remove("bash")
	if _, err := parent.LoadToolAuto("bash"); err != nil {
		t.Fatalf("parent reload bash: %v", err)
	}
	if _, err := child.ExecuteTool(context.Background(), fromGet, map[string]any{"command": "echo stale"}, 5*time.Second); err == nil || !strings.Contains(err.Error(), "replaced") {
		t.Fatalf("ExecuteTool(stale derived bash after parent replacement) err = %v, want replaced error", err)
	}
	refreshed, ok := child.Get("bash")
	if !ok || refreshed == fromGet {
		t.Fatalf("child refreshed bash = %p (old=%p), want new handle", refreshed, fromGet)
	}
	if execRes, err := child.ExecuteTool(context.Background(), refreshed, map[string]any{"command": "echo fresh"}, 5*time.Second); err != nil || strings.TrimSpace(execRes.Output.Text) != "fresh" {
		t.Fatalf("ExecuteTool(refreshed derived bash) = %+v, %v", execRes, err)
	}
}
