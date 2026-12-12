package main

import (
	"bytes"
	"strconv"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/lineui"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	rw "github.com/mattn/go-runewidth"
)

func activityTestUI(t *testing.T, live bool, config *appconfig.Config) (*lineui.LineTurnUI, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("NO_COLOR", "1")
	ui := lineui.NewLineTurnUIWithCapabilities(config, nil, turnui.OutputCapabilities{Columns: 80})
	out, status := new(bytes.Buffer), new(bytes.Buffer)
	// Exercise the fallback REPL scrollback contract here. One-shot is covered separately.
	ui.Interactive = true
	ui.Writer, ui.ErrWriter = out, status
	ui.StdoutTTY, ui.StderrTTY = false, live
	ui.Start()
	t.Cleanup(ui.Stop)
	return ui, out, status
}

func lineStreamTestUI(t *testing.T, quiet, noColor bool, columns, height *int) (*lineui.LineTurnUI, *bytes.Buffer) {
	t.Helper()
	t.Setenv("TERM", "xterm-256color")
	if noColor {
		t.Setenv("NO_COLOR", "1")
	} else {
		t.Setenv("NO_COLOR", "")
	}
	out := new(bytes.Buffer)
	ui := lineui.NewLineTurnUIWithCapabilities(&appconfig.Config{Quiet: quiet}, nil, turnui.OutputCapabilities{Surface: turnui.OutputSurfaceLineANSI, Columns: *columns, NoColor: noColor})
	ui.Writer, ui.ErrWriter = out, out
	ui.Interactive = true
	ui.StdoutTTY, ui.StderrTTY, ui.SameTerminal = true, true, true
	ui.Size = func(bool) (int, int) { return *columns, *height }
	ui.Start()
	ui.StopRenderer()
	t.Cleanup(ui.Stop)
	return ui, out
}

func paintLineStream(ui *lineui.LineTurnUI) {
	ui.PaintStream()
}

func lineTestScreen(raw string) string {
	lines := []map[int]rune{{}}
	x, y := 0, 0
	for len(raw) > 0 {
		if strings.HasPrefix(raw, "\x1b[") {
			end := 2
			for end < len(raw) && !(raw[end] >= 0x40 && raw[end] <= 0x7e) {
				end++
			}
			if end == len(raw) {
				break
			}
			arg, _ := strconv.Atoi(raw[2:end])
			switch raw[end] {
			case 'A':
				y = max(0, y-max(1, arg))
			case 'K':
				if arg == 2 {
					lines[y] = map[int]rune{}
				} else {
					for col := range lines[y] {
						if col >= x {
							delete(lines[y], col)
						}
					}
				}
			}
			raw = raw[end+1:]
			continue
		}
		r, size := utf8.DecodeRuneInString(raw)
		raw = raw[size:]
		switch r {
		case '\r':
			x = 0
		case '\n':
			y++
			x = 0
			for len(lines) <= y {
				lines = append(lines, map[int]rune{})
			}
		default:
			if !unicode.IsControl(r) {
				lines[y][x] = r
				x += max(0, rw.RuneWidth(r))
			}
		}
	}
	var out []string
	for _, line := range lines {
		maxX := -1
		for x := range line {
			maxX = max(maxX, x)
		}
		var b strings.Builder
		for x := 0; x <= maxX; x++ {
			if r, ok := line[x]; ok {
				b.WriteRune(r)
				x += max(1, rw.RuneWidth(r)) - 1
			} else {
				b.WriteByte(' ')
			}
		}
		out = append(out, strings.TrimRight(b.String(), " "))
	}
	return strings.Join(out, "\n")
}

func must2[T any, U any](t T, _ U) T { return t }
