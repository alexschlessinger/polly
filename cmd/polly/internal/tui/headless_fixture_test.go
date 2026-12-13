package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
)

func TestLoadHeadlessRunChecksFixtureSignals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "demo.json")
	body := `{"sessions": [{"name": "seeded", "launch": true}, {"name": "other"}], "turns": [{"steps": [{"content": "x", "mark": "m"}, {"gate": "g"}]}]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	config := &appconfig.Config{ShotScript: "-", ShotFixture: path}
	loaded, err := engine.LoadShotFixture(config)
	if err != nil {
		t.Fatal(err)
	}

	// The script's signals are checked against the fixture before play.
	script := filepath.Join(t.TempDir(), "scenario.txt")
	if err := os.WriteFile(script, []byte(":release g\n:at m 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run, err := LoadHeadlessRun(script, 80, 24, loaded.Fixture, loaded.Bus)
	if err != nil {
		t.Fatal(err)
	}
	if len(run.steps) != 2 || run.steps[0].kind != "release" || run.steps[1].kind != "at" || run.steps[1].arg != "m" {
		t.Fatalf("steps = %+v", run.steps)
	}
	for _, tc := range []struct{ line, want string }{
		{":release nope", `no gate named "nope"`},
		{":at nope", `no mark named "nope"`},
	} {
		if err := os.WriteFile(script, []byte(tc.line+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadHeadlessRun(script, 80, 24, loaded.Fixture, loaded.Bus); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.line, err, tc.want)
		}
	}
	if _, err := LoadHeadlessRun(script, 80, 24, nil, nil); err == nil || !strings.Contains(err.Error(), "needs a fixture") {
		t.Errorf("without a fixture: err = %v", err)
	}
}
