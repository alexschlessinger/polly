package engine

import (
	"context"
	"errors"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"slices"

	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/worktree"
)

// installToolRuntime builds and installs the session's tool registry, skills,
// swarm runtime, and agent before the session is exposed.
func (o *ConversationOpener) installToolRuntime(ctx context.Context, state *ConversationState, client *llm.MultiPass, md *sessions.Metadata) (retErr error) {
	config := o.Config
	skillResult, err := loadSkillCatalog(config, state.Settings.SkillDirs, md.SkillSources, state.Storage.PrivatePaths...)
	if err != nil {
		return err
	}
	if len(skillResult.Sources) > 0 {
		md.SkillSources = skillResult.Sources
	}
	registryOpts, probe, profile, err := SandboxRegistryOptionsWithWarnings(config, state.SandboxWarnings, skillResult, md.ExtraReadDirs, state.Storage.PrivatePaths...)
	if err != nil {
		return err
	}
	var registry *tools.ToolRegistry
	var tracker *worktree.ChangeTracker
	defer func() {
		if retErr == nil {
			return
		}
		if tracker != nil {
			retErr = CloseAfterError(tracker, "change tracker", retErr)
		}
		if registry != nil {
			retErr = CloseAfterError(registry, "tool registry", retErr)
		}
		retErr = errors.Join(retErr, profile.Close())
	}()

	selected := md.ActiveTools
	if len(config.Tools) != 0 {
		registry = tools.NewToolRegistry(nil, registryOpts...)
		selected, err = loadSelectedTools(registry, config.Tools)
		md.ActiveTools = selected
	} else {
		registry, err = tools.LoadRegistry(selected, registryOpts...)
	}
	if err != nil {
		// A tool that spawns during startup may report the same failure
		// that the probe diagnoses. Prefer the sandbox diagnostic then.
		if probeErr := probe.Wait(ctx); probeErr != nil {
			return probeErr
		}
		return err
	}
	if state.OutputCapabilities.Surface == turnui.OutputSurfaceManagedTUI {
		tracker = installChangeTracker(registry, state.Storage.PrivatePaths)
	}
	skillRuntime, err := NewSkillRuntime(skillResult.Catalog, registry)
	if err != nil {
		return err
	}
	if err := restoreActiveSkills(md, skillRuntime); err != nil {
		return err
	}
	if err := autoActivateSkills(skillResult.AutoActivate, skillRuntime); err != nil {
		return err
	}
	if err := UpdateContextInfo(ctx, state.Session, md, &state.Settings); err != nil {
		return err
	}

	agentConfig := selectedAgentConfig(state.Settings, selected)
	runtime, err := buildConversationSwarm(state, config, client, md.Parent, registry, agentConfig)
	if err != nil {
		return err
	}
	agentConfig.ArtifactStore = state.ArtifactStore
	if coord, ok := state.Session.(sessions.CoordinationSession); ok {
		agentConfig.OpenArtifact = coord.OpenPublishedArtifact
	}
	agent := llm.NewAgent(client, registry, agentConfig)
	state.Agent, state.agentBuiltins = agent, agentConfig.Builtins
	state.ToolRegistry, state.Swarm = registry, runtime
	state.SkillCatalog, state.SkillRuntime, state.SkillSources = skillResult.Catalog, skillRuntime, skillResult.Sources
	state.SandboxProfile, state.SandboxProbe = profile, probe
	RegisterSessionTitleTool(state)
	RegisterThemeTool(state)
	RegisterAskUserTool(state)
	state.StartWorkspaceChanges(state.SessionContext(), tracker)
	return nil
}

// Agent tools are persisted as selections, never loaded as native constructors.
// Keeping these markers separate from the registry preserves --tool restrictions
// when a session is reopened, including a session selecting only agent tools.
var RestoreToolLoader = tools.ToolLoaderInfo{Name: llm.BuiltinRestoreArtifact, Type: "agent", Source: "builtin"}

func loadSelectedTools(registry *tools.ToolRegistry, sources []string) ([]tools.ToolLoaderInfo, error) {
	restore := false
	for _, source := range sources {
		if source == llm.BuiltinRestoreArtifact {
			restore = true
			continue
		}
		if _, err := registry.LoadToolAuto(source); err != nil {
			return nil, fmt.Errorf("failed to load tool %s: %w", source, err)
		}
	}
	loaders := registry.GetActiveToolLoaders()
	if restore {
		loaders = append(loaders, RestoreToolLoader)
	}
	return loaders, nil
}

func selectedAgentConfig(settings appconfig.Settings, loaders []tools.ToolLoaderInfo) llm.AgentConfig {
	config := settings.AgentConfig()
	// Recall remains available independently of explicit mutation selections.
	config.Builtins = []string{llm.BuiltinListArtifacts, llm.BuiltinReadArtifact, llm.BuiltinReadTranscript}
	if slices.Contains(loaders, RestoreToolLoader) {
		config.Builtins = append(config.Builtins, llm.BuiltinRestoreArtifact)
	}
	return config
}

// A reconfigured turn must carry the session's private tool selection into
// swarm defaults rather than re-enabling an omitted tool from host defaults.
func (s *ConversationState) AgentConfig(settings appconfig.Settings) llm.AgentConfig {
	config := settings.AgentConfig()
	config.Builtins = slices.Clone(s.agentBuiltins)
	return config
}
