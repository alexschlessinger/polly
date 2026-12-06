package turnui

import (
	"os"
	"slices"
	"strings"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/host"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/termimg"
	"golang.org/x/term"
)

type ConversationMode int

const (
	ConversationModeOneShot ConversationMode = iota
	ConversationModeREPL
)

type OutputSurface uint8

const (
	OutputSurfaceLineRaw OutputSurface = iota
	OutputSurfaceLineANSI
	OutputSurfaceManagedTUI
)

// OutputCapabilities describes only how this process can present assistant
// output. The assistant's persisted Markdown source is independent of this
// display choice.
type OutputCapabilities struct {
	Surface       OutputSurface
	ImageProtocol termimg.Protocol
	Columns       int
	NoColor       bool
	// Truecolor is the SGR color depth of the surface. It stays advisory on
	// the raw and managed-TUI surfaces, which never emit renderer-owned SGR.
	// Emission branches only on Truecolor: 38;5;N degrades safely on a
	// terminal that does not advertise the 256 palette, while 38;2 needs the
	// truecolor probe.
	Truecolor bool
}

// LineColorCapabilities is the emission decision for one line-frontend surface:
// whether SGR may be written at all, and how deep the color may go. The line
// writers take this instead of reading the environment a second time.
type LineColorCapabilities struct {
	Enabled   bool
	Truecolor bool
}

// LineColors derives the line-frontend emission decision: raw output (piped or
// TERM=dumb) and NO_COLOR never carry SGR, whatever the terminal advertises.
func (c OutputCapabilities) LineColors() LineColorCapabilities {
	return LineColorCapabilities{
		Enabled:   c.RendersLineANSI() && !c.NoColor,
		Truecolor: c.Truecolor,
	}
}

// detectTruecolor mirrors tcell's own probe (tscreen.go newTerminfoScreen):
// COLORTERM advertises the capability directly and the terminfo name carries it
// as a suffix. Only truecolor is probed: emission branches on it alone, since
// a non-truecolor surface degrades RGB to 38;5;N, which every color terminal
// accepts.
func detectTruecolor(getenv func(string) string) bool {
	colorTerm := strings.TrimSpace(getenv("COLORTERM"))
	termName := strings.TrimSpace(getenv("TERM"))
	return slices.Contains([]string{"truecolor", "direct", "24bit"}, colorTerm) ||
		strings.HasSuffix(termName, "-direct") || strings.HasSuffix(termName, "-truecolor")
}

func (c OutputCapabilities) RendersMarkdown() bool {
	return c.Surface == OutputSurfaceLineANSI || c.Surface == OutputSurfaceManagedTUI
}

func (c OutputCapabilities) RendersLineANSI() bool {
	return c.Surface == OutputSurfaceLineANSI
}

func (c OutputCapabilities) InterpretsLocalImages() bool {
	return c.RendersMarkdown()
}

func OutputCapabilitiesForRun(mode ConversationMode, managedREPL bool) OutputCapabilities {
	stdoutFD := int(os.Stdout.Fd())
	columns := 80
	if width, _, err := term.GetSize(stdoutFD); err == nil && width > 0 {
		columns = width
	}
	return ResolveOutputCapabilities(mode, managedREPL, host.TerminalFD(stdoutFD), columns, os.Getenv)
}

func ResolveOutputCapabilities(
	mode ConversationMode,
	managedREPL bool,
	stdoutTTY bool,
	columns int,
	getenv func(string) string,
) OutputCapabilities {
	if columns <= 0 {
		columns = 80
	}
	if mode == ConversationModeREPL && managedREPL {
		return OutputCapabilities{
			Surface:       OutputSurfaceManagedTUI,
			ImageProtocol: termimg.DetectProtocol(getenv),
			Columns:       columns,
			Truecolor:     detectTruecolor(getenv),
		}
	}
	return ResolveLineOutputCapabilities(stdoutTTY, columns, getenv)
}

func ResolveLineOutputCapabilities(tty bool, columns int, getenv func(string) string) OutputCapabilities {
	if columns <= 0 {
		columns = 80
	}
	truecolor := detectTruecolor(getenv)
	termName := strings.TrimSpace(getenv("TERM"))
	if !tty || strings.EqualFold(termName, "dumb") {
		return OutputCapabilities{Surface: OutputSurfaceLineRaw, Columns: columns, Truecolor: truecolor}
	}

	caps := OutputCapabilities{
		Surface:       OutputSurfaceLineANSI,
		ImageProtocol: termimg.DetectProtocol(getenv),
		Columns:       columns,
		NoColor:       getenv("NO_COLOR") != "",
		Truecolor:     truecolor,
	}
	if caps.NoColor {
		caps.ImageProtocol = termimg.ProtocolNone
	}
	return caps
}

func ResolveStderrMediaCapabilities(stdoutCaps OutputCapabilities, stderrTTY bool, getenv func(string) string) OutputCapabilities {
	if stdoutCaps.RendersLineANSI() || !stderrTTY {
		return stdoutCaps
	}
	columns := stdoutCaps.Columns
	if width, _, err := term.GetSize(int(os.Stderr.Fd())); err == nil && width > 0 {
		columns = width
	}
	return ResolveLineOutputCapabilities(true, columns, getenv)
}
