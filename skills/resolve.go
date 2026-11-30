package skills

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

// homeDir is os.UserHomeDir with this package's error spelling.
func homeDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return home, nil
}

// pollytoolDir joins elem onto polly's runtime root, ~/.pollytool.
func pollytoolDir(elem ...string) (string, error) {
	home, err := homeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(append([]string{home, ".pollytool"}, elem...)...), nil
}

// ExpandPath expands ~ and ~/ prefixes to the user's home directory.
// Named home expansions like ~otheruser are rejected.
func ExpandPath(path string) (string, error) {
	if strings.HasPrefix(path, "~") {
		home, err := homeDir()
		if err != nil {
			return "", err
		}
		switch {
		case path == "~":
			path = home
		case strings.HasPrefix(path, "~/"):
			path = filepath.Join(home, path[2:])
		default:
			return "", fmt.Errorf("unsupported home-directory expansion %q (only ~ and ~/... are supported)", path)
		}
	}
	return filepath.Clean(path), nil
}

// DefaultDir returns the default skill directory (~/.pollytool/skills) if it
// exists. The boolean indicates whether the directory was found.
func DefaultDir() (string, bool, error) {
	return defaultDir(discoveryOptions{})
}

func defaultDir(options discoveryOptions) (string, bool, error) {
	path, err := pollytoolDir("skills")
	if err != nil {
		return "", false, err
	}
	readPath, allowed, err := options.resolvePath(path)
	if err != nil || !allowed {
		return "", false, err
	}
	if _, err := os.Stat(readPath); err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, err
	}
	return path, true, nil
}

// ResolveDirs expands, validates, and deduplicates skill directory paths.
// If paths is empty, the default skill directory is used when present.
func ResolveDirs(paths []string) ([]string, error) {
	return resolveDirs(paths, discoveryOptions{})
}

func resolveDirs(paths []string, options discoveryOptions) ([]string, error) {
	if len(paths) == 0 {
		defaultDir, ok, err := defaultDir(options)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, nil
		}
		paths = []string{defaultDir}
	}

	var resolved []string
	for _, path := range paths {
		expanded, err := ExpandPath(path)
		if err != nil {
			return nil, err
		}
		readPath, allowed, err := options.resolvePath(expanded)
		if err != nil {
			return nil, err
		}
		if !allowed {
			continue
		}
		if err := requireDir(readPath); err != nil {
			return nil, err
		}
		if !slices.Contains(resolved, expanded) {
			resolved = append(resolved, expanded)
		}
	}

	return resolved, nil
}

// requireDir fails unless path is an existing directory.
func requireDir(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("skill path %s: %w", path, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("skill path %s is not a directory", path)
	}
	return nil
}

// ResolvedSkill holds the result of resolving a --skill source.
type ResolvedSkill struct {
	Dir  string // local directory containing SKILL.md
	Name string // skill name (directory basename)
}

// ResolveOption configures remote skill resolution.
type ResolveOption func(*resolveOptions)

type resolveOptions struct {
	sandboxFactory func(sandbox.Config) (sandbox.Sandbox, error)
}

// WithResolveSandbox runs remote git skill clones through the supplied sandbox
// factory instead of directly on the host.
func WithResolveSandbox(factory func(sandbox.Config) (sandbox.Sandbox, error)) ResolveOption {
	return func(o *resolveOptions) {
		o.sandboxFactory = factory
	}
}

// ResolveSkill resolves a skill source (local path, git URL, or archive URL)
// to a local directory. Remote sources are cached under ~/.pollytool/cache/skills/.
func ResolveSkill(source string) (*ResolvedSkill, error) {
	return ResolveSkillContext(context.Background(), source)
}

// ResolveSkillContext is ResolveSkill with cancellation and optional sandbox
// containment for remote git clones.
func ResolveSkillContext(ctx context.Context, source string, opts ...ResolveOption) (*ResolvedSkill, error) {
	var o resolveOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if isSkillURL(source) {
		return resolveRemoteSkill(ctx, source, o)
	}
	return resolveLocalSkill(source)
}

// CacheDir returns the root under which remote skills are cached
// (~/.pollytool/cache/skills) without creating it.
func CacheDir() (string, error) {
	return pollytoolDir("cache", "skills")
}

// skillCacheDir returns the cache directory for a given URL, creating it if needed.
func skillCacheDir(rawURL string) (string, error) {
	root, err := CacheDir()
	if err != nil {
		return "", err
	}
	h := sha256.Sum256([]byte(rawURL))
	hash := hex.EncodeToString(h[:8])
	cacheDir := filepath.Join(root, hash)
	if err := os.MkdirAll(cacheDir, 0755); err != nil {
		return "", fmt.Errorf("create cache dir: %w", err)
	}
	return cacheDir, nil
}

func isSkillURL(s string) bool {
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	return u.Scheme == "http" || u.Scheme == "https"
}

func resolveLocalSkill(source string) (*ResolvedSkill, error) {
	expanded, err := ExpandPath(source)
	if err != nil {
		return nil, err
	}
	if err := requireDir(expanded); err != nil {
		return nil, err
	}
	skillFile := filepath.Join(expanded, skillFileName)
	if _, err := os.Stat(skillFile); err != nil {
		return nil, fmt.Errorf("skill path %s: missing %s", expanded, skillFileName)
	}
	return &ResolvedSkill{
		Dir:  expanded,
		Name: filepath.Base(expanded),
	}, nil
}

func resolveRemoteSkill(ctx context.Context, source string, opts resolveOptions) (*ResolvedSkill, error) {
	cacheDir, err := skillCacheDir(source)
	if err != nil {
		return nil, err
	}

	// Check if already cached.
	if dir, err := findCachedSkill(cacheDir); err == nil {
		return &ResolvedSkill{Dir: dir, Name: filepath.Base(dir)}, nil
	}

	if isGitURL(source) {
		return cloneGitSkill(ctx, source, cacheDir, opts)
	}
	return fetchArchiveSkill(ctx, source, cacheDir)
}

// isGitHost reports whether host is a hosting service whose plain repository
// URLs (no .git suffix) are cloned rather than fetched as archives, and whose
// /tree/ URLs parseGitTreeURL understands.
func isGitHost(host string) bool {
	host = strings.ToLower(host)
	return host == "github.com" || host == "gitlab.com"
}

func isGitURL(s string) bool {
	if strings.HasSuffix(s, ".git") {
		return true
	}
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	return isGitHost(u.Hostname())
}

// gitTreeURL holds the parsed components of a GitHub/GitLab /tree/ URL.
type gitTreeURL struct {
	RepoURL string // e.g. https://github.com/user/repo
	Ref     string // branch or tag, e.g. "main"
	Subpath string // subdirectory within repo, e.g. "skills/pdf"
}

// parseGitTreeURL extracts repo URL, ref, and subpath from GitHub/GitLab
// /tree/<ref>/path style URLs. Returns nil if the URL is not in that format.
func parseGitTreeURL(rawURL string) *gitTreeURL {
	u, err := url.Parse(strings.TrimRight(rawURL, "/"))
	if err != nil || !isGitHost(u.Hostname()) {
		return nil
	}
	// Path format: /<owner>/<repo>/tree/<ref>[/<subpath>...]
	parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	if len(parts) < 4 || parts[2] != "tree" {
		return nil
	}
	result := &gitTreeURL{
		RepoURL: u.Scheme + "://" + u.Host + "/" + parts[0] + "/" + parts[1],
		Ref:     parts[3],
	}
	if len(parts) > 4 {
		result.Subpath = strings.Join(parts[4:], "/")
	}
	return result
}

// Remote skill trees are bounded so a hostile archive cannot exhaust disk or
// inodes: the per-file, whole-tree, and entry-count limits all fail the fetch
// rather than silently truncating what lands in the cache.
const (
	maxArchiveFileBytes  = 32 << 20
	maxArchiveTotalBytes = 128 << 20
	maxArchiveEntries    = 10000
)

// rejectSymlinks fails when the tree under dir contains a symbolic link or any
// other non-regular file. Remote skill files are read by path later, so a link
// planted by the repository could otherwise point a skill file at a host
// secret and have it copied, displayed, or sent to a model.
func rejectSymlinks(dir string) error {
	return filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == dir || d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			rel, _ := filepath.Rel(dir, path)
			return fmt.Errorf("%s is not a regular file (%s); remote skills may not contain symbolic links or special files", rel, d.Type())
		}
		return nil
	})
}

// moveDir moves the fetched skill tree at src to dest. Trees containing
// symbolic links are rejected, and the copy fallback is used only for
// cross-device moves, copying regular files by content so nothing is read
// through a link.
func moveDir(src, dest string) error {
	if err := rejectSymlinks(src); err != nil {
		return err
	}
	err := os.Rename(src, dest)
	if err == nil {
		return nil
	}
	if !errors.Is(err, syscall.EXDEV) {
		return err
	}
	return copyDir(src, dest)
}

func copyDir(src, dest string) error {
	return filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dest, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0755)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s is not a regular file", rel)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, info.Mode()&0755)
	})
}

// stagingDir creates a scratch directory beside cacheDir for a fetch in
// progress, so that only a complete, validated skill is ever moved into the
// cache (by a same-device rename) and a failed fetch leaves nothing that a
// later run could mistake for a cached skill. The caller removes it.
func stagingDir(cacheDir string) (string, error) {
	dir, err := os.MkdirTemp(filepath.Dir(cacheDir), filepath.Base(cacheDir)+".partial-")
	if err != nil {
		return "", fmt.Errorf("create staging dir: %w", err)
	}
	return dir, nil
}

// stageSkill locates the skill inside a freshly fetched tree and moves it to
// cacheDir/<name>. The name is the skill directory's name, or the SKILL.md
// frontmatter name when the file sits at the tree root and the fetched
// directory therefore has no meaningful name of its own.
func stageSkill(tree, cacheDir string) (*ResolvedSkill, error) {
	skillDir, err := findSkillDir(tree)
	if err != nil {
		return nil, err
	}
	name := filepath.Base(skillDir)
	if skillDir == tree {
		name, err = skillNameFromFile(filepath.Join(tree, skillFileName))
		if err != nil {
			return nil, err
		}
	} else if err := validateSkillName(name); err != nil {
		return nil, fmt.Errorf("skill directory %q: %w", name, err)
	}
	dest := filepath.Join(cacheDir, name)
	if err := os.RemoveAll(dest); err != nil {
		return nil, fmt.Errorf("clear cache entry: %w", err)
	}
	if err := moveDir(skillDir, dest); err != nil {
		return nil, fmt.Errorf("cache skill: %w", err)
	}
	return &ResolvedSkill{Dir: dest, Name: name}, nil
}

// skillNameFromFile reads the validated skill name from a SKILL.md so a
// root-level skill can be cached under a directory the catalog will accept.
func skillNameFromFile(path string) (string, error) {
	meta, _, err := readSkillMarkdown(path)
	if err != nil {
		return "", err
	}
	name := strings.TrimSpace(meta.Name)
	if err := validateSkillName(name); err != nil {
		return "", fmt.Errorf("%s: %w", skillFileName, err)
	}
	return name, nil
}

const gitCloneTimeout = 2 * time.Minute

func validateGitTreeURL(parsed *gitTreeURL) error {
	if parsed == nil {
		return nil
	}
	if parsed.Ref == "" || strings.HasPrefix(parsed.Ref, "-") || strings.ContainsFunc(parsed.Ref, unicode.IsControl) {
		return fmt.Errorf("invalid git ref %q", parsed.Ref)
	}
	if parsed.Subpath != "" {
		if err := validateGitSubpath(parsed.Subpath); err != nil {
			return err
		}
	}
	return nil
}

func validateGitSubpath(subpath string) error {
	if strings.ContainsAny(subpath, "\\\x00") || strings.ContainsFunc(subpath, unicode.IsControl) {
		return fmt.Errorf("subpath %q contains invalid characters", subpath)
	}
	if !fs.ValidPath(subpath) {
		return fmt.Errorf("subpath %q escapes the cloned repository", subpath)
	}
	if filepath.IsAbs(subpath) || filepath.VolumeName(subpath) != "" {
		return fmt.Errorf("subpath %q must be relative to the cloned repository", subpath)
	}
	for _, part := range strings.Split(subpath, "/") {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("subpath %q escapes the cloned repository", subpath)
		}
	}
	return nil
}

// resolveClonedSubpath resolves subpath inside tmpDir while refusing lexical
// escapes and symlinks along the path so a remote URL or repo cannot redirect
// stageSkill/moveDir to an arbitrary host directory.
func resolveClonedSubpath(tmpDir, subpath string) (string, error) {
	if err := validateGitSubpath(subpath); err != nil {
		return "", err
	}
	realTmpDir, err := filepath.EvalSymlinks(tmpDir)
	if err != nil {
		return "", fmt.Errorf("resolve clone staging dir: %w", err)
	}
	realTmpDir = filepath.Clean(realTmpDir)

	current := realTmpDir
	for _, component := range strings.Split(subpath, "/") {
		current = filepath.Join(current, component)
		if !sandbox.PathWithin(current, realTmpDir) {
			return "", fmt.Errorf("subpath %q escapes the cloned repository", subpath)
		}
		info, err := os.Lstat(current)
		if err != nil {
			return "", fmt.Errorf("subpath %q not found in repo", subpath)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("subpath %q traverses a symbolic link", subpath)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("subpath %q not found in repo", subpath)
		}
	}
	realSearchDir, err := filepath.EvalSymlinks(current)
	if err != nil {
		return "", fmt.Errorf("resolve subpath %q: %w", subpath, err)
	}
	realSearchDir = filepath.Clean(realSearchDir)
	if !sandbox.PathWithin(realSearchDir, realTmpDir) {
		return "", fmt.Errorf("subpath %q escapes the cloned repository", subpath)
	}
	return realSearchDir, nil
}

func trustedGitForSkillClone(writableDir string) (string, error) {
	if runtime.GOOS == "windows" {
		return exec.LookPath("git")
	}
	return sandbox.TrustedGitExecutable([]string{writableDir})
}

func gitCloneArgs(cloneURL, ref, tmpDir string) ([]string, error) {
	if cloneURL == "" || strings.HasPrefix(cloneURL, "-") || strings.ContainsFunc(cloneURL, unicode.IsControl) {
		return nil, fmt.Errorf("invalid git clone URL %q", cloneURL)
	}
	args := []string{
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "core.symlinks=false",
		"-c", "protocol.file.allow=never",
		"-c", "filter.lfs.smudge=",
		"-c", "filter.lfs.clean=",
		"clone", "--depth", "1", "--no-recurse-submodules",
	}
	if ref != "" {
		if strings.HasPrefix(ref, "-") || strings.ContainsFunc(ref, unicode.IsControl) {
			return nil, fmt.Errorf("invalid git ref %q", ref)
		}
		args = append(args, "--branch", ref)
	}
	args = append(args, "--", cloneURL, tmpDir)
	return args, nil
}

func gitCloneEnv() map[string]string {
	return map[string]string{
		"GIT_TERMINAL_PROMPT": "0",
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_CONFIG_GLOBAL":   os.DevNull,
	}
}

func cloneGitSkill(ctx context.Context, rawURL, cacheDir string, opts resolveOptions) (*ResolvedSkill, error) {
	cloneURL := rawURL
	var ref, subpath string

	// Handle GitHub/GitLab /tree/ URLs by extracting the real repo URL and
	// validating ref/subpath before spawning git.
	if parsed := parseGitTreeURL(rawURL); parsed != nil {
		if err := validateGitTreeURL(parsed); err != nil {
			return nil, fmt.Errorf("skill from %s: %w", rawURL, err)
		}
		cloneURL = parsed.RepoURL
		ref = parsed.Ref
		subpath = parsed.Subpath
	}

	// Clone into a staging dir beside the cache, then move the skill into
	// place so a failed clone never leaves partial state in the cache.
	tmpDir, err := stagingDir(cacheDir)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)

	args, err := gitCloneArgs(cloneURL, ref, tmpDir)
	if err != nil {
		return nil, fmt.Errorf("git clone %s: %w", rawURL, err)
	}
	gitPath, err := trustedGitForSkillClone(tmpDir)
	if err != nil {
		return nil, fmt.Errorf("git clone %s: %w", rawURL, err)
	}

	cloneCtx, cancel := context.WithTimeout(ctx, gitCloneTimeout)
	defer cancel()
	cmd := exec.CommandContext(cloneCtx, gitPath, args...)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard

	cloneEnv := gitCloneEnv()
	if opts.sandboxFactory != nil {
		sb, err := opts.sandboxFactory(sandbox.Config{
			AllowNetwork:  true,
			PrivateHome:   true,
			WritablePaths: []string{tmpDir},
			Env:           cloneEnv,
		})
		if err != nil {
			return nil, fmt.Errorf("git clone %s: sandbox: %w", rawURL, err)
		}
		cleanup, err := sandbox.WrapFiniteCmdManaged(sb, cmd)
		if err != nil {
			return nil, fmt.Errorf("git clone %s: sandbox: %w", rawURL, err)
		}
		runErr := cmd.Run()
		if err := errors.Join(runErr, cleanup()); err != nil {
			return nil, fmt.Errorf("git clone %s: %w", rawURL, err)
		}
	} else {
		// Strip ambient GIT_CONFIG_* overrides so host repo/global hooks cannot
		// interfere with remote skill cloning when no sandbox factory is wired.
		env := make([]string, 0, len(os.Environ())+len(cloneEnv))
		for _, entry := range os.Environ() {
			name, _, _ := strings.Cut(entry, "=")
			if strings.HasPrefix(name, "GIT_") {
				continue
			}
			env = append(env, entry)
		}
		for k, v := range cloneEnv {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("git clone %s: %w", rawURL, err)
		}
	}

	// If a subpath was specified, verify it stays inside tmpDir without
	// traversing symlinks before staging.
	searchDir := tmpDir
	if subpath != "" {
		searchDir, err = resolveClonedSubpath(tmpDir, subpath)
		if err != nil {
			return nil, fmt.Errorf("skill from %s: %w", rawURL, err)
		}
	}

	resolved, err := stageSkill(searchDir, cacheDir)
	if err != nil {
		return nil, fmt.Errorf("skill from %s: %w", rawURL, err)
	}
	return resolved, nil
}

// findSkillDir returns the directory holding SKILL.md within a fetched tree:
// dir itself, or its single skill subdirectory.
func findSkillDir(dir string) (string, error) {
	if _, err := os.Lstat(filepath.Join(dir, skillFileName)); err == nil {
		return dir, nil
	}
	return findCachedSkill(dir)
}

// findCachedSkill returns the single subdirectory of dir that holds SKILL.md,
// which is the layout every cached skill has.
func findCachedSkill(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if _, err := os.Lstat(filepath.Join(dir, e.Name(), skillFileName)); err == nil {
			return filepath.Join(dir, e.Name()), nil
		}
	}
	return "", fmt.Errorf("no %s found", skillFileName)
}

func fetchArchiveSkill(ctx context.Context, rawURL, cacheDir string) (*ResolvedSkill, error) {
	client := &http.Client{Timeout: 60 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", rawURL, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", rawURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch %s: HTTP %d", rawURL, resp.StatusCode)
	}

	// Extract into a staging dir beside the cache, then move the skill into
	// place so a failed or truncated extraction never leaves partial state in
	// the cache.
	tmpDir, err := stagingDir(cacheDir)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)

	lower := strings.ToLower(rawURL)
	switch {
	case strings.HasSuffix(lower, ".tar.gz") || strings.HasSuffix(lower, ".tgz"):
		err = extractTarGz(resp.Body, tmpDir)
	case strings.HasSuffix(lower, ".zip"):
		err = extractZipFromHTTP(resp.Body, tmpDir)
	default:
		return nil, fmt.Errorf("unsupported archive format: %s (expected .tar.gz, .tgz, or .zip)", rawURL)
	}
	if err != nil {
		return nil, fmt.Errorf("extract %s: %w", rawURL, err)
	}

	resolved, err := stageSkill(tmpDir, cacheDir)
	if err != nil {
		return nil, fmt.Errorf("skill from %s: %w", rawURL, err)
	}
	return resolved, nil
}

// archiveBudget enforces the entry-count and total-size limits across one
// archive extraction.
type archiveBudget struct {
	entries int
	bytes   int64
}

func (b *archiveBudget) addEntry() error {
	b.entries++
	if b.entries > maxArchiveEntries {
		return fmt.Errorf("archive has more than %d entries", maxArchiveEntries)
	}
	return nil
}

func (b *archiveBudget) addBytes(n int64) error {
	b.bytes += n
	if b.bytes > maxArchiveTotalBytes {
		return fmt.Errorf("archive expands to more than %d bytes", maxArchiveTotalBytes)
	}
	return nil
}

// archiveTarget maps an archive entry name to a path under destDir, rejecting
// absolute names and names that climb out of destDir.
func archiveTarget(destDir, name string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(name))
	if filepath.IsAbs(clean) || filepath.VolumeName(clean) != "" || clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("archive entry %q escapes the extraction directory", name)
	}
	return filepath.Join(destDir, clean), nil
}

// writeArchiveFile writes the regular archive entry name to target, failing
// rather than truncating when the entry is larger than allowed, whether by
// its declared size or by what is actually read.
func writeArchiveFile(target, name string, mode os.FileMode, declared uint64, r io.Reader, budget *archiveBudget) error {
	if declared > maxArchiveFileBytes {
		return fmt.Errorf("archive entry %s is larger than %d bytes", name, maxArchiveFileBytes)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		return err
	}
	f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode&0755)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, io.LimitReader(r, maxArchiveFileBytes+1))
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if n > maxArchiveFileBytes {
		return fmt.Errorf("archive entry %s is larger than %d bytes", name, maxArchiveFileBytes)
	}
	return budget.addBytes(n)
}

func extractTarGz(r io.Reader, destDir string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer gz.Close()

	var budget archiveBudget
	tr := tar.NewReader(gz)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if err := budget.addEntry(); err != nil {
			return err
		}
		target, err := archiveTarget(destDir, header.Name)
		if err != nil {
			return err
		}

		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := writeArchiveFile(target, header.Name, os.FileMode(header.Mode), uint64(header.Size), tr, &budget); err != nil {
				return err
			}
		default:
			// Links, devices, and other special entries are never materialized.
		}
	}
	return nil
}

func extractZipFromHTTP(r io.Reader, destDir string) error {
	// zip needs random access, so buffer to a temp file, bounded by the same
	// total the expanded tree may reach.
	tmp, err := os.CreateTemp("", "polly-skill-zip-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()

	size, err := io.Copy(tmp, io.LimitReader(r, maxArchiveTotalBytes+1))
	if err != nil {
		return err
	}
	if size > maxArchiveTotalBytes {
		return fmt.Errorf("archive is larger than %d bytes", maxArchiveTotalBytes)
	}

	zr, err := zip.NewReader(tmp, size)
	if err != nil {
		return err
	}

	var budget archiveBudget
	for _, f := range zr.File {
		if err := budget.addEntry(); err != nil {
			return err
		}
		target, err := archiveTarget(destDir, f.Name)
		if err != nil {
			return err
		}

		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0755); err != nil {
				return err
			}
			continue
		}
		if !f.Mode().IsRegular() {
			// Links and other special entries are never materialized.
			continue
		}

		rc, err := f.Open()
		if err != nil {
			return err
		}
		err = writeArchiveFile(target, f.Name, f.Mode(), f.UncompressedSize64, rc, &budget)
		rc.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// LoadCatalog resolves dirs and discovers skills. Returns nil if no skills are
// found or if dirs resolves to nothing.
func LoadCatalog(dirs []string, opts ...DiscoverOption) (*Catalog, error) {
	options := discoveryOptions{}
	for _, opt := range opts {
		opt(&options)
	}
	resolved, err := resolveDirs(dirs, options)
	if err != nil {
		return nil, err
	}
	if len(resolved) == 0 {
		return nil, nil
	}

	catalog, err := discover(resolved, options)
	if err != nil {
		return nil, err
	}
	if catalog.IsEmpty() {
		return nil, nil
	}
	return catalog, nil
}
