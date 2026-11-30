package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

func TestReadPolicyCacheInvalidatesOnLayerAndBaseChanges(t *testing.T) {
	root := realTempDir(t)
	secretDir := filepath.Join(root, "secret")
	extraDir := realTempDir(t)
	extraMaskedDir := filepath.Join(extraDir, "masked")
	for _, d := range []string{secretDir, extraMaskedDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	secretFile := writeTestFile(t, secretDir, "note.txt", "classified\n")
	extraFile := writeTestFile(t, extraMaskedDir, "extra.txt", "external\n")

	registry := stubSandboxRegistry(t, sandbox.Config{
		WritablePaths: []string{root},
		DenyPaths:     []string{secretDir},
	})
	defer registry.Close()
	derived := registry.Derive()
	defer derived.Close()

	parentRead := NewReadFileTool(registry)
	derivedRead := NewReadFileTool(derived)

	// 1. Warm caches on both parent and derived: secret is denied.
	for _, tool := range []Tool{parentRead, derivedRead} {
		if _, err := tool.Execute(context.Background(), map[string]any{"path": secretFile}); err == nil {
			t.Fatalf("expected initial denial for %s", secretFile)
		}
	}

	// 2. Grant read access to secretDir via SetSandboxLayer -> cache must invalidate immediately.
	if _, err := registry.SetSandboxLayer("grant-secret", &SandboxLayer{
		Config: sandbox.Config{ReadPaths: []string{secretDir}},
	}); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []Tool{parentRead, derivedRead} {
		out, err := tool.Execute(context.Background(), map[string]any{"path": secretFile})
		if err != nil || !strings.Contains(out, "classified") {
			t.Fatalf("expected layer grant to allow read immediately: out=%q err=%v", out, err)
		}
	}

	// 3. Revoke layer -> must fail closed immediately (no stale allow).
	if _, err := registry.SetSandboxLayer("grant-secret", nil); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []Tool{parentRead, derivedRead} {
		if _, err := tool.Execute(context.Background(), map[string]any{"path": secretFile}); err == nil {
			t.Fatal("stale cached policy allowed read after layer removal")
		}
	}

	// 4. AppendBaseReadPaths grants extraDir; a deeper DenyPaths layer narrows it immediately.
	if _, err := registry.AppendBaseReadPaths(extraDir); err != nil {
		t.Fatal(err)
	}
	if _, err := derivedRead.Execute(context.Background(), map[string]any{"path": extraFile}); err != nil {
		t.Fatalf("expected appended base read path to allow read: %v", err)
	}
	if _, err := registry.SetSandboxLayer("mask-extra", &SandboxLayer{
		Config: sandbox.Config{DenyPaths: []string{extraMaskedDir}},
	}); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []Tool{parentRead, derivedRead} {
		if _, err := tool.Execute(context.Background(), map[string]any{"path": extraFile}); err == nil {
			t.Fatal("stale cached policy allowed read after narrowing DenyPaths layer")
		}
	}
}

func TestReadPolicyCacheFailsClosedWhenFrozenGrantReplacedAfterWarmup(t *testing.T) {
	skipIfWindows(t)
	base := realTempDir(t)
	grant := filepath.Join(base, "grant")
	elsewhere := filepath.Join(base, "elsewhere")
	for _, d := range []string{grant, elsewhere} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	file := writeTestFile(t, grant, "ok.txt", "before swap\n")
	writeTestFile(t, elsewhere, "ok.txt", "after swap\n")

	registry := stubSandboxRegistry(t, sandbox.Config{WritablePaths: []string{grant}})
	defer registry.Close()
	readTool := NewReadFileTool(registry)

	// Warm the cached compiled ReadPolicy.
	if out, err := readTool.Execute(context.Background(), map[string]any{"path": file}); err != nil || !strings.Contains(out, "before swap") {
		t.Fatalf("warm read = %q, %v", out, err)
	}

	// Replace the frozen grant directory with a symlink to elsewhere.
	if err := os.RemoveAll(grant); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, grant); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	// Cached ReadPolicy.Allowed must still fail closed on the replaced authority path.
	if _, err := readTool.Execute(context.Background(), map[string]any{"path": file}); err == nil || !strings.Contains(err.Error(), "sandbox authority path") {
		t.Fatalf("read after grant symlink swap = %v, want sandbox authority path error", err)
	}
}

func TestPolicyCachesConcurrentWithLayerUpdates(t *testing.T) {
	root := realTempDir(t)
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	okFile := writeTestFile(t, root, "ok.txt", "hello\n")
	registry := stubSandboxRegistry(t, sandbox.Config{WritablePaths: []string{root}})
	defer registry.Close()
	derived := registry.Derive()
	defer derived.Close()

	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				if _, err := derived.SandboxContext(); err != nil {
					t.Errorf("SandboxContext: %v", err)
					return
				}
				if err := checkReadPolicy(derived, okFile); err != nil {
					t.Errorf("checkReadPolicy: %v", err)
					return
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 20 {
			var layer *SandboxLayer
			if i%2 == 0 {
				layer = &SandboxLayer{Config: sandbox.Config{DenyPaths: []string{sub}}}
			}
			if _, err := registry.SetSandboxLayer("toggle", layer); err != nil {
				t.Errorf("SetSandboxLayer(%d): %v", i, err)
				return
			}
		}
	}()
	wg.Wait()
}

func TestCapPageTextValidAndInvalidUTF8(t *testing.T) {
	ctx := WithPageBytes(context.Background(), 32)
	valid := "hello, 世界"
	if got := CapPageText(ctx, valid); got != valid {
		t.Fatalf("CapPageText(valid) = %q, want %q", got, valid)
	}
	invalid := "ab\xff\xfecd"
	if got := CapPageText(ctx, invalid); got != "ab?cd" {
		t.Fatalf("CapPageText(invalid) = %q, want %q", got, "ab?cd")
	}
	// Truncating mid-rune backs up to the rune boundary without introducing '?'.
	ctxSmall := WithPageBytes(context.Background(), 8)
	if got := CapPageText(ctxSmall, "hello, 世界"); got != "hello, " {
		t.Fatalf("CapPageText(mid-rune) = %q, want %q", got, "hello, ")
	}
}

func TestPageLinesPooledReaderNoCrossCallContamination(t *testing.T) {
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for iter := range 30 {
				var content strings.Builder
				for line := 1; line <= 25; line++ {
					fmt.Fprintf(&content, "worker-%d-iter-%d-line-%d\n", id, iter, line)
				}
				got, err := PageLines(context.Background(), strings.NewReader(content.String()), "file", 1, 100, "")
				if err != nil {
					t.Errorf("PageLines: %v", err)
					return
				}
				wantPrefix := fmt.Sprintf("1: worker-%d-iter-%d-line-1\n", id, iter)
				wantSuffix := fmt.Sprintf("25: worker-%d-iter-%d-line-25\n", id, iter)
				if !strings.HasPrefix(got, wantPrefix) || !strings.HasSuffix(got, wantSuffix) {
					t.Errorf("worker %d iter %d got unexpected page:\n%s", id, iter, got)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestNativeToolSchemasAreCachedSingletons(t *testing.T) {
	reg := NewToolRegistry(nil, WithNativeTools(), WithUnsafeNoSandbox())
	defer reg.Close()

	constantTools := []Tool{
		NewReadFileTool(reg),
		NewWriteFileTool(reg),
		NewEditFileTool(reg),
		NewListDirTool(reg),
		NewViewImageTool(reg),
		NewSkillActivateTool(nil, reg),
		NewSkillReadFileTool(nil, reg),
	}
	for _, tool := range constantTools {
		s1 := tool.GetSchema()
		s2 := tool.GetSchema()
		if s1 == nil || s1 != s2 {
			t.Fatalf("%s GetSchema() did not return cached singleton pointer", tool.GetName())
		}
	}

	// Bash switches between cached schemas as sibling file tools appear/disappear.
	if _, err := reg.LoadToolAuto("bash"); err != nil {
		t.Fatal(err)
	}
	bashTool, _ := reg.Get("bash")
	b1 := bashTool.GetSchema()
	b2 := bashTool.GetSchema()
	if b1 != b2 {
		t.Fatal("bash GetSchema() did not return cached pointer for unchanged sibling set")
	}
	if _, err := reg.LoadToolAuto("read_file"); err != nil {
		t.Fatal(err)
	}
	b3 := bashTool.GetSchema()
	b4 := bashTool.GetSchema()
	if b3 == b1 {
		t.Fatal("bash GetSchema() returned stale pointer after read_file was loaded")
	}
	if b3 != b4 {
		t.Fatal("bash GetSchema() did not cache new sibling-set schema")
	}
	if !strings.Contains(b3.Description(), "read_file instead of") {
		t.Fatalf("bash schema missing steering: %q", b3.Description())
	}

	// Rex tools return distinct cached singletons for unsandboxed vs sandboxed.
	for _, name := range RexToolNames {
		plain := rexToolForSchemaTest(t, name, false)
		if p1, p2 := plain.GetSchema(), plain.GetSchema(); p1 == nil || p1 != p2 {
			t.Fatalf("%s unsandboxed GetSchema() not cached", name)
		}
		sb := rexToolForSchemaTest(t, name, true)
		if s1, s2 := sb.GetSchema(), sb.GetSchema(); s1 == nil || s1 != s2 {
			t.Fatalf("%s sandboxed GetSchema() not cached", name)
		}
		if plain.GetSchema() == sb.GetSchema() {
			t.Fatalf("%s unsandboxed and sandboxed shared same schema pointer", name)
		}
		if !strings.Contains(sb.GetSchema().Description(), "[sandboxed;") {
			t.Fatalf("%s sandboxed schema missing annotation: %q", name, sb.GetSchema().Description())
		}
	}
}

func rexToolForSchemaTest(t *testing.T, name string, sandboxed bool) Tool {
	t.Helper()
	base := rexToolBase{name: name}
	if sandboxed {
		base.sandbox = &mockSandbox{}
	}
	switch name {
	case "rex_inspect":
		return &rexInspectTool{rexToolBase: base}
	case "rex_layout":
		return &rexLayoutTool{rexToolBase: base}
	case "rex_terminal":
		return &rexTerminalTool{rexToolBase: base}
	case "rex_lua":
		return &rexLuaTool{rexToolBase: base}
	case "rex_api":
		return &rexAPITool{rexToolBase: base}
	case "rex_client":
		return &rexClientTool{rexToolBase: base}
	default:
		t.Fatalf("unknown rex tool %q", name)
		return nil
	}
}

func benchmarkBoundRegistry(b *testing.B, denyCount int) (*ToolRegistry, string) {
	b.Helper()
	root, err := filepath.EvalSymlinks(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	var denyPaths []string
	for i := range denyCount {
		denyPaths = append(denyPaths, filepath.Join(root, fmt.Sprintf("sibling-%02d", i)))
	}
	src := NewToolRegistry(nil, WithNativeTools(), WithSandboxFactory(mockSandboxFactory(&mockSandbox{}), sandbox.Config{
		WritablePaths: []string{root},
		DenyPaths:     denyPaths,
	}))
	b.Cleanup(func() { _ = src.Close() })
	ec, err := src.ExecutionPolicy(root, ExecutionGrant{})
	if err != nil {
		b.Fatal(err)
	}
	bound, _, err := src.BindExecutionContext(ec, nil)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = bound.Close() })
	return bound, root
}

func BenchmarkSandboxContextBound(b *testing.B) {
	reg, _ := benchmarkBoundRegistry(b, 32)
	if _, err := reg.SandboxContext(); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := reg.SandboxContext(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSandboxContextMutable(b *testing.B) {
	root, err := filepath.EvalSymlinks(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	reg := NewToolRegistry(nil, WithNativeTools(), WithSandboxFactory(mockSandboxFactory(&mockSandbox{}), sandbox.Config{
		WritablePaths: []string{root},
	}))
	b.Cleanup(func() { _ = reg.Close() })
	if _, err := reg.SandboxContext(); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := reg.SandboxContext(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCheckReadPolicyCached(b *testing.B) {
	reg, root := benchmarkBoundRegistry(b, 32)
	file := filepath.Join(root, "sample.txt")
	if err := os.WriteFile(file, []byte("hello\n"), 0o600); err != nil {
		b.Fatal(err)
	}
	if err := checkReadPolicy(reg, file); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := checkReadPolicy(reg, file); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkReadFile2K(b *testing.B) {
	reg, root := benchmarkBoundRegistry(b, 32)
	content := strings.Repeat("const value = \"sample line content for read_file bench\";\n", 36)
	file := filepath.Join(root, "sample.txt")
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		b.Fatal(err)
	}
	tool := NewReadFileTool(reg)
	args := map[string]any{"path": file}
	if _, err := tool.Execute(context.Background(), args); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := tool.Execute(context.Background(), args); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPageLines2K(b *testing.B) {
	content := strings.Repeat("const value = \"sample line content for pager bench\";\n", 40)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := PageLines(ctx, strings.NewReader(content), "file", 1, PageDefaultLines, ""); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCapPageTextValidUTF8(b *testing.B) {
	content := strings.Repeat("valid utf-8 line with unicode 世界\n", 100)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if got := CapPageText(ctx, content); len(got) == 0 {
			b.Fatal("empty")
		}
	}
}

func BenchmarkNativeToolGetSchema(b *testing.B) {
	reg := NewToolRegistry(nil, WithNativeTools(), WithUnsafeNoSandbox())
	b.Cleanup(func() { _ = reg.Close() })
	for _, name := range []string{"bash", "read_file", "write_file", "edit_file", "list_dir"} {
		if _, err := reg.LoadToolAuto(name); err != nil {
			b.Fatal(err)
		}
	}
	all := reg.All()
	var sink *schema.ToolSchema
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		for _, tool := range all {
			sink = tool.GetSchema()
		}
	}
	if sink == nil {
		b.Fatal("nil schema")
	}
}
