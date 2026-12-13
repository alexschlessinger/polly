package engine

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
)

// sandboxTryOutputLines bounds the output the line frontend prints.
const sandboxTryOutputLines = 40

const sandboxTryAnswers = "answers: tick <n>[,<n>] · reads (tick every read) · try (again, with the ticked) · save (to the workspace profile) · session (this session only) · output · list · cancel"

// SandboxTryTextIO supplies the line-oriented I/O callbacks for reviewing a
// SandboxTry as text.
type SandboxTryTextIO struct {
	Ctx              context.Context
	ReplyLine        func(string) error
	ReadInput        func(prompt string) (string, error)
	OnSandboxChanged func()
}

func (io SandboxTryTextIO) context() context.Context {
	if io.Ctx != nil {
		return io.Ctx
	}
	return context.Background()
}

func (io SandboxTryTextIO) replyLine(line string) error {
	if io.ReplyLine == nil {
		return nil
	}
	return io.ReplyLine(line)
}

func (io SandboxTryTextIO) replyLines(lines []string) error {
	for _, line := range lines {
		if err := io.replyLine(line); err != nil {
			return err
		}
	}
	return nil
}

// CommandLine shows a command on one line.
func CommandLine(command string) string {
	return strings.ReplaceAll(strings.TrimSpace(command), "\n", " ⏎ ")
}

// ReviewSandboxTryLines runs /sandbox try as text: a trial, its review
// printed, then the user's answers until they allow or cancel. Where nothing
// can be asked it prints the review and allows nothing.
func ReviewSandboxTryLines(io SandboxTryTextIO, try *SandboxTry) []string {
	if err := trialSandboxTryLines(io, try); err != nil {
		return []string{"sandbox try: the trial did not run: " + err.Error()}
	}
	if io.ReadInput == nil {
		return []string{"sandbox try: nothing allowed; answering needs a terminal, and /sandbox allow adds an item by hand"}
	}
	_, lines := answerSandboxTryLines(io, try)
	return lines
}

// ReviewSandboxProposalLines reviews a model's proposal for /sandbox-init as
// text: its items printed, then the user's answers, which io must be able to
// read. It returns how the review ended.
func ReviewSandboxProposalLines(io SandboxTryTextIO, try *SandboxTry) string {
	_ = io.replyLines(sandboxTryReviewLines(try))
	outcome, lines := answerSandboxTryLines(io, try)
	_ = io.replyLines(lines)
	return outcome
}

// trialSandboxTryLines runs the review's next trial and prints what it saw.
func trialSandboxTryLines(io SandboxTryTextIO, try *SandboxTry) error {
	start := fmt.Sprintf("%s: trial %d: running %s", try.Name(), len(try.Trials)+1, CommandLine(try.Command))
	if with := try.Ticked(); with > 0 {
		start += fmt.Sprintf(" with %d ticked %s", with, turnui.PluralWord(with, "item", "items"))
	}
	if err := io.replyLine(start); err != nil {
		return err
	}
	dropped, err := try.Trial(io.context())
	for _, p := range dropped {
		_ = io.replyLine(fmt.Sprintf("%s: unticked %s, since the rules now refuse it: %s", try.Name(), p.Label(), p.Refused))
	}
	if err != nil {
		return err
	}
	return io.replyLines(sandboxTryReviewLines(try))
}

// answerSandboxTryLines reads the user's answers to a review, running
// another trial when they ask, until they allow or cancel: how the review
// ended, and the lines to print.
func answerSandboxTryLines(io SandboxTryTextIO, try *SandboxTry) (outcome string, lines []string) {
	for {
		answer, err := io.ReadInput(try.Name() + "> ")
		if err != nil {
			return SandboxReviewCancelled, []string{try.Name() + ": nothing allowed"}
		}
		verb, rest, _ := strings.Cut(strings.TrimSpace(answer), " ")
		switch verb {
		case "tick", "t":
			for _, field := range strings.FieldsFunc(rest, func(r rune) bool { return r == ',' || unicode.IsSpace(r) }) {
				n, err := strconv.Atoi(field)
				if err != nil {
					_ = io.replyLine(try.Name() + ": tick takes row numbers, such as tick 1,3")
					continue
				}
				if err := try.Toggle(n - 1); err != nil {
					_ = io.replyLine(try.Name() + ": " + err.Error())
				}
			}
			_ = io.replyLines(sandboxTryRowLines(try, false))
		case "reads":
			n := try.TickReads()
			_ = io.replyLine(fmt.Sprintf("%s: ticked %d %s", try.Name(), n, turnui.PluralWord(n, "read", "reads")))
			_ = io.replyLines(sandboxTryRowLines(try, false))
		case "try", "again":
			if err := trialSandboxTryLines(io, try); err != nil {
				_ = io.replyLine(try.Name() + ": the trial did not run: " + err.Error())
			}
		case "save", "session":
			lines, err := try.Allow(verb == "save")
			if err != nil {
				_ = io.replyLine(try.Name() + ": " + err.Error())
				continue
			}
			if io.OnSandboxChanged != nil {
				io.OnSandboxChanged()
			}
			if verb == "save" {
				return SandboxReviewSaved, lines
			}
			return SandboxReviewSession, lines
		case "output", "o":
			_ = io.replyLines(sandboxTryOutputText(try))
		case "list", "l":
			_ = io.replyLines(sandboxTryReviewLines(try))
		case "cancel", "q", "quit":
			return SandboxReviewCancelled, []string{try.Name() + ": nothing allowed"}
		default:
			_ = io.replyLine(sandboxTryAnswers)
		}
	}
}

// sandboxTryReviewLines is the review printed as text: the last trial's
// result and notes, or before any trial what the model proposes, then the
// rows, numbered for tick, with what each means.
func sandboxTryReviewLines(try *SandboxTry) []string {
	n := len(try.Trials)
	var lines []string
	if n == 0 {
		lines = append(lines, fmt.Sprintf("%s: the model proposes %d %s for %s; nothing is allowed until you tick it and save",
			try.Name(), len(try.Rows), turnui.PluralWord(len(try.Rows), "item", "items"), CommandLine(try.Command)))
	} else {
		lines = append(lines, "  "+try.Trials[n-1].Summary(n))
	}
	for _, note := range try.Notes() {
		lines = append(lines, "  "+note)
	}
	if len(try.Rows) == 0 {
		lines = append(lines, "  The command drew no denial polly could see, so there is nothing to allow.")
	}
	lines = append(lines, sandboxTryRowLines(try, true)...)
	return append(lines, sandboxTryAnswers)
}

// sandboxTryRowLines lists the rows, with each one's explanation when
// details is set.
func sandboxTryRowLines(try *SandboxTry, details bool) []string {
	var lines []string
	for i, p := range try.Rows {
		box := "[ ]"
		switch {
		case p.Refused != "":
			box = " - "
		case p.Ticked:
			box = "[x]"
		}
		line := fmt.Sprintf("  %d. %s %s", i+1, box, p.Label())
		if badge := p.Badge(); badge != "" {
			line += " · " + badge
		}
		lines = append(lines, line)
		if details {
			for _, detail := range slices.DeleteFunc(append([]string{p.ReasonLine()}, p.Details()...), func(s string) bool { return s == "" }) {
				lines = append(lines, "       "+detail)
			}
		}
	}
	return lines
}

// sandboxTryOutputText is the end of the last trial's output.
func sandboxTryOutputText(try *SandboxTry) []string {
	if len(try.Trials) == 0 {
		return []string{try.Name() + ": no trial has run yet; try runs one"}
	}
	output := try.Trials[len(try.Trials)-1].Result.Output
	if output == "" {
		return []string{try.Name() + ": the command printed nothing"}
	}
	lines := strings.Split(output, "\n")
	if len(lines) > sandboxTryOutputLines {
		lines = append([]string{fmt.Sprintf("… the last %d lines of %d:", sandboxTryOutputLines, len(lines))}, lines[len(lines)-sandboxTryOutputLines:]...)
	}
	return lines
}
