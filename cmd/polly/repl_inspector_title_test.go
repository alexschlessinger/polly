package main

import (
	"image"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
)

func TestInspectorTitleReservesActions(t *testing.T) {
	progress := []inspectorHeaderAction{{"Stop", "stop", true, false}}
	both := []inspectorHeaderAction{{"Stop", "stop", true, false}, {"Approve", "review", true, true}}
	for _, tc := range []struct {
		name, title, status, want string
		width                     int
		actions                   []inspectorHeaderAction
	}{
		{"short", "Agent", "bash 4s", "‹ Agent · Stop                             bash 4s", 50, progress},
		{"long", "A very long agent title", "", "‹ A very long ag… · Stop", 24, progress},
		{"unicode", "調査 e\u0301 long name", "", "‹ 調査 e\u0301 long n… · Stop", 23, progress},
		{"literal markup", "[note] code", "", "‹ [note] code · Stop", 50, progress},
		{"minimum title", "Agent", "approval", "‹ … · Stop · Approve", 20, both},
		{"overflow controls stay single line", "Agent", "approval", "‹ … · Stop", 16, both},
		{"canceling", "Agent", "stopping", "‹ Agent · Stop                            stopping", 50, []inspectorHeaderAction{{"Stop", "stop", false, false}}},
		{"approval", "Agent", "approval", "‹ Agent · Stop · Approve                  approval", 50, both},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin := image.Pt(7, 3)
			b := inspectorHeaderBuilder{width: tc.width, origin: origin}
			b.agentTitle(tc.title, tc.actions, tc.status, "muted", false)
			header := b.layout(10)
			if got := plainStyledText(header.text); got != tc.want || header.rows != 1 {
				t.Fatalf("heading %q (%d rows), want %q (1 row)", got, header.rows, tc.want)
			}
			checkInspectorHeaderGeometry(t, header, image.Rectangle{Min: origin, Max: origin.Add(image.Pt(tc.width, header.rows))})
			if title := headerButton(header.buttons, "parent"); title.Empty() || title.Min != origin {
				t.Fatalf("truncated title lost its parent link: %v", title)
			}
			for _, action := range tc.actions {
				if !strings.Contains(tc.want, action.label) {
					continue
				}
				if button := headerButton(header.buttons, action.action); button.Empty() == action.enabled {
					t.Fatalf("action %q enabled=%v has hitbox %v", action.action, action.enabled, button)
				}
				if !action.enabled && !strings.Contains(header.text, style.Styled(action.label, "muted", "")) {
					t.Fatalf("disabled action not muted: %s", header.text)
				}
				if action.selected && !strings.Contains(header.text, style.Styled(action.label, "active", "bold")) {
					t.Fatalf("approval action lost its emphasis: %s", header.text)
				}
			}
		})
	}
}
