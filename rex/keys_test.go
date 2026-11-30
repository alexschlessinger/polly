package rex

import (
	"reflect"
	"testing"
)

func TestParseKeyEvent(t *testing.T) {
	cases := []struct {
		spec string
		want keyEvent
	}{
		{
			spec: "enter",
			want: keyEvent{Key: "enter", Action: "press"},
		},
		{
			spec: "ctrl+c",
			want: keyEvent{Key: "key_c", Mods: "ctrl", UnshiftedCodepoint: 'c', Action: "press"},
		},
		{
			spec: "shift+g",
			want: keyEvent{Key: "key_g", Mods: "shift", ConsumedMods: "shift", Text: "G", UnshiftedCodepoint: 'g', Action: "press"},
		},
		{
			spec: "G",
			want: keyEvent{Key: "key_g", Mods: "shift", ConsumedMods: "shift", Text: "G", UnshiftedCodepoint: 'g', Action: "press"},
		},
		{
			spec: "ctrl+shift+alt+cmd+tab",
			want: keyEvent{Key: "tab", Mods: "shift+ctrl+alt+super", Action: "press"},
		},
		{
			spec: "space",
			want: keyEvent{Key: "space", Text: " ", UnshiftedCodepoint: ' ', Action: "press"},
		},
		{
			spec: "ctrl+space",
			want: keyEvent{Key: "space", Mods: "ctrl", UnshiftedCodepoint: ' ', Action: "press"},
		},
		{
			spec: "+",
			want: keyEvent{Key: "equal", Mods: "shift", ConsumedMods: "shift", Text: "+", UnshiftedCodepoint: '=', Action: "press"},
		},
		{
			spec: "ctrl++",
			want: keyEvent{Key: "equal", Mods: "shift+ctrl", UnshiftedCodepoint: '=', Action: "press"},
		},
		{
			spec: "f12",
			want: keyEvent{Key: "f12", Action: "press"},
		},
		{
			spec: "alt+up",
			want: keyEvent{Key: "arrow_up", Mods: "alt", Action: "press"},
		},
		{
			spec: "cmd+[KeyK]",
			want: keyEvent{Key: "key_k", Mods: "super", Action: "press"},
		},
		{
			spec: "[Slash]",
			want: keyEvent{Key: "slash", Action: "press"},
		},
		{
			spec: "[ArrowDown]",
			want: keyEvent{Key: "arrow_down", Action: "press"},
		},
		{
			spec: "[F12]",
			want: keyEvent{Key: "f12", Action: "press"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.spec, func(t *testing.T) {
			got, err := parseKeyEvent(tc.spec)
			if err != nil {
				t.Fatalf("parseKeyEvent(%q): %v", tc.spec, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("parseKeyEvent(%q) = %+v, want %+v", tc.spec, got, tc.want)
			}
		})
	}

	for _, bad := range []string{"", "notakey", "[UnknownPhysicalKey]"} {
		if _, err := parseKeyEvent(bad); err == nil {
			t.Fatalf("parseKeyEvent(%q) succeeded, want error", bad)
		}
	}
}
