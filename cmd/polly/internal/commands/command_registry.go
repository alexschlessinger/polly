package commands

import (
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"sort"
	"strings"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
)

type ReplCommandResult struct {
	Quit bool
	Err  error
}

type replCommandFunc func(*ReplCommandContext, []string) ReplCommandResult

type replCommandCompleteFunc func(*ReplCommandContext, []string, string) []string

type ReplCommand struct {
	Name    string
	Aliases []string
	Usage   string
	Summary string
	// hidden keeps compatibility commands dispatchable without advertising
	// them in help, completion, or typo suggestions.
	Hidden bool
	// busySafe commands run immediately while a turn is in flight instead of
	// queueing behind it; their output may interleave with streaming assistant
	// text. Reserve it for read-only inspection and queue management.
	busySafe bool
	// busySafeWhen, when set, decides per invocation: /set shows settings
	// mid-turn but queues a change behind it.
	busySafeWhen func(args []string) bool
	Run          replCommandFunc
	Complete     replCommandCompleteFunc
}

type replCommandRegistry struct {
	Commands []ReplCommand
	byName   map[string]int
}

func NewReplCommandRegistry() *replCommandRegistry {
	return &replCommandRegistry{byName: make(map[string]int)}
}

// withContext returns ctx bound to this registry, a bare context when the
// caller passed none.
func (r *replCommandRegistry) withContext(ctx *ReplCommandContext) *ReplCommandContext {
	if ctx == nil {
		ctx = &ReplCommandContext{}
	}
	if ctx.Registry == nil {
		ctx.Registry = r
	}
	return ctx
}

func (r *replCommandRegistry) Register(cmd ReplCommand) {
	idx := len(r.Commands)
	r.Commands = append(r.Commands, cmd)
	r.byName[cmd.Name] = idx
	for _, alias := range cmd.Aliases {
		r.byName[alias] = idx
	}
}

func (r *replCommandRegistry) Get(name string) (ReplCommand, bool) {
	idx, ok := r.byName[strings.ToLower(name)]
	if !ok {
		return ReplCommand{}, false
	}
	return r.Commands[idx], true
}

// unknownCommandNotice builds the notice for input whose first field is not a
// registered command, suggesting the closest name for near misses.
func (r *replCommandRegistry) UnknownCommandNotice(input string) string {
	name := input
	if fields := strings.Fields(input); len(fields) > 0 {
		name = fields[0]
	}
	if suggestion := r.closestCommand(name); suggestion != "" {
		return "unknown command: " + name + " — did you mean " + suggestion + "?"
	}
	return "unknown command: " + name + " (try /help)"
}

// closestCommand returns the registered command or alias nearest to name — a
// unique prefix extension, or the closest name within edit distance 2 — or ""
// when nothing is near enough to suggest. Suggestions are display-only; a near
// miss never dispatches.
func (r *replCommandRegistry) closestCommand(name string) string {
	name = strings.ToLower(name)
	names := r.CommandNames()
	var prefixed []string
	for _, cand := range names {
		if strings.HasPrefix(cand, name) {
			prefixed = append(prefixed, cand)
		}
	}
	if len(prefixed) == 1 {
		return prefixed[0]
	}
	best, bestDist := "", 3
	for _, cand := range names {
		if d := editDistance(name, cand); d < bestDist {
			best, bestDist = cand, d
		}
	}
	return best
}

// editDistance is the Levenshtein distance between two short strings.
func editDistance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	cur := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(cur[j-1]+1, prev[j]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(rb)]
}

func (r *replCommandRegistry) Dispatch(line string, ctx *ReplCommandContext) (handled, quit bool, err error) {
	args := strings.Fields(strings.TrimSpace(line))
	if len(args) == 0 {
		return false, false, nil
	}
	cmd, ok := r.Get(args[0])
	if !ok {
		return false, false, nil
	}
	ctx = r.withContext(ctx)
	ctx.line = strings.TrimSpace(line)
	if ctx.State != nil && ctx.State.Remote != nil {
		if why, refused := appconfig.RemoteUnsupportedCommands[cmd.Name]; refused {
			return true, false, ctx.replyLine(cmd.Name + " is not available on a --backend session: " + why)
		}
	}
	// These are user commands that can run shell code, start writable agents,
	// load processes, or change sandbox grants without going through a turn.
	if planRequiresWritableMode(cmd.Name, args) {
		if err := WritablePlanAction(ctx.operationContext(), ctx.State); err != nil {
			return true, false, ctx.planError(err).Err
		}
	}
	res := cmd.Run(ctx, args)
	return true, res.Quit, res.Err
}

// busySafeCommand reports whether input is a single-line command marked safe
// to run while a turn is in flight (instead of queueing behind it).
func (r *replCommandRegistry) BusySafeCommand(input string) bool {
	if strings.Contains(input, "\n") {
		return false
	}
	fields := strings.Fields(input)
	if len(fields) == 0 {
		return false
	}
	cmd, ok := r.Get(fields[0])
	if !ok {
		return false
	}
	if cmd.busySafeWhen != nil {
		return cmd.busySafeWhen(fields)
	}
	return cmd.busySafe
}

func (r *replCommandRegistry) CommandNames() []string {
	var names []string
	for _, cmd := range r.Commands {
		if cmd.Hidden {
			continue
		}
		names = append(names, cmd.Name)
		names = append(names, cmd.Aliases...)
	}
	sort.Strings(names)
	return names
}

// helpLines is the plain /help text: the commands, then the keys by task.
func (r *replCommandRegistry) HelpLines() []string {
	return r.HelpLinesStyled(false)
}

// helpLinesStyled renders /help; with markup, names and keys keep the text
// color while their descriptions are muted, so the eye can scan one column.
func (r *replCommandRegistry) HelpLinesStyled(markup bool) []string {
	row := func(name, desc string, width int) string {
		name = fmt.Sprintf("%-*s", width, name)
		if markup {
			return "  " + style.Escape(name) + "  " + style.Styled(desc, "muted", "")
		}
		return "  " + name + "  " + desc
	}
	// Help is a reference list, so commands sort by name rather than by
	// registration order.
	var commands []ReplCommand
	for _, cmd := range r.Commands {
		if !cmd.Hidden {
			commands = append(commands, cmd)
		}
	}
	sort.Slice(commands, func(i, j int) bool { return commands[i].Name < commands[j].Name })
	width := 0
	names := make([]string, 0, len(commands))
	for _, cmd := range commands {
		name := strings.Join(append([]string{cmd.Name}, cmd.Aliases...), ", ")
		width = max(width, len(name))
		names = append(names, name)
	}
	var lines []string
	for n, cmd := range commands {
		lines = append(lines, row(names[n], cmd.Summary, width))
	}
	var groups []KeyHelpGroup
	if HelpKeyGroups != nil {
		groups = HelpKeyGroups()
	}
	width = 0
	for _, g := range groups {
		for _, k := range g.Rows {
			width = max(width, len(k.Key))
		}
	}
	for _, g := range groups {
		title := g.Title
		if markup {
			title = style.Styled(title, "", "bold")
		}
		lines = append(lines, "", title)
		for _, k := range g.Rows {
			lines = append(lines, row(k.Key, k.Desc, width))
		}
	}
	return lines
}

// KeyHelpRow is one keyboard shortcut line rendered in /help.
type KeyHelpRow struct {
	Key  string
	Desc string
}

// KeyHelpGroup is a titled group of keyboard shortcuts rendered in /help.
type KeyHelpGroup struct {
	Title string
	Rows  []KeyHelpRow
}

// HelpKeyGroups supplies the TUI's keyboard shortcut reference for /help.
var HelpKeyGroups func() []KeyHelpGroup

func (r *replCommandRegistry) HelpFor(name string) []string {
	cmd, ok := r.Get(name)
	if !ok {
		return []string{r.UnknownCommandNotice(name)}
	}
	names := append([]string{cmd.Name}, cmd.Aliases...)
	return []string{
		"usage: " + cmd.Usage,
		"aliases: " + strings.Join(names, ", "),
		"summary: " + cmd.Summary,
	}
}

func (r *replCommandRegistry) Complete(input string, ctx *ReplCommandContext) (completed string, matches []string, ok bool) {
	if !strings.HasPrefix(input, "/") || strings.Contains(input, "\t") {
		return "", nil, false
	}
	ctx = r.withContext(ctx)
	endsSpace := strings.HasSuffix(input, " ")
	fields := strings.Fields(input)
	if len(fields) == 0 {
		return "", nil, false
	}
	if len(fields) == 1 && !endsSpace {
		matches = matchingWords(r.CommandNames(), input)
		if len(matches) == 0 {
			return "", nil, false
		}
		return longestCommonPrefix(matches), matches, true
	}
	// Completing an argument: the trailing partial field, or a fresh one right
	// after a space. Completers see all typed fields so they can complete
	// positionally (e.g. tool names only after "/tools show").
	cmd, okCmd := r.Get(fields[0])
	if !okCmd || cmd.Complete == nil {
		return "", nil, false
	}
	prefix := ""
	base := fields
	if !endsSpace {
		prefix = fields[len(fields)-1]
		base = fields[:len(fields)-1]
	}
	matches = cmd.Complete(ctx, fields, prefix)
	if len(matches) == 0 {
		return "", nil, false
	}
	head := strings.Join(base, " ") + " "
	for i, match := range matches {
		matches[i] = head + match
	}
	return longestCommonPrefix(matches), matches, true
}

// completionArgPos returns which argument (1-based) of a command is being
// completed: fields holds the command name plus any typed fields, prefix the
// partial argument ("" right after a space).
func completionArgPos(fields []string, prefix string) int {
	if prefix != "" {
		return len(fields) - 1
	}
	return len(fields)
}

// argCompletion returns the choices for the argument being completed in a
// single-line slash command: the partial argument's rune range within input
// and the matching values from the command's completer. ok is false while the
// command name is still being typed or nothing remains to choose — a unique
// match is filled inline by complete, so only ambiguous lists reach the popup.
func (r *replCommandRegistry) ArgCompletion(ctx *ReplCommandContext, input string) (start, end int, matches []string, ok bool) {
	if !strings.HasPrefix(input, "/") || strings.ContainsAny(input, "\n\t") {
		return 0, 0, nil, false
	}
	ctx = r.withContext(ctx)
	endsSpace := strings.HasSuffix(input, " ")
	fields := strings.Fields(input)
	if len(fields) < 2 && !endsSpace {
		return 0, 0, nil, false
	}
	cmd, found := r.Get(fields[0])
	if !found || cmd.Complete == nil {
		return 0, 0, nil, false
	}
	prefix := ""
	if !endsSpace {
		prefix = fields[len(fields)-1]
	}
	matches = cmd.Complete(ctx, fields, prefix)
	if len(matches) < 2 {
		return 0, 0, nil, false
	}
	sort.Strings(matches)
	rs := []rune(input)
	end = len(rs)
	if endsSpace {
		start = end
	} else {
		start = end - len([]rune(prefix))
	}
	return start, end, matches, true
}

func longestCommonPrefix(ss []string) string {
	if len(ss) == 0 {
		return ""
	}
	prefix := ss[0]
	for _, s := range ss[1:] {
		for !strings.HasPrefix(s, prefix) {
			prefix = prefix[:len(prefix)-1]
		}
	}
	return prefix
}

func matchingWords(words []string, prefix string) []string {
	var matches []string
	for _, word := range words {
		if strings.HasPrefix(word, prefix) {
			matches = append(matches, word)
		}
	}
	sort.Strings(matches)
	return matches
}
