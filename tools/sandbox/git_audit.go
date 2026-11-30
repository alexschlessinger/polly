package sandbox

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
)

// gitWorkspacePolicy is the immutable result of the workspace preset's Git
// discovery pass. Config keeps it private and carries it through Merge so New
// can re-run the config/hook audit after all writable path overlays are known,
// without walking every repository once per tool.
type gitWorkspacePolicy struct {
	workspace    string
	repositories []gitRepositoryContext
	protected    []string
	mode         gitProtectMode
	// audited is shared by every clone of this policy so the subprocess-heavy
	// config/hook audit runs once per distinct writable-root/protected input,
	// not once per PrepareConfig/New call. Test-constructed policies leave it
	// nil and re-audit on every call.
	audited *gitAuditMemo
}

// gitAuditMemo records audit inputs that already passed for a policy's
// repositories. The audit's verdict is a function of the repository set, the
// writable roots, the protected paths, and on-disk Git config; repeating it
// with an identical fingerprint (e.g. PrepareConfig followed by New during one
// startup) re-reads the same config to reach the same verdict, so a recorded
// pass is skipped. A merge that widens the writable roots produces a new
// fingerprint and still triggers a full re-audit.
type gitAuditMemo struct {
	mu     sync.Mutex
	passed map[string]bool
}

func (m *gitAuditMemo) alreadyPassed(fingerprint string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.passed[fingerprint]
}

func (m *gitAuditMemo) recordPass(fingerprint string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.passed == nil {
		m.passed = make(map[string]bool)
	}
	m.passed[fingerprint] = true
}

// auditFingerprint canonicalizes the audit inputs: order and duplicates do not
// affect the verdict (both slices are matched any-of), so sorted deduplicated
// sets keep e.g. ParsePreset's protected list and the merged
// protected+DenyWritePaths list from reading as different audits.
func auditFingerprint(protected, writableRoots []string) string {
	canonical := func(values []string) []string {
		out := slices.Clone(values)
		slices.Sort(out)
		return slices.Compact(out)
	}
	return strings.Join(canonical(writableRoots), "\x00") + "\x01" + strings.Join(canonical(protected), "\x00")
}

// auditHooksAndConfig runs the config/hook audit for this policy's
// repositories unless an identical audit already passed.
func (p *gitWorkspacePolicy) auditHooksAndConfig(protected, writableRoots []string) error {
	fingerprint := auditFingerprint(protected, writableRoots)
	if p.audited.alreadyPassed(fingerprint) {
		return nil
	}
	if err := rejectEffectiveHooksPathsWithWritableRoots(p.repositories, protected, writableRoots); err != nil {
		return err
	}
	p.audited.recordPass(fingerprint)
	return nil
}

// rejectEffectiveHooksPathsWithWritableRoots closes the remaining
// hook-planting route from trusted global/system Git config. Protecting
// repository-local config and .git/hooks is not enough when an existing
// core.hooksPath redirects Git to a writable worktree directory such as
// .githooks. Git itself is used only as a config resolver here so conditional
// includes and precedence match the host's next Git invocation; no repository
// hook or worktree command is executed.
func rejectEffectiveHooksPathsWithWritableRoots(repositories []gitRepositoryContext, protected, writableRoots []string) error {
	if len(repositories) == 0 {
		return nil
	}
	gitPath, err := trustedGitExecutable(writableRoots)
	if err != nil {
		return err
	}

	// Repositories are audited concurrently: the audit is dominated by git
	// subprocess round-trips, and repositories in one workspace share most of
	// their config sources through the query cache. Errors keep repository
	// order so a multi-repository failure reports deterministically.
	cache := newGitAuditQueryCache()
	auditErrs := make([]error, len(repositories))
	var wg sync.WaitGroup
	for i, repository := range repositories {
		wg.Add(1)
		go func(i int, repository gitRepositoryContext) {
			defer wg.Done()
			auditErrs[i] = auditRepositoryHooksAndConfig(gitPath, repository, writableRoots, protected, cache)
		}(i, repository)
	}
	wg.Wait()
	for _, err := range auditErrs {
		if err != nil {
			return err
		}
	}
	return nil
}

func auditRepositoryHooksAndConfig(gitPath string, repository gitRepositoryContext, writableRoots, protected []string, cache *gitAuditQueryCache) error {
	if err := rejectWritableGitConfigSources(gitPath, repository, writableRoots, protected, cache); err != nil {
		return err
	}

	hooksPath, configured, err := effectiveHooksPath(gitPath, repository)
	if err != nil {
		return err
	}
	if !configured {
		return nil
	}
	if err := validateConfiguredHooksPath(hooksPath, "effective core.hooksPath", writableRoots, protected); err != nil {
		return fmt.Errorf("repository %q: %w", repository.workTree, err)
	}
	return nil
}

// gitAuditQueryCache deduplicates git subprocess queries whose result does not
// depend on the repository being audited, keyed by the full command identity.
// Config files shared by several repositories in one workspace (the global and
// system configs, at minimum) are then read once per audit instead of once per
// repository.
type gitAuditQueryCache struct {
	mu      sync.Mutex
	entries map[string]*gitAuditQueryEntry
}

type gitAuditQueryEntry struct {
	once   sync.Once
	output []byte
	found  bool
	err    error
}

func newGitAuditQueryCache() *gitAuditQueryCache {
	return &gitAuditQueryCache{entries: make(map[string]*gitAuditQueryEntry)}
}

func (c *gitAuditQueryCache) do(key string, run func() ([]byte, bool, error)) ([]byte, bool, error) {
	if c == nil {
		return run()
	}
	c.mu.Lock()
	entry := c.entries[key]
	if entry == nil {
		entry = &gitAuditQueryEntry{}
		c.entries[key] = entry
	}
	c.mu.Unlock()
	entry.once.Do(func() {
		entry.output, entry.found, entry.err = run()
	})
	return entry.output, entry.found, entry.err
}

// rejectWritablePolicyPath memoizes rejectWritableGitPolicyPath. Git reports
// one config origin per entry, so a repository whose .git/config holds
// hundreds of branch sections would otherwise walk the same path's
// symlink/identity checks hundreds of times, once more for every repository.
func (c *gitAuditQueryCache) rejectWritablePolicyPath(path, kind string, writableRoots, protected []string) error {
	key := strings.Join([]string{"policy", path, kind, strings.Join(writableRoots, "\x01"), strings.Join(protected, "\x01")}, "\x00")
	_, _, err := c.do(key, func() ([]byte, bool, error) {
		return nil, false, rejectWritableGitPolicyPath(path, kind, writableRoots, protected)
	})
	return err
}

func effectiveHooksPath(gitPath string, repository gitRepositoryContext) (string, bool, error) {
	base := gitRepositoryBase(repository)
	output, found, err := runGitConfigQuery(gitPath, repository, "config", "--path", "--get", "core.hooksPath")
	if err != nil {
		return "", false, fmt.Errorf("resolve effective core.hooksPath for repository %q: %w", repository.workTree, err)
	}
	if !found {
		return "", false, nil
	}
	value := strings.TrimSuffix(string(output), "\n")
	value = strings.TrimSuffix(value, "\r")
	if strings.IndexByte(value, 0) >= 0 {
		return "", false, fmt.Errorf("effective core.hooksPath for repository %q contains NUL", repository.workTree)
	}
	if strings.ContainsAny(value, "\r\n") {
		return "", false, fmt.Errorf("effective core.hooksPath for repository %q contains more than one line", repository.workTree)
	}
	if !filepath.IsAbs(value) {
		value = filepath.Join(base, value)
	}
	return filepath.Clean(value), true, nil
}

func gitRepositoryBase(repository gitRepositoryContext) string {
	if repository.bare {
		return repository.gitDir
	}
	return repository.workTree
}

func runGitConfigQuery(gitPath string, repository gitRepositoryContext, args ...string) ([]byte, bool, error) {
	gitArgs := []string{"--git-dir=" + repository.gitDir}
	if !repository.bare {
		gitArgs = append(gitArgs, "--work-tree="+repository.workTree)
	}
	gitArgs = append(gitArgs, args...)
	cmd := exec.Command(gitPath, gitArgs...)
	cmd.Dir = gitRepositoryBase(repository)
	cmd.Env = gitAuditEnvironment()
	return gitQueryResult(cmd.Output())
}

// gitQueryResult maps `git config` exit status 1 (key absent) to found=false
// and attaches captured stderr to any other failure.
func gitQueryResult(output []byte, err error) ([]byte, bool, error) {
	if err == nil {
		return output, true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if exitErr.ExitCode() == 1 {
			return nil, false, nil
		}
		if stderr := strings.TrimSpace(string(exitErr.Stderr)); stderr != "" {
			return nil, false, fmt.Errorf("%w: %s", err, stderr)
		}
	}
	return nil, false, err
}

// gitAuditEnvironment keeps the config selectors an ordinary host Git command
// would honor while dropping repository routing, pager, editor, and executable
// lookup variables. Bare GIT_CONFIG is intentionally omitted: it only changes
// `git config`, so preserving it would make this audit inspect a different
// source than the user's later commit/checkout command.
func gitAuditEnvironment() []string {
	var env []string
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		allowed := name == "HOME" || name == "XDG_CONFIG_HOME" ||
			name == "GIT_CONFIG_GLOBAL" || name == "GIT_CONFIG_SYSTEM" ||
			name == "GIT_CONFIG_NOSYSTEM" || name == "GIT_CONFIG_COUNT" ||
			name == "GIT_CONFIG_PARAMETERS" || strings.HasPrefix(name, "GIT_CONFIG_KEY_") ||
			strings.HasPrefix(name, "GIT_CONFIG_VALUE_")
		if allowed {
			env = append(env, entry)
		}
	}
	return append(env, "LC_ALL=C")
}

func gitAuditWritableRoots(workspace string) ([]string, error) {
	workspace = filepath.Clean(workspace)
	realWorkspace, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace for Git hook protection %q: %w", workspace, err)
	}
	roots := []string{realWorkspace}
	// Linux replaces host temp directories with private tmpfs mounts. Seatbelt
	// instead grants writes to the host's temp trees, so a config or hook there
	// remains a persistent host-side planting route on Darwin.
	if runtime.GOOS == "darwin" {
		roots = append(roots, "/private/tmp")
		if temp := os.TempDir(); temp != "" {
			// Canonicalize like the workspace above. Path checks match by
			// filesystem identity either way, but the audit memo fingerprints
			// roots by string, and PrepareConfig contributes this same grant
			// in canonical form after freezing authority paths.
			if real, err := filepath.EvalSymlinks(temp); err == nil {
				temp = real
			}
			roots = append(roots, temp)
		}
	}
	for i, root := range roots {
		if !filepath.IsAbs(root) {
			return nil, fmt.Errorf("Git audit writable path %q is not absolute", root)
		}
		roots[i] = filepath.Clean(root)
	}
	return roots, nil
}

// applyFinalGitPolicy re-audits the immutable repository contexts discovered
// by ParsePreset after every CLI and per-tool Config overlay has been merged
// and normalized. A later WritablePaths grant must not make a global config,
// include, or configured hook target mutable behind the preset's back.
func applyFinalGitPolicy(cfg Config) (Config, error) {
	return applyFinalGitPolicyWithHostWritable(cfg, gitHostWritablePath)
}

func applyFinalGitPolicyWithHostWritable(cfg Config, hostWritable func(string) bool) (Config, error) {
	if cfg.DenyWrite || len(cfg.gitPolicies) == 0 {
		return cfg, nil
	}
	for i := range cfg.gitPolicies {
		policy := &cfg.gitPolicies[i]
		writableRoots, err := gitAuditWritableRootsForConfig(policy.workspace, cfg.WritablePaths, hostWritable)
		if err != nil {
			return Config{}, fmt.Errorf("revalidate workspace Git policy for %q: %w", policy.workspace, err)
		}
		protected := concatStrings(policy.protected, cfg.DenyWritePaths)
		if err := policy.auditHooksAndConfig(protected, writableRoots); err != nil {
			return Config{}, fmt.Errorf("revalidate workspace Git policy for %q after sandbox config merge: %w", policy.workspace, err)
		}
	}
	return cfg, nil
}

func gitAuditWritableRootsForConfig(workspace string, configured []string, hostWritable func(string) bool) ([]string, error) {
	roots, err := gitAuditWritableRoots(workspace)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(roots)+len(configured))
	for _, root := range roots {
		seen[filepath.Clean(root)] = true
	}
	for _, root := range configured {
		root = filepath.Clean(root)
		if !filepath.IsAbs(root) {
			return nil, fmt.Errorf("Git audit writable path %q is not absolute", root)
		}
		if !hostWritable(root) || seen[root] {
			continue
		}
		seen[root] = true
		roots = append(roots, root)
	}
	return roots, nil
}

func rejectWritableGitConfigSources(gitPath string, repository gitRepositoryContext, writableRoots, protected []string, cache *gitAuditQueryCache) error {
	base := gitRepositoryBase(repository)
	selectors, err := gitConfigSelectorPaths(gitPath, base, cache)
	if err != nil {
		return fmt.Errorf("resolve Git config selectors for repository %q: %w", repository.workTree, err)
	}
	configFiles := make([]string, 0, len(selectors))
	for _, selector := range selectors {
		if err := cache.rejectWritablePolicyPath(selector.path, selector.kind, writableRoots, protected); err != nil {
			return fmt.Errorf("repository %q: %w", repository.workTree, err)
		}
		configFiles = append(configFiles, selector.path)
	}

	output, _, err := runGitConfigQuery(gitPath, repository,
		"config", "--includes", "--show-origin", "--name-only", "--null", "--list")
	if err != nil {
		return fmt.Errorf("resolve active Git config origins for repository %q: %w", repository.workTree, err)
	}
	origins, err := parseNULPairs(output, "active Git config origins")
	if err != nil {
		return fmt.Errorf("repository %q: %w", repository.workTree, err)
	}
	for _, pair := range origins {
		originPath, ok := strings.CutPrefix(pair.first, "file:")
		if !ok {
			continue
		}
		originPath, err = resolveGitConfigPath(originPath, base)
		if err != nil {
			return fmt.Errorf("resolve active Git config origin %q: %w", pair.first, err)
		}
		if err := cache.rejectWritablePolicyPath(originPath, "active Git config source", writableRoots, protected); err != nil {
			return fmt.Errorf("repository %q: %w", repository.workTree, err)
		}
		configFiles = append(configFiles, originPath)
	}

	output, found, err := runGitConfigQuery(gitPath, repository,
		"config", "--includes", "--show-origin", "--null", "--path", "--get-regexp", `^include(if\..*)?\.path$`)
	if err != nil {
		return fmt.Errorf("resolve Git config includes for repository %q: %w", repository.workTree, err)
	}
	if found {
		includes, err := parseNULPairs(output, "Git config includes")
		if err != nil {
			return fmt.Errorf("repository %q: %w", repository.workTree, err)
		}
		for _, pair := range includes {
			_, includePath, ok := strings.Cut(pair.second, "\n")
			if !ok || includePath == "" || strings.ContainsAny(includePath, "\r\n") {
				return fmt.Errorf("repository %q: malformed Git config include record", repository.workTree)
			}
			includeBase := base
			if originPath, fileOrigin := strings.CutPrefix(pair.first, "file:"); fileOrigin {
				originPath, err = resolveGitConfigPath(originPath, base)
				if err != nil {
					return fmt.Errorf("resolve Git config include origin %q: %w", pair.first, err)
				}
				includeBase = filepath.Dir(originPath)
			}
			includePath, err = resolveGitConfigPath(includePath, includeBase)
			if err != nil {
				return fmt.Errorf("resolve Git config include path %q: %w", includePath, err)
			}
			if err := cache.rejectWritablePolicyPath(includePath, "Git config include", writableRoots, protected); err != nil {
				return fmt.Errorf("repository %q: %w", repository.workTree, err)
			}
			configFiles = append(configFiles, includePath)
		}
	}
	if err := inspectGitConfigFiles(gitPath, repository, configFiles, writableRoots, protected, cache); err != nil {
		return fmt.Errorf("repository %q: %w", repository.workTree, err)
	}
	return nil
}

type namedGitConfigPath struct {
	kind string
	path string
}

func gitConfigSelectorPaths(gitPath, base string, cache *gitAuditQueryCache) ([]namedGitConfigPath, error) {
	var paths []namedGitConfigPath
	global, globalSet := os.LookupEnv("GIT_CONFIG_GLOBAL")
	if globalSet {
		if global == "" {
			return nil, fmt.Errorf("GIT_CONFIG_GLOBAL is empty")
		}
		path, err := resolveGitConfigPath(global, base)
		if err != nil {
			return nil, err
		}
		paths = append(paths, namedGitConfigPath{kind: "global Git config source", path: path})
	} else {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("resolve home Git config: %w", err)
		}
		if !filepath.IsAbs(home) {
			return nil, fmt.Errorf("home directory %q is not absolute", home)
		}
		paths = append(paths, namedGitConfigPath{kind: "global Git config source", path: filepath.Join(home, ".gitconfig")})
		xdg := os.Getenv("XDG_CONFIG_HOME")
		if xdg == "" {
			xdg = filepath.Join(home, ".config")
		} else if !filepath.IsAbs(xdg) {
			return nil, fmt.Errorf("XDG_CONFIG_HOME %q is not absolute", xdg)
		}
		paths = append(paths, namedGitConfigPath{kind: "global Git config source", path: filepath.Join(xdg, "git", "config")})
	}

	system, systemSet := os.LookupEnv("GIT_CONFIG_SYSTEM")
	if systemSet {
		// Explicit GIT_CONFIG_SYSTEM overrides GIT_CONFIG_NOSYSTEM in Git.
		if system == "" {
			return nil, fmt.Errorf("GIT_CONFIG_SYSTEM is empty")
		}
		path, err := resolveGitConfigPath(system, base)
		if err != nil {
			return nil, err
		}
		paths = append(paths, namedGitConfigPath{kind: "system Git config source", path: path})
	} else {
		noSystem, noSystemSet := os.LookupEnv("GIT_CONFIG_NOSYSTEM")
		if !noSystemSet || !gitConfigBooleanTrue(noSystem) {
			path, err := compiledSystemGitConfigPath(gitPath, cache)
			if err != nil {
				return nil, err
			}
			if path != "" {
				paths = append(paths, namedGitConfigPath{kind: "system Git config source", path: path})
			}
		}
	}
	return paths, nil
}

func compiledSystemGitConfigPath(gitPath string, cache *gitAuditQueryCache) (string, error) {
	output, found, err := cache.do("var\x00"+gitPath, func() ([]byte, bool, error) {
		cmd := exec.Command(gitPath, "var", "GIT_CONFIG_SYSTEM")
		cmd.Dir = string(filepath.Separator)
		cmd.Env = gitFileAuditEnvironment()
		return gitQueryResult(cmd.Output())
	})
	if err != nil {
		return "", fmt.Errorf("resolve compiled system Git config path: %w", err)
	}
	if !found {
		return "", nil
	}
	value := strings.TrimSuffix(string(output), "\n")
	value = strings.TrimSuffix(value, "\r")
	if value == "" || strings.ContainsAny(value, "\x00\r\n") {
		return "", fmt.Errorf("compiled system Git config path is empty or malformed")
	}
	if !filepath.IsAbs(value) {
		return "", fmt.Errorf("compiled system Git config path %q is not absolute", value)
	}
	return filepath.Clean(value), nil
}

func gitConfigBooleanTrue(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	default:
		// Invalid and false values both audit the system selector. Git will
		// reject an invalid value later; auditing conservatively here prevents
		// a missing system file from slipping through first.
		return false
	}
}

func resolveGitConfigPath(path, base string) (string, error) {
	if path == "" || strings.IndexByte(path, 0) >= 0 {
		return "", fmt.Errorf("invalid empty or NUL-containing path")
	}
	path = expandTilde(path)
	if strings.HasPrefix(path, "~") {
		return "", fmt.Errorf("cannot resolve home-relative path %q", path)
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(base, path)
	}
	return filepath.Clean(path), nil
}

type gitConfigPair struct {
	first  string
	second string
}

func parseNULPairs(output []byte, description string) ([]gitConfigPair, error) {
	records, err := parseNULRecords(output, description)
	if err != nil {
		return nil, err
	}
	if len(records)%2 != 0 {
		return nil, fmt.Errorf("%s output has an incomplete record", description)
	}
	pairs := make([]gitConfigPair, 0, len(records)/2)
	for i := 0; i < len(records); i += 2 {
		pairs = append(pairs, gitConfigPair{first: records[i], second: records[i+1]})
	}
	return pairs, nil
}

// inspectGitConfigFiles reads only the hook/include keys from each selected
// file with includes disabled, then follows every include and includeIf path
// itself. This intentionally ignores includeIf conditions: a currently
// inactive file may become active after the user changes branch or worktree,
// so its hook path must be safe before the sandbox can start.
func inspectGitConfigFiles(gitPath string, repository gitRepositoryContext, initial []string, writableRoots, protected []string, cache *gitAuditQueryCache) error {
	queue := append([]string(nil), initial...)
	seen := make(map[string]bool)
	devNullInfo, _ := os.Stat("/dev/null")
	inspected := 0
	for len(queue) > 0 {
		configPath := filepath.Clean(queue[0])
		queue = queue[1:]
		if seen[configPath] {
			continue
		}
		seen[configPath] = true
		inspected++
		if inspected > 256 {
			return fmt.Errorf("Git config include graph exceeds 256 distinct paths")
		}
		if err := cache.rejectWritablePolicyPath(configPath, "Git config source", writableRoots, protected); err != nil {
			return err
		}
		info, err := os.Stat(configPath)
		if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect Git config source %q: %w", configPath, err)
		}
		if devNullInfo != nil && os.SameFile(info, devNullInfo) {
			continue
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("Git config source %q is not a regular file", configPath)
		}
		if hasMultipleLinks(info) {
			return fmt.Errorf("Git config source %q has multiple hard links and cannot be pinned safely", configPath)
		}
		// One query fetches both audited key families; records carry the
		// canonical (lowercased) key name so they dispatch below.
		output, found, err := runGitFileConfigQuery(gitPath, cache, configPath,
			"--path", "--null", "--get-regexp", `^(core\.hookspath|include(if\..*)?\.path)$`)
		if err != nil {
			return fmt.Errorf("inspect hook and include keys in Git config %q: %w", configPath, err)
		}
		if !found {
			continue
		}
		records, err := parseNULRecords(output, "Git config hook and include records")
		if err != nil {
			return fmt.Errorf("Git config %q: %w", configPath, err)
		}
		for _, record := range records {
			name, value, ok := strings.Cut(record, "\n")
			if !ok {
				return fmt.Errorf("Git config %q has a malformed audit record", configPath)
			}
			if name == "core.hookspath" {
				if strings.ContainsAny(value, "\r\n") {
					return fmt.Errorf("Git config %q has a multiline core.hooksPath", configPath)
				}
				hooksPath := value
				if !filepath.IsAbs(hooksPath) {
					hooksPath = filepath.Join(gitRepositoryBase(repository), hooksPath)
				}
				if err := validateConfiguredHooksPath(filepath.Clean(hooksPath), "possible core.hooksPath", writableRoots, protected); err != nil {
					return fmt.Errorf("Git config %q: %w", configPath, err)
				}
				continue
			}
			includePath := value
			if includePath == "" || strings.ContainsAny(includePath, "\r\n") {
				return fmt.Errorf("Git config %q has a malformed include record", configPath)
			}
			includePath, err = resolveGitConfigPath(includePath, filepath.Dir(configPath))
			if err != nil {
				return fmt.Errorf("resolve include in Git config %q: %w", configPath, err)
			}
			if err := cache.rejectWritablePolicyPath(includePath, "Git config include", writableRoots, protected); err != nil {
				return err
			}
			queue = append(queue, includePath)
		}
	}
	return nil
}

// runGitFileConfigQuery reads one config file directly; the result depends
// only on the file and the query, so it is shared through the audit cache when
// several repositories select the same file.
func runGitFileConfigQuery(gitPath string, cache *gitAuditQueryCache, configPath string, args ...string) ([]byte, bool, error) {
	key := strings.Join(append([]string{"file", gitPath, configPath}, args...), "\x00")
	return cache.do(key, func() ([]byte, bool, error) {
		gitArgs := []string{"config", "--file", configPath, "--no-includes"}
		gitArgs = append(gitArgs, args...)
		cmd := exec.Command(gitPath, gitArgs...)
		// An explicit --file query does not need repository discovery. Run from
		// the filesystem root so a deliberately minimal/fake .git entry in a unit
		// fixture (or a damaged worktree in real use) cannot affect direct parsing.
		cmd.Dir = filepath.VolumeName(configPath) + string(filepath.Separator)
		cmd.Env = gitFileAuditEnvironment()
		return gitQueryResult(cmd.Output())
	})
}

func gitFileAuditEnvironment() []string {
	env := []string{"LC_ALL=C"}
	if home, ok := os.LookupEnv("HOME"); ok {
		env = append(env, "HOME="+home)
	}
	return env
}

func parseNULRecords(output []byte, description string) ([]string, error) {
	if len(output) == 0 {
		return nil, nil
	}
	if output[len(output)-1] != 0 {
		return nil, fmt.Errorf("%s output is not NUL terminated", description)
	}
	records := strings.Split(string(output[:len(output)-1]), "\x00")
	for _, record := range records {
		if record == "" {
			return nil, fmt.Errorf("%s output has an empty record", description)
		}
	}
	return records, nil
}

func rejectWritableGitPolicyPath(path, kind string, writableRoots, protected []string) error {
	resolved, err := resolveExistingPathPrefix(path)
	if err != nil {
		return fmt.Errorf("resolve %s %q: %w", kind, path, err)
	}
	for _, writable := range writableRoots {
		if !pathWithinPolicy(path, writable) && !pathWithinPolicy(resolved, writable) {
			continue
		}
		// Only the direct protected route is safe. A writable symlink elsewhere
		// in the workspace that happens to resolve into .git must remain a
		// rejection because the tool can retarget that alias after discovery.
		directPath := normalizeTrustedGitPolicyAlias(path)
		if isWithinAny(directPath, protected) && pathProtectedByGitGuardrail(resolved, protected) {
			return nil
		}
		return fmt.Errorf("%s %q resolves inside writable sandbox path %q and cannot be pinned safely", kind, path, writable)
	}
	return nil
}

func validateConfiguredHooksPath(path, kind string, writableRoots, protected []string) error {
	if err := rejectWritableGitPolicyPath(path, kind, writableRoots, protected); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect %s %q: %w", kind, path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s %q is a symlink and cannot be pinned safely", kind, path)
	}
	// Git documents /dev/null as a way to disable hooks. It is an immutable
	// external device on supported hosts, not a hook directory, and the
	// writable-path check above already rejects any unsafe alias spelling.
	if devNullInfo, statErr := os.Stat("/dev/null"); statErr == nil && os.SameFile(info, devNullInfo) {
		return nil
	}
	if !info.IsDir() {
		return fmt.Errorf("%s %q is not a directory", kind, path)
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return fmt.Errorf("inspect %s directory %q: %w", kind, path, err)
	}
	for _, entry := range entries {
		hookPath := filepath.Join(path, entry.Name())
		hookInfo, err := os.Lstat(hookPath)
		if err != nil {
			return fmt.Errorf("inspect configured Git hook %q: %w", hookPath, err)
		}
		if hookInfo.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("configured Git hook %q is a symlink and cannot be pinned safely", hookPath)
		}
		if hookInfo.Mode().IsRegular() && hasMultipleLinks(hookInfo) {
			return fmt.Errorf("configured Git hook %q has multiple hard links and cannot be pinned safely", hookPath)
		}
	}
	return nil
}

func pathProtectedByGitGuardrail(path string, protected []string) bool {
	for _, parent := range protected {
		if pathWithinPolicy(path, parent) {
			return true
		}
	}
	return false
}
