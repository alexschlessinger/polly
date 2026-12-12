package engine

// set_theme: the in-process tool that restyles the running session and, after
// an explicit confirmation, persists a theme file.
//
// It is the model-facing half of the theme feature (the builtin "theme-designer" skill
// interviews the user and calls it) and it is registered only on the managed
// TUI surface: a one-shot, line, or raw run has no color table to keep and no
// event loop to apply on, so it never sees the tool.
//
// Two rules shape every line here:
//
//   - Nothing is written without confirmation. A call with persist and no
//     confirm writes nothing and answers with the exact target path and colors
//     in a confirmation_required reply, so the model can show the user what it
//     is about to create and ask again.
//   - The tool never touches ui.StyleParserColorMap. That map is a process
//     global read lock-free by gotui on the draw path while other goroutines
//     parse cells, so an apply from this tool's worker goroutine would be a
//     fatal concurrent-map-write. The theme is handed to the event loop instead
//     (gotuiTurnUI.ThemeChanged below), exactly the way set_session_title hands
//     its refresh over.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/tools"
)

const ThemeToolName = "set_theme"

// The replies the tool reports. Only confirmation_required is part of the
// two-call protocol the theme skill documents; the other two are ordinary
// answers.
const (
	ThemeStatusApplied              = "applied"
	ThemeStatusConfirmationRequired = "confirmation_required"
	ThemeStatusPersisted            = "persisted"
)

// The error codes the skill teaches the model to correct itself from. Every
// failure below is a *tools.ToolError carrying one of them.
const (
	ThemeCodeUnknownRole  = "UNKNOWN_ROLE"
	ThemeCodeInvalidColor = "INVALID_COLOR"
	ThemeCodeInvalidTheme = "INVALID_THEME"
	ThemeCodeExists       = "THEME_EXISTS"
	ThemeCodeWriteFailed  = "THEME_WRITE_FAILED"

	ThemeNoEventLoopWarning = "the running session was not restyled: this context has no managed-TUI event loop"
)

// themeToolDocument is the theme file shape the tool assembles from its
// arguments: the two keys a theme file has, so the file the tool writes is the
// file the next launch reads.
type ThemeToolDocument struct {
	Name   string            `json:"name"`
	Colors map[string]string `json:"colors,omitempty"`
}

// themeToolResult is the JSON the model reads back and shows the user.
type ThemeToolResult struct {
	Status   string             `json:"status"`
	Name     string             `json:"name"`
	Path     string             `json:"path,omitempty"`
	Theme    *ThemeToolDocument `json:"theme,omitempty"`
	Warnings []string           `json:"warnings,omitempty"`
}

// registerThemeTool installs set_theme for a managed-TUI session and exempts it
// from active-skill allow-list filtering, the way set_session_title is: the
// theme skill declares no allowed-tools and expects the tool it documents.
//
// The surface gate is the whole availability rule. The parser map the tool
// changes only reaches a running TUI, so the other surfaces must not advertise
// a tool that would either do nothing or mislead the model.
func RegisterThemeTool(state *ConversationState) {
	if state == nil || state.ToolRegistry == nil || state.OutputCapabilities.Surface != turnui.OutputSurfaceManagedTUI {
		return
	}
	state.ToolRegistry.Register(&tools.Func{
		Name:       ThemeToolName,
		ParentOnly: true,
		Desc: "Change the colors of this session's interface, and optionally save the theme under " +
			"~/.pollytool/themes so later launches use it. Without persist the change lasts only for this " +
			"session. persist without confirm writes nothing and answers with the exact file and colors: show " +
			"the user those, get their agreement, then call again with persist and confirm (add overwrite " +
			"when replacing an existing file).",
		Params: schema.Params{
			"name": schema.S("Theme name: one file name under ~/.pollytool/themes, without a path separator and without the .json suffix."),
			// The role→value object, written out because schema has no
			// object helper: the role names and the value syntax are
			// style.ParseTheme's business, not the schema's.
			"colors":    map[string]any{"type": "object", "description": "Colors for the 25 roles, as role: value pairs.", "additionalProperties": map[string]any{"type": "string"}},
			"persist":   schema.Bool("Save the theme to ~/.pollytool/themes/<name>.json and select it for later launches."),
			"confirm":   schema.Bool("Confirm the write. Required with persist: a first persist without it writes nothing."),
			"overwrite": schema.Bool("Replace an existing theme file of this name."),
		},
		Required: []string{"name"},
		Strict:   true,
		Run:      runSetTheme,
	})
	state.ToolRegistry.MarkAlwaysAllowed(ThemeToolName)
}

// themeUI is the parent TurnUI capability this tool needs: a theme handed to
// the event loop that owns the parser map. The selection carries the file the
// theme was persisted to, or none for a session-only apply.
type themeUI interface {
	ThemeChanged(appconfig.ThemeSelection)
}

// runSetTheme is the tool body. It runs on a worker goroutine, so it does no
// more than validate, write files, and post the apply.
func runSetTheme(ctx context.Context, args tools.Args) (string, error) {
	document, theme, err := themeToolTheme(args)
	if err != nil {
		return "", err
	}
	if !args.Bool("persist") {
		result := ThemeToolResult{Status: ThemeStatusApplied, Name: theme.Name, Theme: &document}
		if !applySessionTheme(ctx, appconfig.ThemeSelection{Theme: theme}) {
			result.Warnings = append(result.Warnings, ThemeNoEventLoopWarning)
		}
		return themeToolResultJSON(result)
	}
	path, err := appconfig.ThemeUserPath(theme.Name)
	if err != nil {
		return "", tools.NewToolError(err.Error(), ThemeCodeWriteFailed)
	}
	if !args.Bool("confirm") {
		// The first half of the two-call protocol: report the exact file and
		// colors and write nothing at all.
		return themeToolResultJSON(ThemeToolResult{
			Status: ThemeStatusConfirmationRequired,
			Name:   theme.Name,
			Path:   path,
			Theme:  &document,
		})
	}
	if !args.Bool("overwrite") {
		switch _, statErr := os.Stat(path); {
		case statErr == nil:
			return "", tools.NewToolError(fmt.Sprintf("theme file %s already exists: ask the user, then call again with overwrite: true", path), ThemeCodeExists)
		case !errors.Is(statErr, fs.ErrNotExist):
			return "", tools.NewToolError(fmt.Sprintf("inspect %s: %v", path, statErr), ThemeCodeWriteFailed)
		}
	}
	if err := writeThemeFile(path, document); err != nil {
		return "", err
	}
	result := ThemeToolResult{Status: ThemeStatusPersisted, Name: theme.Name, Path: path, Theme: &document}
	if err := SaveThemeSelection(theme.Name); err != nil {
		// The file is on disk but nothing would load it, so this is a failure
		// the model must report rather than a partial success.
		return "", tools.NewToolError(fmt.Sprintf("wrote %s, but %s could not be updated, so the theme will not load on the next launch: %v",
			path, appconfig.UserConfigDisplayPath, err), ThemeCodeWriteFailed)
	}
	if warning := appconfig.ThemeShadowedWarning(theme.Name); warning != "" {
		result.Warnings = append(result.Warnings, warning)
	}
	if !applySessionTheme(ctx, appconfig.ThemeSelection{Theme: theme, Path: path}) {
		result.Warnings = append(result.Warnings, ThemeNoEventLoopWarning)
	}
	return themeToolResultJSON(result)
}

// themeToolTheme assembles the theme document from the arguments and validates
// it with style.ParseTheme, the loader a theme file goes through. There is one
// validator on purpose: the role vocabulary, the value syntax, the reserved
// name rule, and the inherit restriction cannot drift between the tool and the
// file reader.
func themeToolTheme(args tools.Args) (ThemeToolDocument, style.Theme, error) {
	name, err := themeToolThemeName(args)
	if err != nil {
		return ThemeToolDocument{}, style.Theme{}, err
	}
	colors, err := themeToolColorLayer(args, "colors")
	if err != nil {
		return ThemeToolDocument{}, style.Theme{}, err
	}
	document := ThemeToolDocument{Name: name, Colors: colors}
	data, err := json.Marshal(document)
	if err != nil {
		return ThemeToolDocument{}, style.Theme{}, tools.NewToolError(fmt.Sprintf("encode theme %q: %v", name, err), ThemeCodeInvalidTheme)
	}
	theme, err := style.ParseTheme(name, data)
	if err != nil {
		return ThemeToolDocument{}, style.Theme{}, themeToolParseError(err)
	}
	return document, theme, nil
}

// themeToolThemeName reads the name argument. It must be one file name: a value
// containing a path separator or ending in ".json" is a --theme *path*, so a
// theme persisted under it would be written to a file the next launch never
// looks for, and "default" is the preset every load failure falls back to, so
// resolveThemeSelection ignores a user file of that name.
func themeToolThemeName(args tools.Args) (string, error) {
	name := strings.TrimSpace(args.String("name"))
	switch {
	case name == "":
		return "", tools.NewToolError("a theme needs a name", ThemeCodeInvalidTheme)
	case appconfig.IsThemePath(name) || name != filepath.Base(name) || name == "." || name == "..":
		return "", tools.NewToolError(fmt.Sprintf("theme name %q: want a single file name, not a path and not a name ending in %s", name, appconfig.ThemeFileNameSuffix), ThemeCodeInvalidTheme)
	case name == appconfig.ThemeNameDefault:
		return "", tools.NewToolError(fmt.Sprintf("theme name %q is reserved for the built-in preset, whose user file is ignored: pick another name", name), ThemeCodeInvalidTheme)
	}
	return name, nil
}

// themeToolColorLayer reads one role→value object. A missing key means the
// layer is absent; a key that is not an object of strings is a malformed layer,
// which is INVALID_THEME rather than UNKNOWN_ROLE: the role names inside are
// ParseTheme's to judge.
func themeToolColorLayer(args tools.Args, key string) (map[string]string, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return nil, nil
	}
	object, ok := raw.(map[string]any)
	if !ok {
		return nil, tools.NewToolError(fmt.Sprintf("%s: want an object of role: color pairs", key), ThemeCodeInvalidTheme)
	}
	layer := make(map[string]string, len(object))
	for role, value := range object {
		text, ok := value.(string)
		if !ok {
			return nil, tools.NewToolError(fmt.Sprintf("%s: role %q: want a color string", key, role), ThemeCodeInvalidTheme)
		}
		layer[role] = text
	}
	return layer, nil
}

// themeToolParseError maps a load error onto the code the skill documents.
func themeToolParseError(err error) error {
	code := ThemeCodeInvalidTheme
	switch {
	case errors.Is(err, style.ErrUnknownRole):
		code = ThemeCodeUnknownRole
	case errors.Is(err, style.ErrInvalidColor):
		code = ThemeCodeInvalidColor
	}
	return tools.NewToolError(err.Error(), code)
}

// applySessionTheme hands the selection to the event loop and reports whether a
// UI took it. A false means this context carries no theme-capable TurnUI: the tool is
// only registered where every turn has a gotuiTurnUI, so it is unreachable in a
// real run, and the caller reports it in the reply instead of failing work that
// already succeeded.
func applySessionTheme(ctx context.Context, selection appconfig.ThemeSelection) bool {
	ui, ok := ParentTurnUIFrom(ctx).(themeUI)
	if !ok {
		return false
	}
	ui.ThemeChanged(selection)
	return true
}

// writeThemeFile creates the user themes directory on the first persist (0700,
// the directory holds nothing but the user's own themes) and writes the
// document as indented JSON so the user can read and hand-edit it, the same
// 0644 the configuration file gets.
func writeThemeFile(path string, document ThemeToolDocument) error {
	data, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return tools.NewToolError(fmt.Sprintf("encode theme %q: %v", document.Name, err), ThemeCodeInvalidTheme)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return tools.NewToolError(fmt.Sprintf("create %s: %v", dir, err), ThemeCodeWriteFailed)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
		return tools.NewToolError(fmt.Sprintf("write %s: %v", path, err), ThemeCodeWriteFailed)
	}
	return nil
}

// saveThemeSelection makes the persisted theme this machine's launch default:
// the same line the setup form writes, merged into ~/.pollytool/config so it
// cannot clobber the other saved defaults. writeUserConfig drops the parsed
// file's cache, which is what lets the reload watcher see the new selection on
// its next look.
func SaveThemeSelection(name string) error {
	path, err := appconfig.UserConfigPath()
	if err != nil {
		return err
	}
	return appconfig.WriteUserConfig(path, map[string]string{appconfig.EnvVarTheme: name})
}

// themeToolResultJSON renders the reply. Encoding this struct cannot fail, and
// a failure must not hide the work that already happened, so the encode error
// is reported as a plain message rather than dropped.
func themeToolResultJSON(result ThemeToolResult) (string, error) {
	data, err := json.Marshal(result)
	if err != nil {
		return "", fmt.Errorf("encode set_theme reply: %w", err)
	}
	return string(data), nil
}
