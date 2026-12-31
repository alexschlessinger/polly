package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// PresetNames lists the valid components of a sandbox preset spec, for help
// text and error messages.
var PresetNames = []string{"default", "base", "readonly", "workspace", "git", "net", "ssh", "sshkeys", "rex", "private-home"}

// DefaultPresetSpec is what the "default" preset name stands for: the policy
// a workspace usually wants, and the one a caller gets by asking for a
// sandbox without naming a preset.
const DefaultPresetSpec = "workspace+net+git"

// gitProtectMode selects how the workspace preset protects discovered Git
// metadata: the whole metadata tree read-only (the historical default), or
// only the leaves that can select host-executed hooks or configuration, so
// ordinary Git write operations (commit, rebase, fetch) work in the sandbox.
type gitProtectMode int

const (
	gitProtectWholeTree gitProtectMode = iota
	gitProtectLeaves
	// Child policy resolution may only pin existing leaves, never create them.
	gitProtectExistingLeaves
)

// ParsePreset builds a Config from a preset spec: one or more preset names
// joined with "+" (e.g. "workspace+net+git"). Components merge onto the base
// config, so every spec keeps temp-dir writes unless readonly denies them.
//
//	default   — workspace+net+git, the policy a workspace usually wants
//	base      — the starting point: temp-dir writes only, no network
//	readonly  — deny all writes, including temp (analysis only)
//	workspace — the working directory is writable, with every discovered Git
//	            metadata directory carved back out as read-only so a sandboxed
//	            tool can't replace repository routing or plant host-side hooks;
//	            broad home-directory, filesystem-root, mounted-volume-root, and
//	            platform-private-root workspaces are rejected
//	git       — with workspace: pin only the dangerous Git metadata leaves
//	            (config, config.worktree, hooks, routing and worktree
//	            pointers) instead of whole metadata trees, so commit, rebase,
//	            and fetch work inside the sandbox; requires workspace
//	net       — allow outbound network
//	ssh       — agent-based SSH: pass SSH_AUTH_SOCK through, allow connecting
//	            to exactly that socket, and exempt ~/.ssh/config and
//	            ~/.ssh/known_hosts from the credential deny list; private
//	            keys stay masked and ~/.ssh stays unwritable
//	sshkeys   — exempt all of ~/.ssh from the credential deny list, private
//	            keys included, for agentless setups; writes stay denied
//	rex       — expose the live local Rex server Unix socket and pass
//	            REX_SESSION, REX_BLOCK, and REX_RUNTIME_DIR through; never
//	            enabled by default
//
// An empty spec is the base config. Unknown names error so a typo fails
// closed instead of silently running with a different policy. Every spec
// with private-home carries HomeToolchainGrants, so Git configuration and
// install prefixes of PATH entries remain readable in that stricter mode.
//
// Components are collected before any policy is materialized: Config merging
// is monotonic and cannot remove an earlier entry, so the workspace Git
// policy must be built exactly once with the final protection mode. This also
// makes component order irrelevant ("git+workspace" == "workspace+git").
func ParsePreset(spec string) (Config, error) {
	return parsePresetAtRoot(spec, "")
}

// parsePresetAtAbsoluteRoot resolves workspace authority against root, never the
// process working directory. Like ParsePreset it may materialize Git guards;
// use ValidatePreset for syntax-only validation.
func parsePresetAtAbsoluteRoot(spec, root string) (Config, error) {
	if !filepath.IsAbs(root) {
		return Config{}, fmt.Errorf("sandbox preset root must be absolute")
	}
	return parsePresetAtRoot(spec, root)
}

// ValidatePreset checks preset names and combinations without consulting or
// modifying the filesystem, environment, or process working directory.
// An empty spec denotes base, as it does in ParsePreset.
func ValidatePreset(spec string) error {
	_, err := presetParts(spec)
	return err
}

func presetParts(spec string) ([]string, error) {
	if strings.TrimSpace(spec) == "" {
		return nil, nil
	}
	parts := strings.Split(spec, "+")
	var workspace, git bool
	for i, part := range parts {
		part = strings.TrimSpace(part)
		if !slices.Contains(PresetNames, part) {
			return nil, fmt.Errorf("unknown sandbox preset %q (valid: %s, joined with +)", part, strings.Join(PresetNames, ", "))
		}
		parts[i] = part
		workspace = workspace || part == "workspace" || part == "default"
		git = git || part == "git" || part == "default"
	}
	if git && !workspace {
		return nil, fmt.Errorf("sandbox preset %q requires %q (e.g. workspace+git): it selects how workspace Git metadata is protected", "git", "workspace")
	}
	return parts, nil
}

// ParseChildPresetAtRoot resolves a child preset without modifying Git metadata.
// Existing guards retain workspace+git's metadata-write permissions. If an inert
// guard is missing, the whole metadata tree is protected instead of creating it:
// inherited grants and later presets may deny those writes, or policy resolution
// may fail. Presets that do not include workspace deny writes to root so a
// checkout living under host temp cannot inherit temp write access. Trusted
// parent setup can still materialize guards with parsePresetAtAbsoluteRoot.
func ParseChildPresetAtRoot(spec, root string) (Config, error) {
	if !filepath.IsAbs(root) {
		return Config{}, fmt.Errorf("sandbox preset root must be absolute")
	}
	return parsePresetWithGitMode(spec, root, gitProtectExistingLeaves)
}

func parsePresetAtRoot(spec, root string) (Config, error) {
	return parsePresetWithGitMode(spec, root, gitProtectLeaves)
}

func parsePresetWithGitMode(spec, root string, leafMode gitProtectMode) (Config, error) {
	parts, err := presetParts(spec)
	if err != nil {
		return Config{}, err
	}
	cfg := DefaultConfig()
	var workspaceSelected, gitSelected bool
	for _, part := range parts {
		switch part {
		case "base":
			// the starting point; nothing to add
		case "default":
			// The spelling of DefaultPresetSpec, expanded here so one name
			// tracks the policy rather than repeating its parts.
			workspaceSelected, gitSelected = true, true
			cfg.AllowNetwork = true
		case "private-home":
			cfg.PrivateHome = true
		case "readonly":
			cfg.DenyWrite = true
		case "net":
			cfg.AllowNetwork = true
		case "workspace":
			workspaceSelected = true
		case "git":
			gitSelected = true
		case "ssh":
			cfg.ReadPaths = append(cfg.ReadPaths, "~/.ssh/config", "~/.ssh/known_hosts")
			// Passing the name through is harmless when the variable is unset;
			// the socket grant itself requires a live socket at construction.
			cfg.PassEnv = append(cfg.PassEnv, "SSH_AUTH_SOCK")
			if sock := os.Getenv("SSH_AUTH_SOCK"); sock != "" && filepath.IsAbs(sock) {
				// A relative value is skipped: normalization would cwd-join it
				// into an unintended grant.
				cfg.AllowUnixSockets = append(cfg.AllowUnixSockets, sock)
			}
		case "sshkeys":
			cfg.ReadPaths = append(cfg.ReadPaths, "~/.ssh")
		case "rex":
			// Passing the ambient Rex identifiers through is harmless when
			// unset; the Unix socket grant itself requires a live socket at
			// construction time so missing paths never activate later.
			cfg.PassEnv = append(cfg.PassEnv, "REX_SESSION", "REX_BLOCK", "REX_RUNTIME_DIR")
			if sock := resolveRexSocketPath(); sock != "" {
				cfg.AllowUnixSockets = append(cfg.AllowUnixSockets, sock)
			}
		}
	}
	if cfg.PrivateHome {
		cfg.ReadPaths = append(cfg.ReadPaths, HomeToolchainGrants()...)
	}
	if workspaceSelected {
		name := "workspace"
		mode := gitProtectWholeTree
		// Under a global write denial the mode is irrelevant, and whole-tree
		// protection avoids the leaf materializer creating files in .git for
		// a sandbox that cannot write anything anyway.
		if gitSelected && !cfg.DenyWrite {
			name = "workspace+git"
			mode = leafMode
		}
		if root == "" {
			root, err = os.Getwd()
			if err != nil {
				return Config{}, fmt.Errorf("sandbox preset %q: resolve working directory: %w", name, err)
			}
		}
		workspace, err := canonicalWorkspace(root)
		if err != nil {
			return Config{}, fmt.Errorf("sandbox preset %q: canonicalize working directory %q: %w", name, root, err)
		}
		if err := rejectBroadWorkspace(workspace); err != nil {
			return Config{}, fmt.Errorf("sandbox preset %q: %w", name, err)
		}
		gitPolicy, err := gitWorkspaceGuardrailPolicy(workspace, mode)
		if err != nil {
			return Config{}, fmt.Errorf("sandbox preset %q: protect Git metadata: %w", name, err)
		}
		cfg.WritablePaths = append(cfg.WritablePaths, workspace)
		cfg.DenyWritePaths = append(cfg.DenyWritePaths, gitPolicy.protected...)
		if len(gitPolicy.repositories) != 0 {
			cfg.gitPolicies = append(cfg.gitPolicies, gitPolicy)
		}
	} else if leafMode == gitProtectExistingLeaves && root != "" {
		// A child preset without workspace cannot acquire workspace writes
		// through the implicit host-temp grant when a checkout lives under /tmp.
		cfg.DenyWritePaths = append(cfg.DenyWritePaths, root)
	}
	return cfg, nil
}

// CheckWorkspaceRoot verifies that dir names a bounded project directory.
// Hosts that capture complete directory trees can apply the same boundary
// as the workspace preset without constructing a process sandbox.
func CheckWorkspaceRoot(dir string) error { return rejectBroadWorkspace(dir) }

// rejectBroadWorkspace keeps the recursive Git metadata discovery pass bounded.
// A home directory commonly contains OS-protected descendants that cannot be
// scanned, and accepting a partial scan would leave undiscovered repositories
// writable. Filesystem, mounted-volume, and platform-private roots have the
// same safety problem at a larger scale.
func rejectBroadWorkspace(dir string) error {
	rawDir := dir
	var err error
	dir, err = canonicalWorkspace(dir)
	if err != nil {
		return fmt.Errorf("resolve candidate workspace %q: %w", rawDir, err)
	}
	if filepath.IsAbs(dir) && filepath.Dir(dir) == dir {
		return broadWorkspaceError(dir, "filesystem root")
	}

	if home, homeErr := os.UserHomeDir(); homeErr == nil && home != "" {
		home = filepath.Clean(home)
		if dir == home {
			return broadWorkspaceError(dir, "home directory")
		}
		dirInfo, dirErr := os.Stat(dir)
		homeInfo, homeErr := os.Stat(home)
		if dirErr == nil && homeErr == nil && os.SameFile(dirInfo, homeInfo) {
			return broadWorkspaceError(dir, "home directory")
		}
	}
	return rejectPlatformBroadWorkspace(dir)
}

func canonicalWorkspace(dir string) (string, error) {
	dir = filepath.Clean(dir)
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("workspace path %q is not absolute", dir)
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(real)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("workspace path %q is not a directory", real)
	}
	return filepath.Clean(real), nil
}

func broadWorkspaceError(dir, kind string) error {
	return fmt.Errorf("refusing to make the %s %q a writable workspace: Git metadata protection requires a bounded project directory; cd into a project directory or use --sandbox base", kind, dir)
}

// GitMetadataReadOnly reports whether a workspace Git policy in this config
// pins whole metadata trees (the workspace preset without the git component),
// meaning ordinary Git write operations such as commit fail inside the
// sandbox. Callers use it to say so up front instead of surfacing EPERM.
func (c Config) GitMetadataReadOnly() bool {
	for _, policy := range c.gitPolicies {
		if len(policy.repositories) != 0 && policy.mode == gitProtectWholeTree {
			return true
		}
	}
	return false
}
