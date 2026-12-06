package main

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/worktree"
)

// installToolRuntime builds and installs the session's tool registry, skills,
// swarm runtime, and agent before the session is exposed.
func (o *conversationOpener) installToolRuntime(ctx context.Context, state *conversationState, client *llm.MultiPass, md *sessions.Metadata) (retErr error) {
	config := o.config
	skillResult, err := loadSkillCatalog(config, state.settings.SkillDirs, md.SkillSources, state.storage.privatePaths...)
	if err != nil {
		return err
	}
	if len(skillResult.sources) > 0 {
		md.SkillSources = skillResult.sources
	}
	registryOpts, probe, profile, err := sandboxRegistryOptionsWithWarnings(config, state.sandboxWarnings, skillResult, md.ExtraReadDirs, state.storage.privatePaths...)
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
			retErr = closeAfterError(tracker, "change tracker", retErr)
		}
		if registry != nil {
			retErr = closeAfterError(registry, "tool registry", retErr)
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
		if probeErr := probe.wait(ctx); probeErr != nil {
			return probeErr
		}
		return err
	}
	if state.outputCapabilities.surface == outputSurfaceManagedTUI {
		tracker = installChangeTracker(registry, state.storage.privatePaths)
	}
	skillRuntime, err := newSkillRuntime(skillResult.catalog, registry)
	if err != nil {
		return err
	}
	if err := restoreActiveSkills(md, skillRuntime); err != nil {
		return err
	}
	if err := autoActivateSkills(skillResult.autoActivate, skillRuntime); err != nil {
		return err
	}
	if err := updateContextInfo(ctx, state.session, md, &state.settings); err != nil {
		return err
	}

	agentConfig := selectedAgentConfig(state.settings, selected)
	runtime, err := buildConversationSwarm(state, config, client, md.Parent, registry, agentConfig)
	if err != nil {
		return err
	}
	agentConfig.ArtifactStore = state.artifactStore
	if coord, ok := state.session.(sessions.CoordinationSession); ok {
		agentConfig.OpenArtifact = coord.OpenPublishedArtifact
	}
	agent := llm.NewAgent(client, registry, agentConfig)
	state.agent, state.agentBuiltins = agent, agentConfig.Builtins
	state.toolRegistry, state.swarm = registry, runtime
	state.skillCatalog, state.skillRuntime, state.skillSources = skillResult.catalog, skillRuntime, skillResult.sources
	state.sandboxProfile, state.sandboxProbe = profile, probe
	registerSessionTitleTool(state)
	registerThemeTool(state)
	registerAskUserTool(state)
	state.startWorkspaceChanges(state.sessionContext(), tracker)
	return nil
}

// Agent tools are persisted as selections, never loaded as native constructors.
// Keeping these markers separate from the registry preserves --tool restrictions
// when a session is reopened, including a session selecting only agent tools.
var restoreToolLoader = tools.ToolLoaderInfo{Name: llm.BuiltinRestoreArtifact, Type: "agent", Source: "builtin"}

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
		loaders = append(loaders, restoreToolLoader)
	}
	return loaders, nil
}

func selectedAgentConfig(settings Settings, loaders []tools.ToolLoaderInfo) llm.AgentConfig {
	config := settings.agentConfig()
	// Recall remains available independently of explicit mutation selections.
	config.Builtins = []string{llm.BuiltinListArtifacts, llm.BuiltinReadArtifact, llm.BuiltinReadTranscript}
	if slices.Contains(loaders, restoreToolLoader) {
		config.Builtins = append(config.Builtins, llm.BuiltinRestoreArtifact)
	}
	return config
}

// A reconfigured turn must carry the session's private tool selection into
// swarm defaults rather than re-enabling an omitted tool from host defaults.
func (s *conversationState) agentConfig(settings Settings) llm.AgentConfig {
	config := settings.agentConfig()
	config.Builtins = slices.Clone(s.agentBuiltins)
	return config
}
