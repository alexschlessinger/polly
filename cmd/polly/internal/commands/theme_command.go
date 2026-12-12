package commands

import "github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"

func replThemeCommand(ctx *ReplCommandContext, args []string) ReplCommandResult {
	if len(args) > 2 {
		return ReplCommandResult{Err: ctx.replyLine("usage: /theme [name]")}
	}
	if ctx == nil || ctx.Managed == nil {
		// The line frontend has no color table of its own and no tick to
		// reload on, so it must not silently apply a theme it cannot keep.
		return ReplCommandResult{Err: ctx.replyLine("theme switching unavailable")}
	}
	name := ""
	if len(args) == 2 {
		name = args[1]
	}
	return ReplCommandResult{Err: ctx.replyLines(ctx.Managed.ThemeCommand(name))}
}

// completeThemeCommand offers the names /theme accepts: the built-in presets
// and the user theme files. A path is typed by hand — completing it would mean
// walking the filesystem — and only the first argument completes.
func CompleteThemeCommand(_ *ReplCommandContext, fields []string, prefix string) []string {
	if completionArgPos(fields, prefix) != 1 {
		return nil
	}
	names := appconfig.AllThemeNames()
	return matchingWords(names, prefix)
}
