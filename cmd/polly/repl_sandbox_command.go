package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/sandboxprofile"
	"github.com/alexschlessinger/pollytool/internal/envstorage"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

const sandboxCommandUsage = "usage: /sandbox [show] | storage | clean caches | reset environment | try [command] | allow read|write <path> | allow env NAME=VALUE | allow passenv NAME [--members] | forget <n|path|NAME|all>"

// replSandboxCommand implements /sandbox: show the workspace's sandbox
// profile, try a command to see what the sandbox denies it, allow an item
// into the profile, or forget items from it. A change is judged by the rules
// the profile loads under, applied to this session at once, and saved to the
// profile file; other open sessions pick it up when they next open. The
// model cannot run slash commands; /sandbox-init can separately prepare owned
// storage.
func replSandboxCommand(ctx *replCommandContext, args []string) replCommandResult {
	var lines []string
	switch {
	case len(args) == 1 || len(args) == 2 && args[1] == "show":
		lines = append([]string{"sandbox (this launch): " + sandboxPostureForContext(ctx).settingString()}, sandboxProfileShow(ctx)...)
	case args[1] == "try":
		lines = sandboxTryCommand(ctx)
	case args[1] == "allow":
		lines = []string{sandboxProfileAllow(ctx, args[2:])}
	case args[1] == "forget":
		lines = []string{sandboxProfileForget(ctx, args[2:])}
	case args[1] == "storage" || args[1] == "clean" || args[1] == "reset":
		return replCommandResult{err: sandboxStorageCommand(ctx, args[1:])}
	default:
		lines = []string{sandboxCommandUsage}
	}
	return replCommandResult{err: ctx.replyLines(lines)}
}

// sandboxCommandBusySafe lets /sandbox show the profile mid-turn while a
// change queues behind the turn, like /add-dir.
func sandboxCommandBusySafe(args []string) bool {
	return len(args) == 1 || len(args) == 2 && args[1] == "show"
}

func completeSandboxCommand(ctx *replCommandContext, fields []string, prefix string) []string {
	switch completionArgPos(fields, prefix) {
	case 1:
		return matchingWords([]string{"show", "storage", "clean", "reset", "try", "allow", "forget"}, prefix)
	case 2:
		switch fields[1] {
		case "clean":
			return matchingWords([]string{"caches"}, prefix)
		case "reset":
			return matchingWords([]string{"environment"}, prefix)
		case "allow":
			return matchingWords([]string{sandboxprofile.KindRead, sandboxprofile.KindWrite, sandboxprofile.KindEnv, sandboxprofile.KindPassEnv}, prefix)
		case "forget":
			words := []string{"all"}
			if profile, _ := sandboxProfileFor(ctx); profile != nil {
				for i := range profile.Listed() {
					words = append(words, strconv.Itoa(i+1))
				}
			}
			return matchingWords(words, prefix)
		}
	}
	return nil
}

// sandboxProfileFor returns the session's profile, or why it has none.
func sandboxProfileFor(ctx *replCommandContext) (*sandboxprofile.State, string) {
	if ctx == nil || ctx.state == nil || ctx.state.session == nil {
		return nil, "no active session"
	}
	if ctx.state.sandboxProfile == nil {
		return nil, "the sandbox is off for this launch, so no sandbox profile applies; " + sandboxOffHint
	}
	return ctx.state.sandboxProfile, ""
}

// sandboxProfileShow lists the profile as this session applies it: each
// item numbered for /sandbox forget, the items allowed for this session
// alone after the file's, with the credentials each exposes and why an item
// does not apply.
func sandboxProfileShow(ctx *replCommandContext) []string {
	profile, why := sandboxProfileFor(ctx)
	if profile == nil {
		return []string{why}
	}
	if profile.ReadErr != nil {
		return []string{"sandbox profile unreadable: " + profile.ReadErr.Error()}
	}
	file := sandboxprofile.HomeRelativePath(profile.WS.Profile)
	listed := profile.Listed()
	if len(listed) == 0 && len(profile.Profile.Storage.Allocations) == 0 {
		return []string{fmt.Sprintf("no sandbox profile for this workspace (%s); add to it with /sandbox try <command> or /sandbox allow read|write|env|passenv", file)}
	}
	header := "sandbox profile · " + file
	switch {
	case profile.Off != "":
		header += " · off this launch (" + profile.Off + ")"
	case profile.ApplyErr != nil:
		header += " · not applied: the sandbox refused it: " + profile.ApplyErr.Error()
	}
	lines := []string{header}
	for _, a := range profile.Profile.Storage.Allocations {
		status := "automatic write access"
		if a.Disabled {
			status = "forgotten; tracked for cleanup only"
		}
		lines = append(lines, fmt.Sprintf("  %s · %s · forget with /sandbox forget %s", a.Key(), status, a.Key()))
	}
	for i, item := range listed {
		line := fmt.Sprintf("  %d. %s", i+1, item)
		if item.Automatic {
			line += " · automatic"
		}
		if profile.SessionOnly(i) {
			line += " · this session only"
		}
		if i < len(profile.Judged) {
			state := profile.Judged[i]
			if state.Credential {
				line += " · credential"
			}
			if state.Problem != "" {
				line += " · not applied: " + state.Problem
			}
		}
		lines = append(lines, line)
	}
	for _, item := range listed {
		if item.Kind == sandboxprofile.KindEnv && sandboxprofile.UsesCache(item.Value) {
			lines = append(lines, "  @cache is "+sandboxprofile.HomeRelativePath(profile.WS.Cache))
			break
		}
	}
	return lines
}

// sandboxProfileAllow adds an item, or replaces the one granting the same
// path or variable.
func sandboxProfileAllow(ctx *replCommandContext, args []string) string {
	profile, why := sandboxProfileFor(ctx)
	if profile == nil {
		return why
	}
	item, err := parseSandboxProfileItem(profile.WS, args)
	if err != nil {
		return "sandbox profile: " + err.Error()
	}
	judge := sandboxprofile.NewJudge(profile.WS)
	credential, err := judge.Check(item)
	if err == nil && item.Kind == sandboxprofile.KindWrite {
		err = judge.CheckNewWrite(sandboxprofile.ExpandHome(item.Path))
	}
	if err != nil {
		return fmt.Sprintf("sandbox profile: %s refused: %v", item, err)
	}
	if credential {
		item.Credential, item.Origin = true, profile.WS.Origin
	}
	state, err := profile.Change(ctx.state.toolRegistry, func(items []sandboxprofile.Item) []sandboxprofile.Item {
		for i := range items {
			if sandboxprofile.SameItem(items[i], item) {
				items[i] = item
				return items
			}
		}
		return append(items, item)
	}, item)
	if err != nil {
		return fmt.Sprintf("sandbox profile: allow %s failed: %v", item, err)
	}
	ctx.notifySandboxChanged()
	reply := "sandbox profile: allowed " + item.String() + "; saved to the workspace profile"
	switch {
	case state.Problem != "":
		reply += "; not applied: " + state.Problem
	case profile.Off != "":
		reply += "; applies on later launches (this one runs with " + profile.Off + ")"
	case credential && item.Kind == sandboxprofile.KindPassEnv:
		reply += fmt.Sprintf("; a credential: sandboxed commands%s see it while the workspace's origin stays %s", membersToo(item), sandboxprofile.OriginName(item.Origin))
	case credential:
		reply += fmt.Sprintf("; a credential: sandboxed commands read it while the workspace's origin stays %s", sandboxprofile.OriginName(item.Origin))
	default:
		reply += "; it applies now"
	}
	if item.Kind == sandboxprofile.KindPassEnv {
		if _, set := os.LookupEnv(item.Name); !set {
			reply += fmt.Sprintf(" (%s is not set in polly's environment now)", item.Name)
		}
	}
	return reply
}

func membersToo(item sandboxprofile.Item) string {
	if item.Members {
		return " and swarm members"
	}
	return ""
}

// sandboxProfileForget removes the items a selector names: a number from
// /sandbox show, a path, a variable name, or all, whether the file holds
// them or this session alone.
func sandboxProfileForget(ctx *replCommandContext, args []string) string {
	profile, why := sandboxProfileFor(ctx)
	if profile == nil {
		return why
	}
	if len(args) != 1 {
		return "usage: /sandbox forget <n|path|NAME|all>"
	}
	items := profile.Listed()
	var forget []sandboxprofile.Item
	selector := args[0]
	storageSelector := selector == "all" || slices.ContainsFunc(profile.Profile.Storage.Allocations, func(a envstorage.Allocation) bool { return a.Key() == selector })
	if storageSelector && len(profile.Profile.Storage.Allocations) > 0 {
		err := profile.UpdateProfile(ctx.state.toolRegistry, func(file *sandboxprofile.Profile) error {
			for i, a := range file.Storage.Allocations {
				if selector == "all" || a.Key() == selector {
					file.Storage.Allocations[i].Disabled = true
				}
			}
			file.Items = slices.DeleteFunc(file.Items, func(item sandboxprofile.Item) bool {
				return selector == "all" || item.Value == selector || strings.HasPrefix(item.Value, selector+"/")
			})
			return nil
		}, func(items []sandboxprofile.Item) []sandboxprofile.Item {
			return slices.DeleteFunc(items, func(item sandboxprofile.Item) bool {
				return selector == "all" || item.Value == selector || strings.HasPrefix(item.Value, selector+"/")
			})
		}, true)
		if err != nil {
			return "sandbox profile: forget failed: " + err.Error()
		}
		ctx.notifySandboxChanged()
		return "sandbox profile: forgot " + selector + "; saved to the workspace profile; owned storage remains tracked for cleanup"
	}
	if n, err := strconv.Atoi(selector); err == nil {
		if n < 1 || n > len(items) {
			return fmt.Sprintf("sandbox profile: no item %d; /sandbox show lists them", n)
		}
		forget = []sandboxprofile.Item{items[n-1]}
	} else if selector == "all" {
		forget = slices.Clone(items)
	} else {
		path := filepath.Clean(sandboxprofile.ExpandHome(selector))
		for _, item := range items {
			if item.Name == selector || item.Path != "" && filepath.Clean(sandboxprofile.ExpandHome(item.Path)) == path {
				forget = append(forget, item)
			}
		}
	}
	if len(forget) == 0 {
		return fmt.Sprintf("sandbox profile: nothing matches %s; /sandbox show lists the items", selector)
	}
	gone := func(item sandboxprofile.Item) bool {
		return slices.ContainsFunc(forget, func(g sandboxprofile.Item) bool { return sandboxprofile.SameItem(g, item) })
	}
	drop := func(items []sandboxprofile.Item) []sandboxprofile.Item { return slices.DeleteFunc(items, gone) }
	var fromFile, fromSession func([]sandboxprofile.Item) []sandboxprofile.Item
	if n, err := strconv.Atoi(selector); err == nil {
		if profile.SessionOnly(n - 1) {
			fromSession = drop
		} else {
			fromFile = drop
		}
	} else {
		if slices.ContainsFunc(profile.Profile.Items, gone) {
			fromFile = drop
		}
		if slices.ContainsFunc(profile.Session, gone) {
			fromSession = drop
		}
	}
	if err := profile.Update(ctx.state.toolRegistry, fromFile, fromSession); err != nil {
		return fmt.Sprintf("sandbox profile: forget failed: %v", err)
	}
	ctx.notifySandboxChanged()
	scope := "; this session only (not saved)"
	if fromFile != nil {
		scope = "; saved to the workspace profile"
	}
	if selector == "all" {
		return fmt.Sprintf("sandbox profile: forgot all %d %s%s", len(forget), pluralWord(len(forget), "item", "items"), scope)
	}
	names := make([]string, len(forget))
	for i, item := range forget {
		names[i] = item.String()
	}
	return "sandbox profile: forgot " + strings.Join(names, ", ") + scope
}

// parseSandboxProfileItem reads the item /sandbox allow names. A path is
// taken from the working directory with ~ expanded and must exist; the home
// directory is spelled ~ in the profile. An env value that names a path
// inside the workspace or its cache directory is stored as @workspace or
// @cache.
func parseSandboxProfileItem(ws sandboxprofile.Workspace, args []string) (sandboxprofile.Item, error) {
	if len(args) < 2 {
		return sandboxprofile.Item{}, errors.New(sandboxCommandUsage)
	}
	kind, rest := args[0], strings.Join(args[1:], " ")
	switch kind {
	case sandboxprofile.KindRead, sandboxprofile.KindWrite:
		path := sandboxprofile.ExpandHome(rest)
		if !filepath.IsAbs(path) {
			path = filepath.Join(ws.Dir, path)
		}
		path = filepath.Clean(path)
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return sandboxprofile.Item{}, fmt.Errorf("%s does not exist", sandboxprofile.HomeRelativePath(path))
		} else if err != nil {
			return sandboxprofile.Item{}, err
		}
		return sandboxprofile.Item{Kind: kind, Path: sandboxprofile.HomeRelativePath(path)}, nil
	case sandboxprofile.KindEnv:
		name, value, ok := strings.Cut(rest, "=")
		if !ok || name == "" || value == "" {
			return sandboxprofile.Item{}, errors.New("usage: /sandbox allow env NAME=VALUE, with a VALUE under @workspace, @cache, @state or @config")
		}
		value = profileEnvValue(ws, value)
		_, _, managedErr := ws.Storage.Active().Lookup(value)
		return sandboxprofile.Item{Kind: kind, Name: name, Value: value, Managed: managedErr == nil}, nil
	case sandboxprofile.KindPassEnv:
		names := slices.DeleteFunc(slices.Clone(args[1:]), func(arg string) bool { return arg == "--members" })
		if len(names) != 1 {
			return sandboxprofile.Item{}, errors.New("usage: /sandbox allow passenv NAME [--members]")
		}
		return sandboxprofile.Item{Kind: kind, Name: names[0], Members: len(names) < len(args)-1}, nil
	}
	return sandboxprofile.Item{}, errors.New(sandboxCommandUsage)
}

// profileEnvValue spells an env value the way the profile stores it: a path
// inside the workspace's cache directory or the workspace from @cache or
// @workspace, anything else as given for the judge to refuse.
func profileEnvValue(ws sandboxprofile.Workspace, value string) string {
	if strings.HasPrefix(value, "@") {
		return value
	}
	path := sandboxprofile.ExpandHome(value)
	if !filepath.IsAbs(path) {
		path = filepath.Join(ws.Dir, path)
	}
	for _, root := range []struct{ name, path string }{{sandboxprofile.CacheVar, ws.Cache}, {sandboxprofile.WorkspaceVar, ws.Dir}} {
		for _, spelling := range sandboxprofile.PathSpellings(path) {
			if !sandbox.PathWithin(spelling, root.path) {
				continue
			}
			rel, _ := filepath.Rel(root.path, spelling)
			if rel == "." {
				return root.name
			}
			return root.name + "/" + filepath.ToSlash(rel)
		}
	}
	return value
}

// notifySandboxChanged lets the interactive REPL refresh what shows the
// sandbox posture after /sandbox changed the profile.
func (ctx *replCommandContext) notifySandboxChanged() {
	if ctx != nil && ctx.sandboxChanged != nil {
		ctx.sandboxChanged()
	}
}
