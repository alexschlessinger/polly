package sandbox

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// PathWithin reports whether path lexically equals parent or lies beneath it.
// Both arguments must already be clean absolute paths; no symlinks are
// resolved. A relative result that is itself absolute (a different volume on
// Windows) is outside.
func PathWithin(path, parent string) bool {
	rel, err := filepath.Rel(parent, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// isWithinAny reports whether path lexically equals or lies beneath any root.
func isWithinAny(path string, roots []string) bool {
	for _, root := range roots {
		if PathWithin(path, root) {
			return true
		}
	}
	return false
}

// minimizePaths drops every path lexically covered by another entry, keeping
// input order. Entries in nonCovering may be kept but never cover others.
func minimizePaths(paths []string, nonCovering map[string]bool) []string {
	kept := make([]string, 0, len(paths))
	for _, path := range paths {
		covered := false
		for _, parent := range paths {
			if parent != path && !nonCovering[parent] && PathWithin(path, parent) {
				covered = true
				break
			}
		}
		if !covered {
			kept = append(kept, path)
		}
	}
	return kept
}

// pathEqualsAny reports whether path lexically equals one of roots.
func pathEqualsAny(path string, roots []string) bool {
	path = filepath.Clean(path)
	for _, root := range roots {
		if path == filepath.Clean(root) {
			return true
		}
	}
	return false
}

// pathDepth counts the separators in the cleaned path, so a parent always
// sorts before its descendants.
func pathDepth(path string) int {
	return strings.Count(filepath.Clean(path), string(filepath.Separator))
}

// comparePathDepth orders shallower paths first and equal depths lexically,
// so parent mounts are installed before their descendants deterministically.
func comparePathDepth(a, b string) int {
	if c := cmp.Compare(pathDepth(a), pathDepth(b)); c != 0 {
		return c
	}
	return strings.Compare(a, b)
}

// minimizeGrants is minimizePaths for grants: a grant covered by another is
// kept when a boundary lies strictly inside the covering grant and at or
// above the covered one, since the covered grant is what re-opens the tree
// the boundary hides.
func minimizeGrants(grants, boundaries []string, nonCovering map[string]bool) []string {
	kept := make([]string, 0, len(grants))
	for _, path := range grants {
		covered := false
		for _, parent := range grants {
			if parent == path || nonCovering[parent] || !PathWithin(path, parent) {
				continue
			}
			if boundaryBetween(path, parent, boundaries) {
				continue
			}
			covered = true
			break
		}
		if !covered {
			kept = append(kept, path)
		}
	}
	return kept
}

// boundaryBetween reports whether a boundary lies strictly inside parent and
// at or above path. A boundary equal to parent ties with it, which a grant
// wins for reads, so it hides nothing the inner grant would have to re-open.
func boundaryBetween(path, parent string, boundaries []string) bool {
	for _, boundary := range boundaries {
		if boundary != parent && PathWithin(boundary, parent) && PathWithin(path, boundary) {
			return true
		}
	}
	return false
}

// resolveExistingPathPrefix resolves symlinks component by component while
// preserving missing trailing entries. Reading link targets directly matters
// for a dangling external link into the workspace: EvalSymlinks alone loses
// that target precisely until a sandboxed tool creates it.
func resolveExistingPathPrefix(path string) (string, error) {
	return resolveExistingPathPrefixObserved(path, nil)
}

// ResolveExistingPathPrefix resolves symlinks along the absolute path the way
// the kernel would, resolving as far as the deepest existing component and
// appending the rest lexically. It yields the spelling a policy check and a
// subsequent no-follow open must agree on for a path that may not exist yet.
func ResolveExistingPathPrefix(path string) (string, error) {
	return resolveExistingPathPrefix(path)
}

// resolveExistingPathPrefixObserved is resolveExistingPathPrefix with a hook
// for every candidate reached during traversal. Symlink targets are processed
// component by component so that dot-dot entries apply after earlier symlinks,
// matching kernel path resolution rather than lexical filepath.Clean behavior.
func resolveExistingPathPrefixObserved(path string, observe func(string) error) (string, error) {
	resolved, _, _, err := resolveExistingPathPrefixDetail(path, observe, false)
	return resolved, err
}

func finishIdentityChain(root string, forward []os.FileInfo) []os.FileInfo {
	chain := make([]os.FileInfo, 0, len(forward)+1)
	for i := len(forward) - 1; i >= 0; i-- {
		chain = append(chain, forward[i])
	}
	if rootInfo, err := os.Stat(root); err == nil {
		chain = append(chain, rootInfo)
	}
	return chain
}

// resolveExistingPathPrefixDetail implements resolveExistingPathPrefixObserved.
// When collectChain is true and path resolves with no symlinks to itself, it
// also returns the ancestor identity chain collected from the single Lstat walk
// (deepest first, matching ancestorIdentityChain), avoiding a second Stat pass.
func resolveExistingPathPrefixDetail(path string, observe func(string) error, collectChain bool) (string, []os.FileInfo, bool, error) {
	path = filepath.Clean(path)
	if !filepath.IsAbs(path) {
		return "", nil, false, fmt.Errorf("path %q is not absolute", path)
	}
	root, pending := absolutePathComponents(path)
	resolved := root
	symlinks := 0
	var forward []os.FileInfo
	if collectChain {
		forward = make([]os.FileInfo, 0, len(pending)+1)
	}
	for len(pending) > 0 {
		component := pending[0]
		pending = pending[1:]
		if component == ".." {
			resolved = filepath.Dir(resolved)
			collectChain = false
			continue
		}
		candidate := filepath.Join(resolved, component)
		if observe != nil {
			if err := observe(candidate); err != nil {
				return "", nil, false, err
			}
		}
		info, err := os.Lstat(candidate)
		if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
			resolved = candidate
			for _, trailing := range pending {
				if trailing == ".." {
					resolved = filepath.Dir(resolved)
					collectChain = false
					continue
				}
				resolved = filepath.Join(resolved, trailing)
				if observe != nil {
					if err := observe(resolved); err != nil {
						return "", nil, false, err
					}
				}
			}
			final := filepath.Clean(resolved)
			if collectChain && symlinks == 0 && final == path {
				return final, finishIdentityChain(root, forward), true, nil
			}
			return final, nil, false, nil
		}
		if err != nil {
			return "", nil, false, err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			resolved = candidate
			if collectChain && symlinks == 0 {
				forward = append(forward, info)
			}
			continue
		}
		symlinks++
		forward = nil
		if symlinks > 255 {
			return "", nil, false, fmt.Errorf("too many symlinks while resolving %q", path)
		}
		target, err := os.Readlink(candidate)
		if err != nil {
			return "", nil, false, err
		}
		targetRoot, targetComponents := absolutePathComponents(target)
		if filepath.IsAbs(target) {
			resolved = targetRoot
		} else {
			resolved = filepath.Dir(candidate)
		}
		pending = append(targetComponents, pending...)
	}
	final := filepath.Clean(resolved)
	if collectChain && symlinks == 0 && final == path {
		return final, finishIdentityChain(root, forward), true, nil
	}
	return final, nil, false, nil
}

func absolutePathComponents(path string) (string, []string) {
	volume := filepath.VolumeName(path)
	root := volume + string(filepath.Separator)
	rel := strings.TrimPrefix(path, root)
	components := strings.Split(rel, string(filepath.Separator))
	filtered := components[:0]
	for _, component := range components {
		if component != "" && component != "." {
			filtered = append(filtered, component)
		}
	}
	return root, filtered
}

func pathWithinPolicy(path, parent string) bool {
	if PathWithin(path, parent) {
		return true
	}
	parentInfo, err := os.Stat(filepath.Clean(parent))
	if err != nil {
		return false
	}
	if existingAncestorHasIdentity(path, parentInfo) {
		return true
	}
	// Resolve an existing symlink prefix as well. This catches a missing path
	// reached through an external symlink into the workspace, while SameFile
	// makes case-varied spellings work only on filesystems that actually alias
	// those names (for example default APFS, but not a case-sensitive volume).
	resolved, err := resolveExistingPathPrefix(path)
	return err == nil && resolved != filepath.Clean(path) && existingAncestorHasIdentity(resolved, parentInfo)
}

func existingAncestorHasIdentity(path string, parentInfo fs.FileInfo) bool {
	current := filepath.Clean(path)
	for {
		info, err := os.Stat(current)
		if err == nil {
			if os.SameFile(info, parentInfo) {
				return true
			}
		} else if !os.IsNotExist(err) && !errors.Is(err, syscall.ENOTDIR) {
			return false
		}
		parent := filepath.Dir(current)
		if parent == current {
			return false
		}
		current = parent
	}
}
