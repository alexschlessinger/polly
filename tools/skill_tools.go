package tools

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"unicode"

	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/skills"
)

// SkillActivateTool loads a skill's instructions, lists any bundled scripts,
// and stages bundled MCP servers.
type SkillActivateTool struct {
	NativeTool
	catalog  *skills.Catalog
	registry *ToolRegistry
	mu       sync.Mutex
	// skillTools records every activated skill, even when it loaded no tools.
	// A derived runtime uses the recorded tools to check its allow-list.
	skillTools map[string][]string
	// unavailable names the skills a derived runtime may not activate: the
	// parent loaded their tools, and this registry's allow-list hides the
	// ones listed. Activating one is refused rather than delivering
	// instructions for tools the model cannot call.
	unavailable map[string][]string
	// activating serializes concurrent activation attempts for the same skill
	// so parallel activate_skill calls do not spawn duplicate MCP servers.
	activating map[string]chan struct{}
	// checkMCPRead, when non-nil, overrides checkReadPolicy for skill MCP
	// configs in tests.
	checkMCPRead func(routes ...string) error
}

// BindExecutionContext installs the rebound skill runtime in bound and
// returns its copy of this tool.
func (t *SkillActivateTool) BindExecutionContext(bound *ToolRegistry, ec ExecutionContext) (Tool, error) {
	return bound.bindSkillTool(t.GetName(), t.catalog, ec)
}

// NewSkillActivateTool creates the skill activation tool.
func NewSkillActivateTool(catalog *skills.Catalog, registry *ToolRegistry) *SkillActivateTool {
	return &SkillActivateTool{
		catalog:     catalog,
		registry:    registry,
		skillTools:  make(map[string][]string),
		unavailable: make(map[string][]string),
		activating:  make(map[string]chan struct{}),
	}
}

func (t *SkillActivateTool) GetName() string {
	return "activate_skill"
}

var skillActivateSchema = schema.Tool("activate_skill", "Load a skill's instructions and list any bundled scripts for this run.",
	schema.Params{"name": schema.S("The skill name from the available_skills list.")},
	"name",
)

func (t *SkillActivateTool) GetSchema() *schema.ToolSchema {
	return skillActivateSchema
}

func (t *SkillActivateTool) bashWritablePaths() []string {
	if t.registry == nil {
		return nil
	}
	bash, ok := t.registry.registeredTool("bash")
	if !ok {
		return nil
	}
	info := SandboxDetails(bash)
	if !info.Active || info.Config == nil {
		return nil
	}
	return append([]string(nil), info.Config.WritablePaths...)
}

func (t *SkillActivateTool) checkMCPConfigRead(routes ...string) error {
	if t.checkMCPRead != nil {
		return t.checkMCPRead(routes...)
	}
	return checkReadPolicy(t.registry, routes...)
}

func (t *SkillActivateTool) activate(ctx context.Context, name string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	skillName := strings.TrimSpace(name)
	if skillName == "" {
		return "", fmt.Errorf("name must be a non-empty string")
	}

	skill, ok := t.catalog.Get(skillName)
	if !ok {
		return "", fmt.Errorf("skill %q not found", name)
	}
	// Instructions are cached at discovery, but activation must still honor
	// the current registry's policy before exposing them or listing assets.
	manifest, err := skill.ResolvePath("SKILL.md")
	if err != nil {
		return "", err
	}
	manifest, err = filepath.Abs(manifest)
	if err != nil {
		return "", err
	}
	manifestRoutes, _ := localRoutes(manifest)
	if err := checkReadPolicy(t.registry, manifestRoutes...); err != nil {
		return "", err
	}

	var alreadyActivated bool
	var activatingDone chan struct{}
	for {
		t.mu.Lock()
		withheld := t.unavailable[skill.Name]
		if len(withheld) > 0 {
			t.mu.Unlock()
			return "", fmt.Errorf("skill %q is unavailable to this agent: its tools %s are excluded by the agent's tool allow list", skill.Name, strings.Join(withheld, ", "))
		}
		if _, ok := t.skillTools[skill.Name]; ok {
			alreadyActivated = true
			t.mu.Unlock()
			break
		}
		waitCh := t.activating[skill.Name]
		if waitCh == nil {
			activatingDone = make(chan struct{})
			if t.activating == nil {
				t.activating = make(map[string]chan struct{})
			}
			t.activating[skill.Name] = activatingDone
			t.mu.Unlock()
			break
		}
		t.mu.Unlock()

		select {
		case <-waitCh:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	if activatingDone != nil {
		defer func() {
			t.mu.Lock()
			delete(t.activating, skill.Name)
			close(activatingDone)
			t.mu.Unlock()
		}()
	}

	// Always list scripts (just file paths, no side effects)
	scriptFiles, err := skill.ListFiles("scripts")
	if err != nil {
		return "", err
	}
	var scriptPaths []string
	for _, rel := range scriptFiles {
		scriptPath, err := skill.ResolvePath(rel)
		if err != nil {
			return "", err
		}
		scriptPaths = append(scriptPaths, scriptPath)
	}

	var loadedTools []string
	var loadedMCPServers []string
	allowedPatterns := parseAllowedToolPatterns(skill.AllowedTools)
	if !alreadyActivated {
		loadState := t.registry.snapshotStagedLoad()
		defer t.registry.releaseStagedLoad(loadState)

		var records []stagedToolRecord
		records, loadedTools, loadedMCPServers, err = t.loadSkillMCPServers(ctx, skill)
		if err != nil {
			return "", err
		}

		if err := t.registry.stagePreparedToolsChecked(ctx, loadState, records, allowedPatterns, loadedTools); err != nil {
			return "", err
		}

		t.mu.Lock()
		t.skillTools[skill.Name] = append([]string(nil), loadedTools...)
		t.mu.Unlock()
	}
	sort.Strings(loadedTools)
	sort.Strings(loadedMCPServers)
	// A derived registry's allow-list can hide tools the skill just loaded;
	// they are registered but never callable, so say so instead of listing
	// them as loaded.
	hiddenTools := t.registry.hiddenByView(loadedTools)
	loadedTools = withoutStrings(loadedTools, hiddenTools)

	allFiles, err := skill.ListFiles(".")
	if err != nil {
		return "", err
	}
	var skillFiles []string
	for _, f := range allFiles {
		base := filepath.Base(f)
		if strings.EqualFold(base, "SKILL.md") || strings.EqualFold(base, "LICENSE.txt") {
			continue
		}
		if strings.HasPrefix(f, "scripts/") {
			continue
		}
		if strings.HasPrefix(f, "mcp/") && strings.ToLower(filepath.Ext(f)) == ".json" {
			continue
		}
		skillFiles = append(skillFiles, f)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Skill activated: %s\n", skill.Name)
	fmt.Fprintf(&b, "Description: %s\n", skill.Description)
	if skill.Compatibility != "" {
		fmt.Fprintf(&b, "Compatibility: %s\n", skill.Compatibility)
	}
	if skill.AllowedTools != "" {
		fmt.Fprintf(&b, "Allowed tools: %s\n", skill.AllowedTools)
	}
	b.WriteString("Instructions:\n")
	b.WriteString(skill.Instructions)
	b.WriteString("\n")

	writeBulleted(&b, "Available scripts (run via the bash tool):", scriptPaths)
	writeBulleted(&b, "Skill files (use read_skill_file to read):", skillFiles)
	writeBulleted(&b, "Loaded MCP servers:", loadedMCPServers)
	writeBulleted(&b, "Loaded tools:", loadedTools)
	if len(loadedTools) == 0 && alreadyActivated {
		b.WriteString("(skill already active for this run)\n")
	}
	writeBulleted(&b, "Tools excluded by this agent's tool allow list (not callable):", hiddenTools)
	writeBulleted(&b, "Allowed tool patterns now active for future turns:", allowedPatterns)

	if writablePaths := t.bashWritablePaths(); len(writablePaths) > 0 {
		b.WriteString("Sandbox: bash commands can only write to: ")
		b.WriteString(strings.Join(writablePaths, ", "))
		b.WriteString("\n")
	}

	return strings.TrimSpace(b.String()), nil
}

// writeBulleted writes header and one "- item" line per item, or nothing
// when there are no items.
func writeBulleted(b *strings.Builder, header string, items []string) {
	if len(items) == 0 {
		return
	}
	b.WriteString(header)
	b.WriteString("\n")
	for _, item := range items {
		b.WriteString("- ")
		b.WriteString(item)
		b.WriteString("\n")
	}
}

func (t *SkillActivateTool) Execute(ctx context.Context, args map[string]any) (string, error) {
	return t.activate(ctx, Args(args).String("name"))
}

// ActivatedSkills returns the activated skill names in stable order.
func (t *SkillActivateTool) ActivatedSkills() []string {
	t.mu.Lock()
	defer t.mu.Unlock()

	skills := make([]string, 0, len(t.skillTools))
	for name := range t.skillTools {
		skills = append(skills, name)
	}
	sort.Strings(skills)
	return skills
}

func (t *SkillActivateTool) loadSkillMCPServers(ctx context.Context, skill *skills.Skill) ([]stagedToolRecord, []string, []string, error) {
	var records []stagedToolRecord
	committed := false
	defer func() {
		if !committed {
			closeStagedToolRecords(records)
		}
	}()
	mcpFiles, err := skill.ListFiles("mcp")
	if err != nil {
		return nil, nil, nil, err
	}
	var loadedTools, loadedMCPServers []string
	for _, rel := range mcpFiles {
		if strings.ToLower(filepath.Ext(rel)) != ".json" {
			continue
		}
		configPath, err := skill.ResolvePath(rel)
		if err != nil {
			return nil, nil, nil, err
		}
		absConfig, err := filepath.Abs(configPath)
		if err != nil {
			return nil, nil, nil, err
		}
		routes, resolvedConfig := localRoutes(absConfig)
		if err := t.checkMCPConfigRead(routes...); err != nil {
			return nil, nil, nil, fmt.Errorf("load skill MCP config %s: %w", rel, err)
		}
		configs, err := loadMCPConfigRegular(resolvedConfig)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("load skill MCP config %s: %w", rel, err)
		}

		prepared, result, err := t.registry.prepareMCPServerConfigWithNamespacePrefix(ctx, resolvedConfig, "", configs, skill.Name)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("load skill MCP config %s: %w", rel, err)
		}
		records = append(records, prepared...)
		for _, server := range result.Servers {
			loadedMCPServers = append(loadedMCPServers, server.Name)
			loadedTools = append(loadedTools, server.ToolNames...)
		}
	}
	committed = true
	return records, loadedTools, loadedMCPServers, nil
}

// toolsLoadedBy returns the tools the named skill's activation loaded here.
func (t *SkillActivateTool) toolsLoadedBy(skill string) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.skillTools[skill]...)
}

// snapshotSkillTools returns a copy of all activated skills and their loaded tools.
func (t *SkillActivateTool) snapshotSkillTools() map[string][]string {
	t.mu.Lock()
	defer t.mu.Unlock()
	snapshot := make(map[string][]string, len(t.skillTools))
	for name, loaded := range t.skillTools {
		snapshot[name] = append([]string(nil), loaded...)
	}
	return snapshot
}

// seedDerived initializes a derived activate tool's inherited and withheld skill sets.
func (t *SkillActivateTool) seedDerived(inherited, withheld map[string][]string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for name, loaded := range inherited {
		t.skillTools[name] = loaded
	}
	for name, hidden := range withheld {
		t.unavailable[name] = hidden
	}
}

// withoutStrings returns names without the entries in drop, keeping order.
func withoutStrings(names, drop []string) []string {
	if len(drop) == 0 {
		return names
	}
	dropped := make(map[string]bool, len(drop))
	for _, name := range drop {
		dropped[name] = true
	}
	kept := names[:0:0]
	for _, name := range names {
		if !dropped[name] {
			kept = append(kept, name)
		}
	}
	return kept
}

func parseAllowedToolPatterns(value string) []string {
	return strings.FieldsFunc(value, func(r rune) bool {
		return r == ',' || unicode.IsSpace(r)
	})
}

// SkillReadFileTool returns the contents of a file inside a discovered skill.
// Reads honor the registry's base sandbox read policy so the tool cannot see
// what a sandboxed command could not.
type SkillReadFileTool struct {
	NativeTool
	catalog  *skills.Catalog
	registry *ToolRegistry
}

// BindExecutionContext installs the rebound skill runtime in bound and
// returns its copy of this tool.
func (t *SkillReadFileTool) BindExecutionContext(bound *ToolRegistry, ec ExecutionContext) (Tool, error) {
	return bound.bindSkillTool(t.GetName(), t.catalog, ec)
}

// NewSkillReadFileTool creates the skill file reader tool bound to registry's
// sandbox policy. A nil registry applies no policy.
func NewSkillReadFileTool(catalog *skills.Catalog, registry *ToolRegistry) *SkillReadFileTool {
	return &SkillReadFileTool{catalog: catalog, registry: registry}
}

func (t *SkillReadFileTool) GetName() string {
	return "read_skill_file"
}

var skillReadFileSchema = schema.Tool("read_skill_file", "Read a file relative to a discovered skill root.",
	schema.Params{
		"skill": schema.S("The skill name."),
		"path":  schema.S("The relative file path within the skill directory."),
	},
	"skill", "path",
)

func (t *SkillReadFileTool) GetSchema() *schema.ToolSchema {
	return skillReadFileSchema
}

// readPolicy applies the registry's sandbox read policy to the canonical path
// a skill read is about to open.
func (t *SkillReadFileTool) readPolicy(canonical string) error {
	if t.registry == nil {
		return nil
	}
	return checkReadPolicy(t.registry, canonical)
}

func (t *SkillReadFileTool) Execute(_ context.Context, args map[string]any) (string, error) {
	skillName := Args(args).String("skill")
	relPath := Args(args).String("path")
	content, err := t.ReadSkillFile(skillName, relPath)
	if err != nil {
		return "", err
	}

	cleanRel := filepath.ToSlash(strings.TrimSpace(relPath))
	return fmt.Sprintf("File: %s\n%s", cleanRel, content), nil
}

// ReadSkillFile returns the exact contents of a file inside a discovered
// skill, under the same catalog and read policy as the tool call. Hosts use it
// to load a skill's file themselves instead of having a model copy the text.
func (t *SkillReadFileTool) ReadSkillFile(skillName, relPath string) (string, error) {
	if strings.TrimSpace(skillName) == "" {
		return "", fmt.Errorf("skill must be a non-empty string")
	}
	if strings.TrimSpace(relPath) == "" {
		return "", fmt.Errorf("path must be a non-empty string")
	}

	skill, ok := t.catalog.Get(strings.TrimSpace(skillName))
	if !ok {
		return "", fmt.Errorf("skill %q not found", skillName)
	}

	return skill.ReadFileChecked(relPath, t.readPolicy)
}
