package engine

import (
	"context"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"os"
	"path/filepath"
	"strings"

	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/skills"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

// skillCatalogResult holds the catalog and metadata for --skill flag handling.
type SkillCatalogResult struct {
	Catalog       *skills.Catalog
	AutoActivate  []string // skill names to auto-activate from --skill
	Sources       []string // original --skill sources for persistence
	ProjectGrants map[*skills.Skill]sandbox.Config
}

// projectSkillPolicy records provenance independently of names, which explicit
// skills may override, and checks roots again after their read grants are frozen.
type projectSkillPolicy struct {
	skills map[*skills.Skill]bool
	Allow  func(string) bool
}

// resolveSkillSources resolves --skill sources into directories and skill names.
func resolveSkillSources(sources []string) (dirs, names []string, err error) {
	for _, source := range sources {
		resolved, resolveErr := skills.ResolveSkill(source)
		if resolveErr != nil {
			return nil, nil, fmt.Errorf("resolve skill %s: %w", source, resolveErr)
		}
		dirs = append(dirs, resolved.Dir)
		names = append(names, resolved.Name)
	}
	return dirs, names, nil
}

// loadDefaultSkillCatalog overlays project skills on the user's directory.
// Each nearer directory wins. Automatic paths are rediscovered on launch, not
// persisted as explicit --skilldir settings.
func LoadDefaultSkillCatalog(config *appconfig.Config, privatePaths []string) (*skills.Catalog, *projectSkillPolicy, error) {
	catalog, err := skills.LoadCatalog(nil)
	if err != nil {
		return nil, nil, err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, nil, fmt.Errorf("resolve project skill directory: %w", err)
	}
	parents := repositoryScopeDirs(cwd)
	boundary, err := filepath.EvalSymlinks(parents[0])
	if err != nil {
		return nil, nil, fmt.Errorf("resolve project skill boundary: %w", err)
	}
	// Automatic discovery must not turn a project-planted symlink into a
	// grant outside the project, or expose credentials/private runtime data.
	// Only explicit skill sources can opt into an external skill directory.
	// Honor explicit path grants, but do not let convenience or implicit temp
	// grants override a denial while discovering their own skill roots.
	masks := sandbox.Config{
		DenyPaths:     append(append([]string(nil), config.DenyPaths...), privatePaths...),
		ReadPaths:     config.ReadPaths,
		WritablePaths: config.WritePaths,
		DenyHostTemp:  true,
	}
	// Parsing the full preset can materialize Git protection. Discovery only
	// needs the global write denial to judge explicit write grants as reads.
	for _, part := range strings.Split(config.SandboxPreset, "+") {
		if strings.TrimSpace(part) == "readonly" {
			masks.DenyWrite = true
		}
	}
	allow := func(path string) bool {
		real, err := sandbox.ResolveExistingPathPrefix(path)
		if err != nil || !sandbox.PathWithin(real, boundary) {
			return false
		}
		if filepath.Base(path) == "SKILL.md" {
			root, err := filepath.EvalSymlinks(filepath.Dir(path))
			if err != nil || !sandbox.PathWithin(real, root) {
				return false
			}
		}
		return config.NoSandbox || sandbox.ReadAllowed(masks, path) == nil
	}
	policy := &projectSkillPolicy{skills: make(map[*skills.Skill]bool), Allow: allow}
	filter := skills.WithDiscoveryFilter(allow)
	for _, parent := range parents {
		path := filepath.Join(parent, ".agents", "skills")
		if !allow(path) {
			continue
		}
		if _, err := os.Stat(path); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, nil, fmt.Errorf("project skill directory %s: %w", path, err)
		}
		layer, err := skills.LoadCatalog([]string{path}, filter)
		if err != nil {
			return nil, nil, err
		}
		if layer != nil {
			for _, skill := range layer.List() {
				policy.skills[skill] = true
			}
			layer.Merge(catalog)
			catalog = layer
		}
	}
	return catalog, policy, nil
}

func LoadSkillCatalog(config *appconfig.Config, skillDirs []string, persistedSources []string, privatePaths ...string) (*SkillCatalogResult, error) {
	if config.NoSkills {
		return &SkillCatalogResult{}, nil
	}

	// --skill on command line takes precedence over persisted sources
	sources := config.Skills
	if len(sources) == 0 {
		sources = persistedSources
	}

	sourceDirs, autoActivate, err := resolveSkillSources(sources)
	if err != nil {
		return nil, err
	}

	// --skilldir replaces automatic discovery; --skill adds to it. Keep
	// explicit directory lists together so ambiguous duplicates remain errors.
	var catalog *skills.Catalog
	var projectPolicy *projectSkillPolicy
	if len(skillDirs) > 0 {
		catalog, err = skills.LoadCatalog(skillDirs)
	} else {
		catalog, projectPolicy, err = LoadDefaultSkillCatalog(config, privatePaths)
	}
	if err != nil {
		return nil, err
	}
	if len(sourceDirs) > 0 {
		explicit, err := skills.LoadCatalog(sourceDirs)
		if err != nil {
			return nil, err
		}
		if explicit != nil {
			explicit.Merge(catalog)
			catalog = explicit
		}
	}

	// Builtin skills ship in the binary and are always discoverable; user
	// skills of the same name shadow them. A materialization failure (odd
	// HOME, read-only disk) must not kill the session.
	if builtin, err := skills.LoadBuiltinCatalog(); err != nil {
		fmt.Fprintf(os.Stderr, "warning: builtin skills unavailable: %v\n", err)
	} else if builtin != nil {
		if catalog == nil {
			catalog = builtin
		} else {
			catalog.Merge(builtin)
		}
	}

	projectGrants, err := PrepareProjectSkillGrants(config, catalog, projectPolicy, privatePaths)
	if err != nil {
		return nil, err
	}
	return &SkillCatalogResult{
		Catalog:       catalog,
		AutoActivate:  autoActivate,
		Sources:       sources,
		ProjectGrants: projectGrants,
	}, nil
}

var NewSkillRuntimeImpl = tools.NewSkillRuntime

func NewSkillRuntime(catalog *skills.Catalog, registry *tools.ToolRegistry) (*tools.SkillRuntime, error) {
	if registry == nil {
		return nil, nil
	}
	return NewSkillRuntimeImpl(catalog, registry)
}

func RestoreActiveSkills(metadata *sessions.Metadata, skillRuntime *tools.SkillRuntime) error {
	if metadata == nil || skillRuntime == nil || len(metadata.ActiveSkills) == 0 {
		return nil
	}
	return skillRuntime.Restore(metadata.ActiveSkills)
}

func AutoActivateSkills(names []string, skillRuntime *tools.SkillRuntime) error {
	if skillRuntime == nil || len(names) == 0 {
		return nil
	}
	for _, name := range names {
		if _, err := skillRuntime.Activate(name); err != nil {
			return fmt.Errorf("auto-activate skill %s: %w", name, err)
		}
	}
	return nil
}

func PersistActiveSkills(ctx context.Context, session sessions.Session, skillRuntime *tools.SkillRuntime, skillSources []string) error {
	if session == nil || skillRuntime == nil {
		return nil
	}

	activeSkills := skillRuntime.ActivatedSkills()
	if len(activeSkills) == 0 && len(skillSources) == 0 {
		return nil
	}

	return UpdateMetadata(ctx, session, func(md *sessions.Metadata) {
		md.ActiveSkills = activeSkills
		md.SkillSources = skillSources
	})
}

func HandleListSkills(config *appconfig.Config) error {
	if config.NoSkills {
		fmt.Println("Skills are disabled")
		return nil
	}

	result, err := LoadSkillCatalog(config, config.Launch.SkillDirs, nil)
	if err != nil {
		return err
	}

	if result.Catalog == nil || result.Catalog.IsEmpty() {
		fmt.Println("No skills found")
		return nil
	}

	for _, skill := range result.Catalog.List() {
		fmt.Printf("%s - %s [%s]\n", skill.Name, skill.Description, skill.RootDir)
	}
	return nil
}
