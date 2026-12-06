package skills

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

func TestExpandPathRejectsNamedHomeExpansion(t *testing.T) {
	if _, err := ExpandPath("~otheruser/skills"); err == nil || !strings.Contains(err.Error(), "unsupported home-directory expansion") {
		t.Fatalf("ExpandPath() error = %v, want unsupported expansion error", err)
	}
}

func TestExpandPathExpandsTilde(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir() error = %v", err)
	}

	got, err := ExpandPath("~/foo/bar")
	if err != nil {
		t.Fatalf("ExpandPath() error = %v", err)
	}
	want := filepath.Join(home, "foo", "bar")
	if got != want {
		t.Fatalf("ExpandPath(~/foo/bar) = %q, want %q", got, want)
	}
}

func TestResolveDirsDeduplicates(t *testing.T) {
	dir := t.TempDir()
	dirs, err := resolveDirs([]string{dir, dir, dir}, discoveryOptions{})
	if err != nil {
		t.Fatalf("resolveDirs() error = %v", err)
	}
	if len(dirs) != 1 {
		t.Fatalf("resolveDirs() returned %d dirs, want 1", len(dirs))
	}
}

func TestLoadCatalogReturnsNilForEmptyDir(t *testing.T) {
	dir := t.TempDir()
	catalog, err := LoadCatalog([]string{dir})
	if err != nil {
		t.Fatalf("LoadCatalog() error = %v", err)
	}
	if catalog != nil {
		t.Fatal("LoadCatalog() should return nil for empty dir")
	}
}

func TestResolveSkillLocalPath(t *testing.T) {
	root := t.TempDir()
	createTestSkill(t, root, "local-skill", "a local skill")

	resolved, err := ResolveSkill(filepath.Join(root, "local-skill"))
	if err != nil {
		t.Fatalf("ResolveSkill() error = %v", err)
	}
	if resolved.Name != "local-skill" {
		t.Fatalf("Name = %q, want %q", resolved.Name, "local-skill")
	}
}

func TestResolveSkillLocalPathMissingSKILLmd(t *testing.T) {
	dir := t.TempDir()
	_, err := ResolveSkill(dir)
	if err == nil || !strings.Contains(err.Error(), "missing SKILL.md") {
		t.Fatalf("ResolveSkill() error = %v, want missing SKILL.md error", err)
	}
}

func TestResolveSkillLocalPathNotADir(t *testing.T) {
	tmp := t.TempDir()
	file := filepath.Join(tmp, "not-a-dir")
	os.WriteFile(file, []byte("hi"), 0644)

	_, err := ResolveSkill(file)
	if err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("ResolveSkill() error = %v, want not-a-directory error", err)
	}
}

func TestResolveSkillArchiveURL(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	// Create a tar.gz containing a skill directory.
	root := t.TempDir()
	createTestSkill(t, root, "archive-skill", "from an archive")

	archivePath := filepath.Join(t.TempDir(), "skill.tar.gz")
	createTarGz(t, archivePath, root, "archive-skill")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, archivePath)
	}))
	defer server.Close()

	resolved, err := ResolveSkill(server.URL + "/skill.tar.gz")
	if err != nil {
		t.Fatalf("ResolveSkill() error = %v", err)
	}
	if resolved.Name != "archive-skill" {
		t.Fatalf("Name = %q, want %q", resolved.Name, "archive-skill")
	}
	// Verify SKILL.md exists in cached dir.
	if _, err := os.Stat(filepath.Join(resolved.Dir, "SKILL.md")); err != nil {
		t.Fatalf("SKILL.md missing in resolved dir: %v", err)
	}

	// Second resolve should hit cache (no HTTP request needed).
	resolved2, err := ResolveSkill(server.URL + "/skill.tar.gz")
	if err != nil {
		t.Fatalf("cached ResolveSkill() error = %v", err)
	}
	if resolved2.Dir != resolved.Dir {
		t.Fatalf("cached dir = %q, want %q", resolved2.Dir, resolved.Dir)
	}
}

func TestIsGitURL(t *testing.T) {
	tests := []struct {
		url  string
		want bool
	}{
		{"https://github.com/user/repo.git", true},
		{"https://github.com/user/repo", true},
		{"https://gitlab.com/user/repo", true},
		{"https://example.com/skill.tar.gz", false},
		{"/local/path", false},
	}
	for _, tt := range tests {
		if got := isGitURL(tt.url); got != tt.want {
			t.Errorf("isGitURL(%q) = %v, want %v", tt.url, got, tt.want)
		}
	}
}

func TestParseGitTreeURL(t *testing.T) {
	tests := []struct {
		url     string
		want    *gitTreeURL
		wantNil bool
	}{
		{
			url: "https://github.com/anthropics/skills/tree/main/skills/pdf/",
			want: &gitTreeURL{
				RepoURL: "https://github.com/anthropics/skills",
				Ref:     "main",
				Subpath: "skills/pdf",
			},
		},
		{
			url: "https://github.com/anthropics/skills/tree/main/skills/pdf",
			want: &gitTreeURL{
				RepoURL: "https://github.com/anthropics/skills",
				Ref:     "main",
				Subpath: "skills/pdf",
			},
		},
		{
			url: "https://gitlab.com/user/repo/tree/v2.0/src/skill",
			want: &gitTreeURL{
				RepoURL: "https://gitlab.com/user/repo",
				Ref:     "v2.0",
				Subpath: "src/skill",
			},
		},
		{
			// /tree/<ref> with no subpath
			url: "https://github.com/user/repo/tree/develop",
			want: &gitTreeURL{
				RepoURL: "https://github.com/user/repo",
				Ref:     "develop",
			},
		},
		{
			// Plain repo URL, not a tree URL
			url:     "https://github.com/user/repo",
			wantNil: true,
		},
		{
			// Non-GitHub/GitLab host
			url:     "https://example.com/user/repo/tree/main/path",
			wantNil: true,
		},
		{
			url:     "/local/path",
			wantNil: true,
		},
	}
	for _, tt := range tests {
		got := parseGitTreeURL(tt.url)
		if tt.wantNil {
			if got != nil {
				t.Errorf("parseGitTreeURL(%q) = %+v, want nil", tt.url, got)
			}
			continue
		}
		if got == nil {
			t.Errorf("parseGitTreeURL(%q) = nil, want %+v", tt.url, tt.want)
			continue
		}
		if got.RepoURL != tt.want.RepoURL || got.Ref != tt.want.Ref || got.Subpath != tt.want.Subpath {
			t.Errorf("parseGitTreeURL(%q) = %+v, want %+v", tt.url, got, tt.want)
		}
	}
}

func createTarGz(t *testing.T, archivePath, srcRoot, skillName string) {
	t.Helper()
	f, err := os.Create(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gw := gzip.NewWriter(f)
	defer gw.Close()
	tw := tar.NewWriter(gw)
	defer tw.Close()
	tarTree(t, tw, filepath.Join(srcRoot, skillName), srcRoot)
}

// tarTree writes the tree at dir to tw with entry names relative to base;
// base itself gets no entry, so base == dir archives the contents only.
func tarTree(t *testing.T, tw *tar.Writer, dir, base string) {
	t.Helper()
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(base, path)
		if err != nil || rel == "." {
			return err
		}
		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		header.Name = rel
		if err := tw.WriteHeader(header); err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		_, err = tw.Write(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestLoadCatalogDiscoversSkills(t *testing.T) {
	root := t.TempDir()
	createTestSkill(t, root, "test-skill", "a test skill")

	catalog, err := LoadCatalog([]string{root})
	if err != nil {
		t.Fatalf("LoadCatalog() error = %v", err)
	}
	if catalog == nil {
		t.Fatal("LoadCatalog() returned nil, want catalog")
	}
	if _, ok := catalog.Get("test-skill"); !ok {
		t.Fatal("catalog missing test-skill")
	}
}

func TestMoveDirRejectsSymlinks(t *testing.T) {
	src := filepath.Join(t.TempDir(), "skill")
	if err := os.MkdirAll(src, 0755); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(secret, []byte("host secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(src, "SKILL.md")); err != nil {
		t.Skipf("Symlink() unavailable: %v", err)
	}
	dest := filepath.Join(t.TempDir(), "cached")
	err := moveDir(src, dest)
	if err == nil || !strings.Contains(err.Error(), "symbolic links") {
		t.Fatalf("moveDir() error = %v, want symlink rejection", err)
	}
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Fatalf("moveDir() left %s behind: %v", dest, statErr)
	}
}

func TestExtractTarGzRejectsEscapingEntry(t *testing.T) {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	if err := tw.WriteHeader(&tar.Header{Name: "../evil.txt", Mode: 0644, Size: 4, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	tw.Write([]byte("evil"))
	tw.Close()
	gw.Close()

	dest := t.TempDir()
	err := extractTarGz(&buf, dest)
	if err == nil || !strings.Contains(err.Error(), "escapes") {
		t.Fatalf("extractTarGz() error = %v, want escape rejection", err)
	}
	if _, statErr := os.Stat(filepath.Join(filepath.Dir(dest), "evil.txt")); !os.IsNotExist(statErr) {
		t.Fatal("escaping entry was written")
	}
}

func TestExtractTarGzRejectsTooManyEntries(t *testing.T) {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for i := 0; i <= maxArchiveEntries; i++ {
		if err := tw.WriteHeader(&tar.Header{Name: fmt.Sprintf("f%d", i), Mode: 0644, Size: 0, Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
	}
	tw.Close()
	gw.Close()

	err := extractTarGz(&buf, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "entries") {
		t.Fatalf("extractTarGz() error = %v, want entry limit", err)
	}
}

func TestExtractTarGzRejectsOversizedEntry(t *testing.T) {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	size := int64(maxArchiveFileBytes + 1)
	if err := tw.WriteHeader(&tar.Header{Name: "big.bin", Mode: 0644, Size: size, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.CopyN(tw, zeroReader{}, size); err != nil {
		t.Fatal(err)
	}
	tw.Close()
	gw.Close()

	err := extractTarGz(&buf, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("extractTarGz() error = %v, want size limit", err)
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

func TestResolveSkillArchiveWithRootLevelSkill(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	root := t.TempDir()
	createTestSkill(t, root, "root-skill", "skill at the archive root")

	// Archive the skill's contents at the top level, with no wrapping dir.
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	skillDir := filepath.Join(root, "root-skill")
	tarTree(t, tw, skillDir, skillDir)
	tw.Close()
	gw.Close()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(buf.Bytes())
	}))
	defer server.Close()

	resolved, err := ResolveSkill(server.URL + "/root.tar.gz")
	if err != nil {
		t.Fatalf("ResolveSkill() error = %v", err)
	}
	if resolved.Name != "root-skill" {
		t.Fatalf("Name = %q, want root-skill", resolved.Name)
	}
	if filepath.Base(resolved.Dir) != "root-skill" {
		t.Fatalf("Dir = %q, want a root-skill directory", resolved.Dir)
	}
	if _, err := os.Stat(filepath.Join(resolved.Dir, "SKILL.md")); err != nil {
		t.Fatalf("SKILL.md missing in resolved dir: %v", err)
	}
	// Nothing partial is left beside the cache entry.
	entries, _ := os.ReadDir(filepath.Dir(filepath.Dir(resolved.Dir)))
	for _, e := range entries {
		if strings.Contains(e.Name(), ".partial-") {
			t.Fatalf("staging dir %s left behind", e.Name())
		}
	}
	if _, err := Discover([]string{filepath.Dir(resolved.Dir)}); err != nil {
		t.Fatalf("Discover(cached) error = %v", err)
	}
}

func TestResolveClonedSubpathRejectsEscapeAndSymlink(t *testing.T) {
	parent := t.TempDir()
	tmpDir := filepath.Join(parent, "clone")
	outside := filepath.Join(parent, "outside-skill")
	if err := os.MkdirAll(filepath.Join(tmpDir, "skills", "good"), 0o755); err != nil {
		t.Fatal(err)
	}
	createTestSkill(t, parent, "outside-skill", "host dir")

	got, err := resolveClonedSubpath(tmpDir, "skills/good")
	if err != nil {
		t.Fatalf("resolveClonedSubpath(valid) error = %v", err)
	}
	want, err := filepath.EvalSymlinks(filepath.Join(tmpDir, "skills", "good"))
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("resolveClonedSubpath(valid) = %q, want %q", got, want)
	}

	for _, bad := range []string{"../outside-skill", "skills/../../outside-skill", "/etc", "skills/./good", `skills\good`} {
		if _, err := resolveClonedSubpath(tmpDir, bad); err == nil {
			t.Fatalf("resolveClonedSubpath(%q) unexpectedly succeeded", bad)
		}
	}

	link := filepath.Join(tmpDir, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("Symlink unavailable: %v", err)
	}
	if _, err := resolveClonedSubpath(tmpDir, "link"); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("resolveClonedSubpath(symlink) error = %v, want symlink rejection", err)
	}
}

func TestCloneGitSkillRejectsEscapingTreeURLBeforeGit(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	outside := filepath.Join(home, "outside-skill")
	createTestSkill(t, home, "outside-skill", "must not move")

	// Encoded .. decodes into u.Path; must fail before invoking git and must not move outside.
	rawURL := "https://github.com/example/repo/tree/main/%2e%2e/%2e%2e/outside-skill"
	_, err := ResolveSkill(rawURL)
	if err == nil || !strings.Contains(err.Error(), "escapes") {
		t.Fatalf("ResolveSkill(escaping tree URL) error = %v, want escape rejection", err)
	}
	if _, statErr := os.Stat(filepath.Join(outside, "SKILL.md")); statErr != nil {
		t.Fatalf("outside directory was affected: %v", statErr)
	}

	// Leading-dash ref must be rejected before invoking git.
	_, err = ResolveSkill("https://github.com/example/repo/tree/--upload-pack=evil/sub")
	if err == nil || !strings.Contains(err.Error(), "invalid git ref") {
		t.Fatalf("ResolveSkill(flag ref) error = %v, want invalid git ref error", err)
	}
}

func TestGitCloneArgsHardening(t *testing.T) {
	args, err := gitCloneArgs("https://github.com/user/repo", "main", "/tmp/stage")
	if err != nil {
		t.Fatalf("gitCloneArgs() error = %v", err)
	}
	sepIdx := slices.Index(args, "--")
	urlIdx := slices.Index(args, "https://github.com/user/repo")
	if sepIdx < 0 || urlIdx != sepIdx+1 {
		t.Fatalf("expected -- immediately before cloneURL, got %v", args)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{"core.hooksPath=/dev/null", "core.fsmonitor=false", "core.symlinks=false", "protocol.file.allow=never", "--no-recurse-submodules", "--branch main"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("gitCloneArgs missing %q in %v", want, args)
		}
	}
	if _, err := gitCloneArgs("--upload-pack=evil", "", "/tmp/stage"); err == nil {
		t.Fatal("expected leading-dash cloneURL to fail")
	}
	if _, err := gitCloneArgs("https://github.com/user/repo", "--evil", "/tmp/stage"); err == nil {
		t.Fatal("expected leading-dash ref to fail")
	}
}

type recordingSkillSandbox struct {
	wrapped bool
}

func (s *recordingSkillSandbox) Wrap(cmd *exec.Cmd) error {
	s.wrapped = true
	// Short-circuit execution so the test does not touch the network.
	cmd.Path = "/usr/bin/false"
	cmd.Args = []string{"false"}
	return nil
}

func TestResolveSkillContextUsesSandboxFactory(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var gotCfg sandbox.Config
	sb := &recordingSkillSandbox{}
	factory := func(cfg sandbox.Config) (sandbox.Sandbox, error) {
		gotCfg = cfg
		return sb, nil
	}
	_, err := ResolveSkillContext(context.Background(), "https://github.com/example/repo", withResolveSandbox(factory))
	if err == nil {
		t.Fatal("expected stubbed false command to fail")
	}
	if !sb.wrapped {
		t.Fatal("expected sandbox factory to wrap git clone")
	}
	if !gotCfg.AllowNetwork || !gotCfg.PrivateHome || len(gotCfg.WritablePaths) != 1 {
		t.Fatalf("unexpected sandbox config for git clone: %+v", gotCfg)
	}
}
