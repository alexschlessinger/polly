package lineui

import (
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/messages"
	ui "github.com/metaspartan/gotui/v5"
)

func bashCall(id, command string) messages.ChatMessageToolCall {
	return messages.ChatMessageToolCall{ID: id, Name: "bash", Arguments: fmt.Sprintf(`{"command":%q}`, command)}
}

func plainStyledText(s string) string {
	var rendered strings.Builder
	for _, c := range style.ParseCells(s, ui.NewStyle(ui.ColorWhite)) {
		if c.Rune != '\u200b' {
			rendered.WriteRune(c.Rune)
		}
	}
	return rendered.String()
}

func writeImageFixture(t *testing.T, path string, width, height int) {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(20 * x), G: uint8(30 * y), B: 180, A: 255})
		}
	}
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(file, img); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}
