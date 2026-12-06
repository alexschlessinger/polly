package turnui

import (
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/termimg"
)

func TestResolveOutputCapabilities(t *testing.T) {
	tests := []struct {
		name          string
		mode          ConversationMode
		managed       bool
		stdoutTTY     bool
		env           map[string]string
		wantSurface   OutputSurface
		wantImage     termimg.Protocol
		wantTruecolor bool
	}{
		{
			name:        "managed TUI keeps existing rich behavior",
			mode:        ConversationModeREPL,
			managed:     true,
			stdoutTTY:   true,
			env:         map[string]string{"KITTY_WINDOW_ID": "1", "NO_COLOR": "1"},
			wantSurface: OutputSurfaceManagedTUI,
			wantImage:   termimg.ProtocolKitty,
		},
		{
			name:        "one shot TTY renders ANSI and kitty",
			mode:        ConversationModeOneShot,
			managed:     true, // The terminal could run the TUI, but this invocation selected one-shot mode.
			stdoutTTY:   true,
			env:         map[string]string{"KITTY_WINDOW_ID": "1"},
			wantSurface: OutputSurfaceLineANSI,
			wantImage:   termimg.ProtocolKitty,
		},
		{
			name:        "fallback TTY renders ANSI and sixel",
			mode:        ConversationModeREPL,
			stdoutTTY:   true,
			env:         map[string]string{"WT_SESSION": "1"},
			wantSurface: OutputSurfaceLineANSI,
			wantImage:   termimg.ProtocolSixel,
		},
		{
			name:        "redirected stdout is raw despite forced protocol",
			mode:        ConversationModeOneShot,
			stdoutTTY:   false,
			env:         map[string]string{"POLLYTOOL_IMAGE_PROTOCOL": "kitty"},
			wantSurface: OutputSurfaceLineRaw,
			wantImage:   termimg.ProtocolNone,
		},
		{
			name:        "dumb terminal is raw",
			mode:        ConversationModeOneShot,
			stdoutTTY:   true,
			env:         map[string]string{"TERM": "dumb", "KITTY_WINDOW_ID": "1"},
			wantSurface: OutputSurfaceLineRaw,
			wantImage:   termimg.ProtocolNone,
		},
		{
			name:        "no color retains terminal rendering and overrides forced graphics",
			mode:        ConversationModeOneShot,
			stdoutTTY:   true,
			env:         map[string]string{"NO_COLOR": "1", "POLLYTOOL_IMAGE_PROTOCOL": "sixel"},
			wantSurface: OutputSurfaceLineANSI,
			wantImage:   termimg.ProtocolNone,
		},
		{
			name:        "multiplexer keeps ANSI but disables graphics",
			mode:        ConversationModeOneShot,
			stdoutTTY:   true,
			env:         map[string]string{"TMUX": "/tmp/tmux", "KITTY_WINDOW_ID": "1"},
			wantSurface: OutputSurfaceLineANSI,
			wantImage:   termimg.ProtocolNone,
		},
		{
			name:          "COLORTERM truecolor advertises 24-bit and the 256 palette",
			mode:          ConversationModeOneShot,
			stdoutTTY:     true,
			env:           map[string]string{"TERM": "xterm-256color", "COLORTERM": "truecolor"},
			wantSurface:   OutputSurfaceLineANSI,
			wantImage:     termimg.ProtocolNone,
			wantTruecolor: true,
		},
		{
			name:          "COLORTERM direct advertises 24-bit",
			mode:          ConversationModeOneShot,
			stdoutTTY:     true,
			env:           map[string]string{"TERM": "xterm-256color", "COLORTERM": "direct"},
			wantSurface:   OutputSurfaceLineANSI,
			wantImage:     termimg.ProtocolNone,
			wantTruecolor: true,
		},
		{
			name:          "COLORTERM 24bit advertises 24-bit",
			mode:          ConversationModeOneShot,
			stdoutTTY:     true,
			env:           map[string]string{"TERM": "xterm-256color", "COLORTERM": "24bit"},
			wantSurface:   OutputSurfaceLineANSI,
			wantImage:     termimg.ProtocolNone,
			wantTruecolor: true,
		},
		{
			name:          "TERM direct suffix advertises 24-bit",
			mode:          ConversationModeOneShot,
			stdoutTTY:     true,
			env:           map[string]string{"TERM": "xterm-direct"},
			wantSurface:   OutputSurfaceLineANSI,
			wantImage:     termimg.ProtocolNone,
			wantTruecolor: true,
		},
		{
			// Emission branches only on Truecolor: a 256-color terminal
			// must not get 38;2 sequences, RGB degrades to 38;5;N there.
			name:        "TERM 256color is not truecolor",
			mode:        ConversationModeOneShot,
			stdoutTTY:   true,
			env:         map[string]string{"TERM": "xterm-256color"},
			wantSurface: OutputSurfaceLineANSI,
			wantImage:   termimg.ProtocolNone,
		},
		{
			name:        "COLORTERM naming 256 is not truecolor",
			mode:        ConversationModeOneShot,
			stdoutTTY:   true,
			env:         map[string]string{"TERM": "xterm", "COLORTERM": "256"},
			wantSurface: OutputSurfaceLineANSI,
			wantImage:   termimg.ProtocolNone,
		},
		{
			name:        "plain xterm keeps the base palette",
			mode:        ConversationModeOneShot,
			stdoutTTY:   true,
			env:         map[string]string{"TERM": "xterm"},
			wantSurface: OutputSurfaceLineANSI,
			wantImage:   termimg.ProtocolNone,
		},
		{
			// The raw and managed-TUI surfaces never emit renderer-owned SGR,
			// so they record the depth only for introspection.
			name:          "managed TUI records the depth it will not emit",
			mode:          ConversationModeREPL,
			managed:       true,
			stdoutTTY:     true,
			env:           map[string]string{"TERM": "xterm-256color", "COLORTERM": "truecolor"},
			wantSurface:   OutputSurfaceManagedTUI,
			wantImage:     termimg.ProtocolNone,
			wantTruecolor: true,
		},
		{
			name:          "redirected stdout records the depth it will not emit",
			mode:          ConversationModeOneShot,
			stdoutTTY:     false,
			env:           map[string]string{"TERM": "xterm-256color", "COLORTERM": "truecolor"},
			wantSurface:   OutputSurfaceLineRaw,
			wantImage:     termimg.ProtocolNone,
			wantTruecolor: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ResolveOutputCapabilities(tt.mode, tt.managed, tt.stdoutTTY, 132, mapGetenv(tt.env))
			if got.Surface != tt.wantSurface || got.ImageProtocol != tt.wantImage || got.Columns != 132 {
				t.Fatalf("capabilities = %#v, want surface=%v image=%v columns=132", got, tt.wantSurface, tt.wantImage)
			}
			if got.Truecolor != tt.wantTruecolor {
				t.Fatalf("color depth = Truecolor:%v, want Truecolor:%v", got.Truecolor, tt.wantTruecolor)
			}
		})
	}
}

func TestOutputCapabilitiesLineColors(t *testing.T) {
	tests := []struct {
		name   string
		caps   OutputCapabilities
		colors LineColorCapabilities
	}{
		{
			name:   "rich truecolor surface",
			caps:   OutputCapabilities{Surface: OutputSurfaceLineANSI, Truecolor: true},
			colors: LineColorCapabilities{Enabled: true, Truecolor: true},
		},
		{
			// A 256-color surface without truecolor degrades RGB to 38;5;N,
			// which is what LineColorCapabilities records: emission branches
			// only on truecolor.
			name:   "rich 256 color surface",
			caps:   OutputCapabilities{Surface: OutputSurfaceLineANSI},
			colors: LineColorCapabilities{Enabled: true},
		},
		{
			name:   "NO_COLOR disables SGR but not the recorded depth",
			caps:   OutputCapabilities{Surface: OutputSurfaceLineANSI, NoColor: true, Truecolor: true},
			colors: LineColorCapabilities{Truecolor: true},
		},
		{
			name: "raw surface disables SGR",
			caps: OutputCapabilities{Surface: OutputSurfaceLineRaw},
		},
		{
			name:   "managed TUI surface disables SGR",
			caps:   OutputCapabilities{Surface: OutputSurfaceManagedTUI, Truecolor: true},
			colors: LineColorCapabilities{Truecolor: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.caps.LineColors(); got != tt.colors {
				t.Fatalf("lineColors() = %+v, want %+v", got, tt.colors)
			}
		})
	}
}

func TestResolveOutputCapabilitiesUsesDefaultWidth(t *testing.T) {
	got := ResolveOutputCapabilities(ConversationModeOneShot, false, true, 0, mapGetenv(nil))
	if got.Columns != 80 {
		t.Fatalf("columns = %d, want 80", got.Columns)
	}
}

func TestResolveStderrMediaCapabilities(t *testing.T) {
	ansi := OutputCapabilities{Surface: OutputSurfaceLineANSI, ImageProtocol: termimg.ProtocolKitty, Columns: 100}
	if got := ResolveStderrMediaCapabilities(ansi, true, func(string) string {
		t.Fatal("should reuse already-resolved ANSI capabilities without re-reading env")
		return ""
	}); got != ansi {
		t.Fatalf("reused ANSI caps = %+v, want %+v", got, ansi)
	}

	raw := OutputCapabilities{Surface: OutputSurfaceLineRaw, Columns: 90}
	if got := ResolveStderrMediaCapabilities(raw, false, func(string) string {
		t.Fatal("should not probe env when stderr is not a TTY")
		return ""
	}); got != raw {
		t.Fatalf("non-TTY stderr caps = %+v, want %+v", got, raw)
	}

	got := ResolveStderrMediaCapabilities(raw, true, mapGetenv(map[string]string{
		"TERM":         "xterm-kitty",
		"TERM_PROGRAM": "ghostty",
	}))
	if got.Surface != OutputSurfaceLineANSI || got.ImageProtocol != termimg.ProtocolKitty {
		t.Fatalf("raw stdout + kitty stderr caps = %+v", got)
	}
}

func mapGetenv(env map[string]string) func(string) string {
	return func(key string) string { return env[key] }
}
