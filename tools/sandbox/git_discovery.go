package sandbox

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
)

// gitWorkspaceGuardrailPolicy discovers Git repositories rooted anywhere under
// dir and returns the routing entry plus every metadata directory it can reach.
// In whole-tree mode the complete metadata directories are read-only, rather
// than only today's known hook/config leaves: otherwise an attacker can move
// .git aside, create a new one, use config.worktree, or exploit a missing
// protected leaf. Leaf mode pins only the dangerous leaves so ordinary Git
// writes work.
//
// A .git file (linked worktree or submodule) is followed via its "gitdir:"
// pointer. A linked worktree's commondir is followed as well. The routing file,
// per-worktree gitdir, commondir pointer, and common gitdir are all covered.
// Nested repositories are included because their routing entries also sit
// inside the writable workspace.
//
// Symlinked .git routing entries fail closed. Linux bind mounts follow the
// symlink and cannot pin the link itself, so allowing one would let a tool
// replace the routing entry while leaving the resolved target protected.
func gitWorkspaceGuardrailPolicy(dir string, mode gitProtectMode) (gitWorkspacePolicy, error) {
	rawDir := dir
	var err error
	dir, err = canonicalWorkspace(dir)
	if err != nil {
		return gitWorkspacePolicy{}, fmt.Errorf("resolve workspace root %q: %w", rawDir, err)
	}
	var paths []string
	var repositories []gitRepositoryContext
	seen := make(map[string]bool)
	add := func(path string) error {
		real, err := filepath.EvalSymlinks(filepath.Clean(path))
		if err != nil {
			return fmt.Errorf("resolve protected Git path %q: %w", path, err)
		}
		if !seen[real] {
			seen[real] = true
			paths = append(paths, real)
		}
		return nil
	}

	err = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return fmt.Errorf("scan %q: %w", path, walkErr)
		}
		isGitEntry := strings.EqualFold(entry.Name(), ".git")
		if entry.IsDir() && !isGitEntry {
			bare, err := looksLikeBareGitRepository(path)
			if err != nil {
				return err
			}
			if bare {
				if path == filepath.Clean(dir) {
					return fmt.Errorf("working directory %q is a bare Git repository and cannot be made writable safely", path)
				}
				if err := rejectSymlinkedGitMetadata(path); err != nil {
					return err
				}
				if err := add(path); err != nil {
					return err
				}
				repositories = append(repositories, gitRepositoryContext{
					workTree: path,
					gitDir:   path,
					bare:     true,
				})
				return filepath.SkipDir
			}
		}
		if !isGitEntry {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("Git routing entry %q is a symlink and cannot be pinned safely", path)
		}

		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("inspect Git routing entry %q: %w", path, err)
		}
		// A .git routing file (worktree/submodule pointer) is itself a
		// dangerous leaf and is pinned in both modes. The .git directory is
		// pinned whole only in whole-tree mode; leaf mode pins its dangerous
		// leaves after the walk instead.
		if mode == gitProtectWholeTree || !info.IsDir() {
			if err := add(path); err != nil {
				return err
			}
		}

		gitDir := path
		switch {
		case info.IsDir():
			// Do not scan object databases and nested module metadata. Checked-out
			// submodules have their own .git routing file in the worktree and will
			// be found by the outer walk.
		case info.Mode().IsRegular():
			if hasMultipleLinks(info) {
				return fmt.Errorf("Git routing entry %q has multiple hard links and cannot be pinned safely", path)
			}
			// An empty .git file routes nowhere: tools such as uv drop one in
			// cache directories to stop Git discovery. It is already pinned
			// above, so it cannot be turned into a pointer later.
			if info.Size() == 0 {
				return nil
			}
			target, err := readGitPointer(path, "gitdir:")
			if err != nil {
				return fmt.Errorf("read Git routing entry %q: %w", path, err)
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(path), target)
			}
			gitDir = filepath.Clean(target)
		default:
			return fmt.Errorf("Git routing entry %q is neither a directory nor a regular file", path)
		}

		gitDir, err = resolveGitDir(gitDir)
		if err != nil {
			return err
		}
		if err := rejectSymlinkedGitMetadata(gitDir); err != nil {
			return err
		}
		if mode == gitProtectWholeTree {
			if err := add(gitDir); err != nil {
				return err
			}
		}
		repository := gitRepositoryContext{
			workTree: filepath.Dir(path),
			gitDir:   gitDir,
		}

		commonPointer := filepath.Join(gitDir, "commondir")
		commonInfo, err := os.Lstat(commonPointer)
		switch {
		case err == nil:
			if commonInfo.Mode()&os.ModeSymlink != 0 || !commonInfo.Mode().IsRegular() {
				return fmt.Errorf("Git commondir pointer %q is not a regular file", commonPointer)
			}
			if hasMultipleLinks(commonInfo) {
				return fmt.Errorf("Git commondir pointer %q has multiple hard links and cannot be pinned safely", commonPointer)
			}
			common, err := readGitPointer(commonPointer, "")
			if err != nil {
				return fmt.Errorf("read Git commondir pointer %q: %w", commonPointer, err)
			}
			if !filepath.IsAbs(common) {
				common = filepath.Join(gitDir, common)
			}
			common, err = resolveGitDir(filepath.Clean(common))
			if err != nil {
				return err
			}
			if err := rejectSymlinkedGitMetadata(common); err != nil {
				return err
			}
			// The pointer is already beneath the protected per-worktree gitdir,
			// but keeping it explicit documents and tests the routing invariant.
			if err := add(commonPointer); err != nil {
				return err
			}
			if mode == gitProtectWholeTree {
				if err := add(common); err != nil {
					return err
				}
			}
			repository.commonDir = common
		case os.IsNotExist(err):
			// Ordinary repositories and submodule gitdirs have no commondir.
		case err != nil:
			return fmt.Errorf("inspect Git commondir pointer %q: %w", commonPointer, err)
		}
		repositories = append(repositories, repository)

		if info.IsDir() {
			return filepath.SkipDir
		}
		return nil
	})
	if err != nil {
		return gitWorkspacePolicy{}, err
	}
	var writableRoots []string
	if len(repositories) != 0 {
		if writableRoots, err = gitAuditWritableRoots(dir); err != nil {
			return gitWorkspacePolicy{}, err
		}
		if mode != gitProtectWholeTree {
			if err := protectGitLeaves(dir, repositories, writableRoots, mode == gitProtectLeaves, add); err != nil {
				return gitWorkspacePolicy{}, err
			}
		}
	}
	// Drop protected paths already covered by a protected ancestor. Besides
	// keeping profiles small, this prevents a backend from accidentally
	// re-binding a read-only parent writable while pinning a redundant child
	// (for example .git plus .git/modules/sub).
	protected := minimizePaths(paths, nil)
	policy := gitWorkspacePolicy{
		workspace:    filepath.Clean(dir),
		repositories: repositories,
		protected:    protected,
		mode:         mode,
		audited:      &gitAuditMemo{},
	}
	if len(repositories) != 0 {
		if err := policy.auditHooksAndConfig(protected, writableRoots); err != nil {
			return gitWorkspacePolicy{}, err
		}
	}
	return policy, nil
}

type gitRepositoryContext struct {
	workTree string
	gitDir   string
	// commonDir is the resolved common gitdir for a linked-worktree context
	// (empty otherwise). Leaf mode uses it to identify worktree contexts and
	// to whole-pin an external common tree the walk never discovered.
	commonDir string
	bare      bool
}

// protectGitLeaves adds leaf-mode protections for every discovered repository
// context: the dangerous metadata leaves for in-workspace gitdirs (created when
// missing only if materialize is true; otherwise whole-tree pins), whole-tree pins
// for external gitdirs and common trees (parity with whole-tree mode; nothing
// is ever created outside the workspace), and whole-tree pins for the metadata
// subtrees the workspace walk never enters (dormant submodule gitdirs, stale
// or external worktree entries).
func protectGitLeaves(workspace string, repositories []gitRepositoryContext, writableRoots []string, materialize bool, add func(string) error) error {
	gitPath, err := trustedGitExecutable(writableRoots)
	if err != nil {
		return err
	}
	discovered := make(map[string]bool, len(repositories))
	for _, repository := range repositories {
		discovered[repository.gitDir] = true
	}
	workspace = filepath.Clean(workspace)
	for _, repository := range repositories {
		if repository.bare {
			// Bare repositories keep their whole-tree pin from the walk:
			// nothing commits from inside a bare metadata tree.
			continue
		}
		if !PathWithin(repository.gitDir, workspace) {
			// A gitdir outside the workspace (separate-git-dir layouts,
			// worktrees of an external repository) is not writable in the
			// sandbox anyway; keep whole-tree parity so a later writable-path
			// overlay cannot open it, and create nothing outside the
			// workspace.
			if err := add(repository.gitDir); err != nil {
				return err
			}
			if repository.commonDir != "" && !discovered[repository.commonDir] {
				if err := add(repository.commonDir); err != nil {
					return err
				}
			}
			continue
		}
		leaves, fallback, err := gitLeafProtections(repository, gitPath, materialize)
		if err != nil {
			return err
		}
		if fallback {
			if err := add(repository.gitDir); err != nil {
				return err
			}
			continue
		}
		for _, leaf := range leaves {
			if err := add(leaf); err != nil {
				return err
			}
		}
		if err := pinUndiscoveredGitMetadata(repository.gitDir, discovered, add); err != nil {
			return err
		}
		if repository.commonDir != "" && !discovered[repository.commonDir] {
			if err := add(repository.commonDir); err != nil {
				return err
			}
		}
	}
	return nil
}

// errGitLeafUnsafe marks an existing leaf whose shape cannot be pinned safely.
// Unlike a creation failure, it fails policy construction closed rather than
// falling back to a whole-tree pin.
var errGitLeafUnsafe = errors.New("unsafe Git metadata leaf")

// gitLeafProtections returns the dangerous metadata leaves to pin for one
// discovered in-workspace repository context. Only trusted parent setup creates
// missing inert leaves; child setup uses existing leaves without mutation.
// fallback reports that a leaf is unavailable and the caller must whole-pin
// ctx.gitDir instead — never weaker than whole-tree mode.
func gitLeafProtections(ctx gitRepositoryContext, gitPath string, materialize bool) (leaves []string, fallback bool, err error) {
	file, dir := inspectGitLeafFile, inspectGitLeafDir
	if materialize {
		file, dir = ensureGitLeafFile, ensureGitLeafDir
	}
	failure := func(path string, err error) ([]string, bool, error) {
		if !materialize && os.IsNotExist(err) {
			return nil, true, nil
		}
		return gitLeafEnsureFailure(ctx, path, err)
	}
	if ctx.commonDir != "" {
		// A linked worktree's config and hooks live in the common gitdir; git
		// never consults worktrees/<id>/config or hooks. The reverse gitdir
		// pointer is dangerous on its own: a host-side `git worktree repair`
		// writes through it, so a retargetable pointer is a write primitive.
		pointer := filepath.Join(ctx.gitDir, "gitdir")
		info, lerr := os.Lstat(pointer)
		switch {
		case os.IsNotExist(lerr):
			// A registered worktree without its reverse pointer is broken;
			// leaf mode cannot support committing from it.
			return nil, true, nil
		case lerr != nil:
			return nil, false, fmt.Errorf("inspect Git worktree pointer %q: %w", pointer, lerr)
		case info.Mode()&os.ModeSymlink != 0:
			return nil, false, fmt.Errorf("Git worktree pointer %q is a symlink and cannot be pinned safely", pointer)
		case !info.Mode().IsRegular():
			return nil, false, fmt.Errorf("Git worktree pointer %q is not a regular file", pointer)
		case hasMultipleLinks(info):
			return nil, false, fmt.Errorf("Git worktree pointer %q has multiple hard links and cannot be pinned safely", pointer)
		}
		leaves = append(leaves, pointer)
	} else {
		configPath := filepath.Join(ctx.gitDir, "config")
		if err := file(configPath); err != nil {
			return failure(configPath, err)
		}
		leaves = append(leaves, configPath)
		hooksPath := filepath.Join(ctx.gitDir, "hooks")
		if err := dir(hooksPath); err != nil {
			return failure(hooksPath, err)
		}
		leaves = append(leaves, hooksPath)
	}

	configWorktree := filepath.Join(ctx.gitDir, "config.worktree")
	_, lerr := os.Lstat(configWorktree)
	switch {
	case lerr == nil:
		// Shape validation (symlink, hard links, hook/include indirection)
		// already ran in rejectSymlinkedGitMetadata during discovery.
		leaves = append(leaves, configWorktree)
	case os.IsNotExist(lerr):
		if gitWorktreeConfigEnabled(gitPath, ctx) {
			if err := file(configWorktree); err != nil {
				return failure(configWorktree, err)
			}
			leaves = append(leaves, configWorktree)
		}
	default:
		return nil, false, fmt.Errorf("inspect Git worktree config %q: %w", configWorktree, lerr)
	}
	return leaves, false, nil
}

// gitLeafEnsureFailure classifies a leaf materialization error: unsafe shapes
// fail closed, while plain creation failures (a read-only .git, permissions)
// degrade to a whole-tree pin for that repository so the sandbox still starts
// with protection never weaker than whole-tree mode.
func gitLeafEnsureFailure(ctx gitRepositoryContext, path string, err error) ([]string, bool, error) {
	if errors.Is(err, errGitLeafUnsafe) {
		return nil, false, err
	}
	slog.Warn("sandbox_git_leaf_fallback", "gitdir", ctx.gitDir, "path", path, "error", err.Error())
	return nil, true, nil
}

// ensureGitLeafFile creates path as an empty regular file when missing (the
// shape `git init` writes) so the pinned name exists. An existing file is
// revalidated for shapes discovery could have missed in a race.
func ensureGitLeafFile(path string) error {
	handle, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err == nil {
		return handle.Close()
	}
	if !errors.Is(err, fs.ErrExist) {
		return err
	}
	return inspectGitLeafFile(path)
}

func inspectGitLeafFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		return fmt.Errorf("%w: %q is a symlink", errGitLeafUnsafe, path)
	case !info.Mode().IsRegular():
		return fmt.Errorf("%w: %q is not a regular file", errGitLeafUnsafe, path)
	case hasMultipleLinks(info):
		return fmt.Errorf("%w: %q has multiple hard links", errGitLeafUnsafe, path)
	}
	return nil
}

// ensureGitLeafDir creates path as an empty directory when missing so the
// pinned name exists.
func ensureGitLeafDir(path string) error {
	err := os.Mkdir(path, 0o755)
	if err == nil {
		return nil
	}
	if !errors.Is(err, fs.ErrExist) {
		return err
	}
	return inspectGitLeafDir(path)
}

func inspectGitLeafDir(path string) error {
	info, lerr := os.Lstat(path)
	if lerr != nil {
		return lerr
	}
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		return fmt.Errorf("%w: %q is a symlink", errGitLeafUnsafe, path)
	case !info.IsDir():
		return fmt.Errorf("%w: %q is not a directory", errGitLeafUnsafe, path)
	}
	return nil
}

// gitWorktreeConfigEnabled reports whether extensions.worktreeConfig is
// effectively enabled for the repository. Git ignores config.worktree
// entirely when the extension is off, so a missing file only needs a
// reservation when it is on. Errors err toward enabled: creating the inert
// empty file is the safe direction.
func gitWorktreeConfigEnabled(gitPath string, ctx gitRepositoryContext) bool {
	output, found, err := runGitConfigQuery(gitPath, ctx, "config", "--type=bool", "--get", "extensions.worktreeconfig")
	if err != nil {
		return true
	}
	if !found {
		return false
	}
	return strings.TrimSpace(string(output)) == "true"
}

// pinUndiscoveredGitMetadata whole-pins metadata subtrees reachable only from
// inside a leaf-pinned gitdir. The workspace walk never descends into .git,
// so dormant (registered but not checked out) submodule gitdirs under
// modules/ and worktrees/<id> entries whose worktree lives outside the
// workspace would otherwise become writable in leaf mode; the whole-tree pin
// covered them incidentally.
func pinUndiscoveredGitMetadata(gitDir string, discovered map[string]bool, add func(string) error) error {
	modules := filepath.Join(gitDir, "modules")
	info, err := os.Lstat(modules)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("Git modules directory %q is a symlink and cannot be pinned safely", modules)
		}
		if !info.IsDir() {
			break
		}
		err := filepath.WalkDir(modules, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return fmt.Errorf("scan Git modules %q: %w", path, walkErr)
			}
			if path == modules {
				return nil
			}
			if entry.Type()&os.ModeSymlink != 0 {
				return fmt.Errorf("Git modules entry %q is a symlink and cannot be pinned safely", path)
			}
			if !entry.IsDir() {
				return nil
			}
			if discovered[path] {
				// A checked-out submodule gitdir: its own repository context
				// pins its leaves and scans its subtrees.
				return filepath.SkipDir
			}
			bare, err := looksLikeBareGitRepository(path)
			if err != nil {
				return err
			}
			if bare {
				if err := rejectSymlinkedGitMetadata(path); err != nil {
					return err
				}
				if err := add(path); err != nil {
					return err
				}
				return filepath.SkipDir
			}
			// An intermediate component of a slash-named submodule.
			return nil
		})
		if err != nil {
			return err
		}
	case !os.IsNotExist(err):
		return fmt.Errorf("inspect Git modules directory %q: %w", modules, err)
	}

	worktrees := filepath.Join(gitDir, "worktrees")
	entries, err := os.ReadDir(worktrees)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("inspect Git worktrees directory %q: %w", worktrees, err)
	}
	for _, entry := range entries {
		path := filepath.Join(worktrees, entry.Name())
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("Git worktrees entry %q is a symlink and cannot be pinned safely", path)
		}
		if !entry.IsDir() || discovered[path] {
			continue
		}
		if err := rejectSymlinkedGitMetadata(path); err != nil {
			return err
		}
		if err := add(path); err != nil {
			return err
		}
	}
	return nil
}

// trustedGitExecutable resolves PATH without executing it, then accepts only
// the fixed OS Git or a standard Homebrew Git installation on Darwin. The
// latter must use Homebrew's direct bin/git -> Cellar/git/<version>/bin/git
// route, and neither route nor target may be writable by the eventual sandbox.
// Executing the resolved selected Git matters: its compiled system-config path
// and %(prefix) expansion must match the user's next host Git invocation.
func trustedGitExecutable(writableRoots []string) (string, error) {
	const systemGit = "/usr/bin/git"
	selected, err := exec.LookPath("git")
	if err != nil {
		return "", fmt.Errorf("resolve PATH-selected Git executable: %w", err)
	}
	return validateTrustedGitExecutable(selected, systemGit, writableRoots, homebrewGitPrefixes())
}

func validateTrustedGitExecutable(selected, systemGit string, writableRoots, homebrewPrefixes []string) (string, error) {
	if !filepath.IsAbs(selected) {
		return "", fmt.Errorf("PATH-selected Git executable %q is not absolute", selected)
	}
	selected = filepath.Clean(selected)
	systemGit = filepath.Clean(systemGit)
	systemInfo, err := os.Stat(systemGit)
	if err != nil {
		return "", fmt.Errorf("inspect trusted Git executable %q: %w", systemGit, err)
	}
	if !systemInfo.Mode().IsRegular() || systemInfo.Mode()&0o111 == 0 {
		return "", fmt.Errorf("trusted Git executable %q is not an executable regular file", systemGit)
	}
	selectedInfo, err := os.Stat(selected)
	if err != nil {
		return "", fmt.Errorf("inspect PATH-selected Git executable %q: %w", selected, err)
	}
	if os.SameFile(selectedInfo, systemInfo) {
		if symlink, err := firstSymlinkComponent(selected); err != nil {
			return "", fmt.Errorf("inspect PATH-selected Git route %q: %w", selected, err)
		} else if symlink != "" {
			return "", fmt.Errorf("PATH-selected Git route %q traverses symlink %q and cannot be trusted persistently", selected, symlink)
		}
		for _, writable := range writableRoots {
			if pathWithinPolicy(selected, writable) {
				return "", fmt.Errorf("PATH-selected Git route %q is inside writable sandbox path %q", selected, writable)
			}
		}
		real, err := filepath.EvalSymlinks(systemGit)
		if err != nil {
			return "", fmt.Errorf("resolve trusted Git executable %q: %w", systemGit, err)
		}
		for _, writable := range writableRoots {
			if pathWithinPolicy(systemGit, writable) || pathWithinPolicy(real, writable) {
				return "", fmt.Errorf("trusted Git executable %q resolves inside writable sandbox path %q", systemGit, writable)
			}
		}
		return real, nil
	}

	homebrewTarget, supported, err := homebrewGitTarget(selected, homebrewPrefixes)
	if err != nil {
		return "", err
	}
	if !supported {
		return "", fmt.Errorf("PATH-selected Git executable %q does not match trusted OS Git %q or a supported Homebrew installation", selected, systemGit)
	}
	targetInfo, err := os.Lstat(homebrewTarget)
	if err != nil {
		return "", fmt.Errorf("inspect Homebrew Git target %q: %w", homebrewTarget, err)
	}
	if !targetInfo.Mode().IsRegular() || targetInfo.Mode()&0o111 == 0 {
		return "", fmt.Errorf("Homebrew Git target %q is not an executable regular file", homebrewTarget)
	}
	if targetInfo.Mode().Perm()&0o222 != 0 {
		return "", fmt.Errorf("Homebrew Git target %q is writable and cannot be trusted", homebrewTarget)
	}
	if targetInfo.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 {
		return "", fmt.Errorf("Homebrew Git target %q has privilege bits and cannot be trusted", homebrewTarget)
	}
	if hasMultipleLinks(targetInfo) {
		return "", fmt.Errorf("Homebrew Git target %q has multiple hard links and cannot be trusted", homebrewTarget)
	}
	if !os.SameFile(selectedInfo, targetInfo) {
		return "", fmt.Errorf("Homebrew Git route %q changed while it was inspected", selected)
	}
	for _, writable := range writableRoots {
		if pathWithinPolicy(selected, writable) {
			return "", fmt.Errorf("PATH-selected Git route %q is inside writable sandbox path %q", selected, writable)
		}
		if pathWithinPolicy(homebrewTarget, writable) {
			return "", fmt.Errorf("Homebrew Git target %q is inside writable sandbox path %q", homebrewTarget, writable)
		}
	}
	return homebrewTarget, nil
}

func homebrewGitPrefixes() []string {
	if runtime.GOOS != "darwin" {
		return nil
	}
	return []string{"/opt/homebrew", "/usr/local"}
}

func homebrewGitTarget(selected string, prefixes []string) (string, bool, error) {
	for _, prefix := range prefixes {
		prefix = filepath.Clean(prefix)
		if selected != filepath.Join(prefix, "bin", "git") {
			continue
		}
		symlink, err := firstSymlinkComponent(selected)
		if err != nil {
			return "", false, fmt.Errorf("inspect Homebrew Git route %q: %w", selected, err)
		}
		if symlink != selected {
			if symlink == "" {
				return "", false, fmt.Errorf("Homebrew Git route %q is not a direct Cellar symlink", selected)
			}
			return "", false, fmt.Errorf("Homebrew Git route %q traverses unexpected symlink %q", selected, symlink)
		}
		target, err := os.Readlink(selected)
		if err != nil {
			return "", false, fmt.Errorf("read Homebrew Git route %q: %w", selected, err)
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(selected), target)
		}
		target = filepath.Clean(target)
		cellarGit := filepath.Join(prefix, "Cellar", "git")
		rel, err := filepath.Rel(cellarGit, target)
		components := strings.Split(rel, string(filepath.Separator))
		if err != nil || len(components) != 3 || components[0] == "" || components[0] == "." ||
			components[0] == ".." || components[1] != "bin" || components[2] != "git" {
			return "", false, fmt.Errorf("Homebrew Git route %q targets unexpected path %q", selected, target)
		}
		if symlink, err := firstSymlinkComponent(target); err != nil {
			return "", false, fmt.Errorf("inspect Homebrew Git target route %q: %w", target, err)
		} else if symlink != "" {
			return "", false, fmt.Errorf("Homebrew Git target route %q traverses unexpected symlink %q", target, symlink)
		}
		return target, true, nil
	}
	return "", false, nil
}

func firstSymlinkComponent(path string) (string, error) {
	current, components := absolutePathComponents(filepath.Clean(path))
	for _, component := range components {
		current = filepath.Join(current, component)
		info, err := os.Lstat(current)
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return current, nil
		}
	}
	return "", nil
}

// darwinTrustedAliases are the immutable top-level symlinks macOS installs:
// canonical names for the same system trees, never retargetable routes.
var darwinTrustedAliases = map[string]string{
	"/etc": "/private/etc",
	"/tmp": "/private/tmp",
	"/var": "/private/var",
}

// normalizeTrustedGitPolicyAlias accounts only for the immutable top-level
// aliases installed by macOS. Resolving arbitrary workspace symlinks here
// would incorrectly turn a retargetable alias into a protected direct route.
func normalizeTrustedGitPolicyAlias(path string) string {
	for alias, target := range darwinTrustedAliases {
		if !PathWithin(path, alias) {
			continue
		}
		info, err := os.Lstat(alias)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		real, err := filepath.EvalSymlinks(alias)
		if err != nil || filepath.Clean(real) != target {
			continue
		}
		rel, err := filepath.Rel(alias, path)
		if err == nil {
			return filepath.Join(target, rel)
		}
	}
	return path
}

// readGitPointer reads a single-line git pointer file (a .git file's
// "gitdir: <path>" or a worktree's commondir) and returns the path after
// stripping prefix. Pointer files are deliberately strict: extra non-empty
// lines are rejected so an ambiguous routing entry cannot weaken the policy.
func readGitPointer(path, prefix string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	line, rest, _ := strings.Cut(string(data), "\n")
	if strings.TrimSpace(rest) != "" {
		return "", fmt.Errorf("contains more than one non-empty line")
	}
	if prefix != "" {
		var ok bool
		if line, ok = strings.CutPrefix(line, prefix); !ok {
			return "", fmt.Errorf("does not start with %q", prefix)
		}
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return "", fmt.Errorf("contains an empty path")
	}
	return line, nil
}

func resolveGitDir(path string) (string, error) {
	if symlink, err := unsafeGitRoutingSymlink(path); err != nil {
		return "", err
	} else if symlink != "" {
		return "", fmt.Errorf("Git routing path %q traverses symlink %q and cannot be pinned safely", path, symlink)
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("resolve Git metadata directory %q: %w", path, err)
	}
	info, err := os.Stat(real)
	if err != nil {
		return "", fmt.Errorf("inspect Git metadata directory %q: %w", real, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("Git metadata path %q is not a directory", real)
	}
	return filepath.Clean(real), nil
}

// unsafeGitRoutingSymlink reports a symlink traversed by a gitdir/commondir
// pointer. Resolving only the final target is not enough: a merged tool policy
// could make an external link's parent writable and repoint the same routing
// file to unprotected metadata. The only exceptions are macOS's immutable
// top-level aliases, which are canonical names for the same system trees.
func unsafeGitRoutingSymlink(path string) (string, error) {
	path = filepath.Clean(path)
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("Git routing path %q is not absolute", path)
	}
	current, components := absolutePathComponents(path)
	for _, component := range components {
		current = filepath.Join(current, component)
		info, err := os.Lstat(current)
		if os.IsNotExist(err) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("inspect Git routing component %q: %w", current, err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		real, err := filepath.EvalSymlinks(current)
		if err != nil {
			return "", fmt.Errorf("resolve Git routing symlink %q: %w", current, err)
		}
		if darwinTrustedAliases[current] != filepath.Clean(real) {
			return current, nil
		}
	}
	return "", nil
}

// rejectSymlinkedGitMetadata rejects the Git-controlled paths that can select
// executable hooks or configuration. A read-only bind of the gitdir protects
// a symlink inode but follows it for data access, so a writable target would
// remain an escape. Rejecting this uncommon layout is the only portable way to
// fail closed without guessing which external target trees may later become
// writable through a merged tool policy.
func rejectSymlinkedGitMetadata(gitDir string) error {
	for _, name := range []string{"config", "config.worktree", "hooks"} {
		path := filepath.Join(gitDir, name)
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect protected Git metadata %q: %w", path, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("protected Git metadata %q is a symlink and cannot be pinned safely", path)
		}
		if info.Mode().IsRegular() {
			if hasMultipleLinks(info) {
				return fmt.Errorf("protected Git metadata %q has multiple hard links and cannot be pinned safely", path)
			}
			if name == "config" || name == "config.worktree" {
				if err := rejectGitConfigIndirection(path); err != nil {
					return err
				}
			}
		}
		if name != "hooks" || !info.IsDir() {
			continue
		}
		entries, err := os.ReadDir(path)
		if err != nil {
			return fmt.Errorf("inspect protected Git hooks %q: %w", path, err)
		}
		for _, hook := range entries {
			hookPath := filepath.Join(path, hook.Name())
			hookInfo, err := os.Lstat(hookPath)
			if err != nil {
				return fmt.Errorf("inspect protected Git hook %q: %w", hookPath, err)
			}
			if hookInfo.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("protected Git hook %q is a symlink and cannot be pinned safely", hookPath)
			}
			if hookInfo.Mode().IsRegular() && hasMultipleLinks(hookInfo) {
				return fmt.Errorf("protected Git hook %q has multiple hard links and cannot be pinned safely", hookPath)
			}
		}
	}
	return nil
}

// rejectGitConfigIndirection fails closed on repository-local configuration
// that redirects hook discovery or includes another config file. Protecting
// the config inode would not protect a writable hooks/include target selected
// by its existing contents. Resolving Git's full conditional include language
// without invoking repository-aware Git is error-prone, so these uncommon
// layouts must use a tighter non-workspace preset instead.
func rejectGitConfigIndirection(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read protected Git config %q: %w", path, err)
	}
	data = []byte(strings.TrimPrefix(string(data), "\xef\xbb\xbf"))
	section := ""
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			end := strings.IndexByte(line, ']')
			if end < 0 {
				return fmt.Errorf("protected Git config %q has a malformed section header", path)
			}
			name := strings.TrimSpace(line[1:end])
			if cut := strings.IndexAny(name, " \t\""); cut >= 0 {
				name = name[:cut]
			}
			section = strings.ToLower(name)
			continue
		}
		key := line
		if before, _, ok := strings.Cut(key, "="); ok {
			key = before
		} else if fields := strings.Fields(key); len(fields) > 0 {
			key = fields[0]
		}
		key = strings.ToLower(strings.TrimSpace(key))
		switch {
		case section == "core" && key == "hookspath":
			return fmt.Errorf("protected Git config %q sets core.hooksPath, whose target cannot be pinned safely", path)
		case (section == "include" || section == "includeif") && key == "path":
			return fmt.Errorf("protected Git config %q includes another config whose target cannot be pinned safely", path)
		}
	}
	return nil
}

// hasMultipleLinks catches protected config/hook files that also have a
// writable hard-link alias. FileInfo.Sys is platform-specific, so reflection
// keeps this discovery code buildable for unsupported platforms while using
// the Nlink field exposed by both Darwin and Linux stat structures.
func hasMultipleLinks(info fs.FileInfo) bool {
	value := reflect.ValueOf(info.Sys())
	if !value.IsValid() {
		return false
	}
	if value.Kind() == reflect.Pointer {
		if value.IsNil() {
			return false
		}
		value = value.Elem()
	}
	if value.Kind() != reflect.Struct {
		return false
	}
	links := value.FieldByName("Nlink")
	switch links.Kind() {
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return links.Uint() > 1
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return links.Int() > 1
	default:
		return false
	}
}

// looksLikeBareGitRepository recognizes the minimum standard bare-repository
// layout without invoking git (which would load repository-controlled config
// before containment exists). Treating every complete candidate layout as bare
// is deliberately conservative: Git accepts several boolean spellings and
// config includes, so hand-parsing only core.bare=true would miss valid repos.
func looksLikeBareGitRepository(dir string) (bool, error) {
	for _, name := range []string{"objects", "refs"} {
		info, err := os.Stat(filepath.Join(dir, name))
		if os.IsNotExist(err) || (err == nil && !info.IsDir()) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("inspect possible bare Git repository %q: %w", dir, err)
		}
	}
	for _, name := range []string{"HEAD", "config"} {
		info, err := os.Stat(filepath.Join(dir, name))
		if os.IsNotExist(err) || (err == nil && !info.Mode().IsRegular()) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("inspect possible bare Git repository %q: %w", dir, err)
		}
	}
	return true, nil
}
