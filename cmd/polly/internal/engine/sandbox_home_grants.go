package engine

import (
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"os"
	"path/filepath"

	"github.com/alexschlessinger/pollytool/skills"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

// homeReadGrants lists the read-only grants the CLI adds on top of the
// preset's toolchain grants: the skill directories in use, the default skill
// directory, the remote skill cache, the attachment cache, and every
// --readpath. Automatic entries are kept only when they exist inside the home
// directory, the only place a grant is needed, and no operator or session-private
// denial covers their lexical or canonical route. Explicit --readpath entries
// pass through verbatim so PrepareConfig reports them as the user spelled them.
func HomeReadGrants(config *appconfig.Config, skillRoots []string, privatePaths ...string) []string {
	candidates := append([]string(nil), skillRoots...)
	if dir, found, err := skills.DefaultDir(); err == nil && found {
		candidates = append(candidates, dir)
	}
	if dir, err := skills.CacheDir(); err == nil {
		candidates = append(candidates, dir)
	}
	if dir, err := turnui.AttachmentCachePath(); err == nil {
		candidates = append(candidates, dir)
	}
	grants := automaticHomeReadGrants(config, candidates, privatePaths...)
	if config != nil {
		grants = append(grants, config.ReadPaths...)
	}
	return grants
}

func automaticHomeReadGrants(config *appconfig.Config, candidates []string, privatePaths ...string) []string {
	denied := append([]string(nil), privatePaths...)
	if config != nil {
		denied = append(denied, config.DenyPaths...)
	}
	var grants []string
	for _, candidate := range sandbox.ExistingHomeGrants(candidates) {
		// Check denials without grants, so a convenience grant cannot exempt
		// itself from a mask. Explicit --readpath entries remain the user's choice.
		if !sandbox.DeniedBy(denied, candidate) {
			grants = append(grants, candidate)
		}
	}
	return grants
}

// prepareProjectSkillGrants freezes only winning automatic skills. Their
// prepared identities must reach the final sandbox config intact: turning them
// back into lexical roots would authorize a symlink's new target at startup.
func PrepareProjectSkillGrants(config *appconfig.Config, catalog *skills.Catalog, policy *projectSkillPolicy, privatePaths []string) (map[*skills.Skill]sandbox.Config, error) {
	if policy == nil || catalog == nil || config.NoSandbox {
		return nil, nil
	}
	grants := make(map[*skills.Skill]sandbox.Config)
	for _, skill := range catalog.List() {
		if !policy.skills[skill] {
			continue
		}
		// Even an empty entry withholds this root from legacy lexical granting.
		grants[skill] = sandbox.Config{}
		paths := automaticHomeReadGrants(config, []string{skill.RootDir}, privatePaths...)
		if len(paths) == 0 {
			continue
		}
		prepared, err := sandbox.PrepareConfig(sandbox.Config{ReadPaths: paths})
		if err != nil {
			return nil, fmt.Errorf("prepare project skill %s: %w", skill.Name, err)
		}
		if !policy.Allow(skill.RootDir) {
			return nil, fmt.Errorf("project skill %s root is no longer allowed", skill.Name)
		}
		for _, path := range prepared.ReadPaths {
			// Validate the actual frozen target, not just the lexical alias,
			// which could have been restored after grant preparation.
			pinned := *skill
			pinned.RootDir = path
			if _, err := pinned.ResolvePath("."); err != nil {
				return nil, fmt.Errorf("project skill %s root changed: %w", skill.Name, err)
			}
			if !policy.Allow(path) || len(automaticHomeReadGrants(config, []string{path}, privatePaths...)) == 0 {
				return nil, fmt.Errorf("project skill %s frozen root is no longer allowed", skill.Name)
			}
		}
		grants[skill] = prepared
	}
	return grants, nil
}

// skillCatalogRoots names the root directory of every discovered skill.
func SkillCatalogRoots(result *SkillCatalogResult) []string {
	if result == nil || result.Catalog == nil {
		return nil
	}
	var roots []string
	for _, skill := range result.Catalog.List() {
		if skill != nil && skill.RootDir != "" {
			roots = append(roots, skill.RootDir)
		}
	}
	return roots
}

// exposeWorkingDirectory keeps the working directory readable when no grant
// covers it, so read-only and base presets still see the project inside a
// private home. A working directory at or above the home directory is left
// alone: exposing it would re-open the whole home. A working directory that
// an explicit denial covers (--denypath, the session's private paths) is
// left alone too, with a warning: the operator's mask wins over the
// convenience grant. A working directory that cannot be resolved (deleted
// under polly, say) gets no grant and a warning rather than silence.
func exposeWorkingDirectory(cfg sandbox.Config, warnings *broadWritablePathWarner, quiet bool) (sandbox.Config, error) {
	cwd, err := os.Getwd()
	if err == nil {
		cwd, err = filepath.EvalSymlinks(cwd)
	}
	if err != nil {
		if warnings != nil && !quiet {
			warnings.emit("unresolved-cwd", "working directory cannot be resolved ("+err.Error()+"), so sandboxed tools may not see the project; run polly from an existing directory or grant paths with --readpath")
		}
		return cfg, nil
	}
	cwd = filepath.Clean(cwd)
	if home, err := os.UserHomeDir(); err == nil {
		if home = CanonicalWarningPath(home); home != "" && sandbox.PathWithin(home, cwd) {
			if warnings != nil && !quiet && cfg.PrivateHome {
				warnings.emit(cwd, "working directory "+cwd+" is your home directory or above it; sandboxed tools only see granted paths there, so run polly from a project directory or grant paths with --readpath")
			}
			return cfg, nil
		}
	}
	// Ask the policy itself: a cwd already readable through a grant, or outside
	// every private root, needs nothing. A temp-only write grant does not count,
	// since the temp root is private and a home under it stays hidden.
	if sandbox.ReadAllowed(cfg, cwd) == nil {
		return cfg, nil
	}
	if err := sandbox.ReadMasked(cfg, cwd); err != nil {
		if warnings != nil && !quiet {
			warnings.emit("denied-cwd:"+cwd, "working directory "+cwd+" is inside a denied path, so sandboxed tools cannot read it; run polly elsewhere or drop the --denypath/POLLYTOOL_DENYPATHS entry that covers it")
		}
		return cfg, nil
	}
	return sandbox.ExposeReadOnlyPaths(cfg, cwd)
}

// exposeCheckoutGit keeps the Git metadata of a linked worktree or
// submodule readable when the working directory is its checkout: the .git
// file there routes to a gitdir, and for a linked worktree a common
// directory, in another checkout, often inside the private home, and no Git
// command works without them. A main checkout reads its own .git as part of
// the working directory, and swarm members are granted theirs, so this only
// gives the parent's tools the same. An empty .git file routes nowhere and
// is left alone; routing a denied path masks, or that cannot be pinned,
// gets a warning and no grant.
func exposeCheckoutGit(cfg sandbox.Config, warnings *broadWritablePathWarner, quiet bool) sandbox.Config {
	cwd, err := os.Getwd()
	if err == nil {
		cwd, err = filepath.EvalSymlinks(cwd)
	}
	if err != nil {
		return cfg
	}
	info, err := os.Lstat(filepath.Join(cwd, ".git"))
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return cfg
	}
	exposed, err := sandbox.ExposeCheckoutGit(cfg, cwd)
	if err != nil {
		if warnings != nil && !quiet {
			warnings.emit("checkout-git:"+cwd, "the Git metadata of "+cwd+" is not readable to sandboxed tools, so Git fails there: "+err.Error())
		}
		return cfg
	}
	return exposed
}
