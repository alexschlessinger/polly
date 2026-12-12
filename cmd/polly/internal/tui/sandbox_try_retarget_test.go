package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/sandboxprofile"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

func TestSandboxTryRequiresANewReviewAfterAPathChanges(t *testing.T) {
	for _, action := range []string{"trial", "save", "session"} {
		t.Run(action, func(t *testing.T) {
			home, state := sandboxTryState(t)
			path := filepath.Join(home, ".toolrc")
			secret := filepath.Join(home, ".ssh", "review-fixture")
			writeFile(t, path, "ordinary configuration")
			writeFile(t, secret, "fake credential")
			try, trials := scriptedTry(t, state, denied())
			p, err := try.Suggested("read ~/.toolrc", "read the tool's configuration")
			if err != nil || p.Refused != "" || p.Credential {
				t.Fatalf("initial row = %+v, %v", p, err)
			}
			try.Rows = append(try.Rows, p)
			if try.TickReads() != 1 {
				t.Fatal("ordinary read was not selected")
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(secret, path); err != nil {
				t.Fatal(err)
			}
			if action == "trial" {
				dropped, err := try.Trial(context.Background())
				if err != nil || len(dropped) != 1 || len(trials.candidates[0].ReadPaths) != 0 {
					t.Fatalf("trial applied a changed read: dropped %v, err %v, candidates %+v", dropped, err, trials.candidates)
				}
			} else if _, err := try.Allow(action == "save"); err != nil {
				t.Fatal(err)
			}
			if p.Ticked || !p.Credential || !strings.Contains(p.Refused, "start a new review") {
				t.Fatalf("changed row was not withdrawn: %+v", p)
			}
			if cfg, _, err := state.ToolRegistry.SandboxReadPolicy(); err != nil || sandbox.ReadAllowed(cfg, secret) == nil {
				t.Fatalf("changed read exposed the credential: %+v, %v", cfg, err)
			}
			if saved, err := sandboxprofile.Read(state.SandboxProfile.WS.Profile); err != nil || len(saved.Items) != 0 {
				t.Fatalf("changed read was saved: %+v, %v", saved, err)
			}
			// A fresh review names it as a credential, leaves bulk selection
			// off, and accepts only a new individual selection.
			renewed, _ := scriptedTry(t, state)
			row, err := renewed.Suggested("read ~/.toolrc", "read the credential")
			if err != nil || !row.Credential || row.Refused != "" {
				t.Fatalf("fresh row = %+v, %v", row, err)
			}
			renewed.Rows = append(renewed.Rows, row)
			if renewed.TickReads() != 0 {
				t.Fatal("bulk selection included a credential")
			}
			if err := renewed.Toggle(0); err != nil {
				t.Fatal(err)
			}
			if _, err := renewed.Allow(false); err != nil {
				t.Fatal(err)
			}
			if cfg, _, err := state.ToolRegistry.SandboxReadPolicy(); err != nil || sandbox.ReadAllowed(cfg, secret) != nil {
				t.Fatalf("fresh individual consent did not grant the read: %+v, %v", cfg, err)
			}
		})
	}
}

func TestSandboxTryRejectsRetargetingBetweenOrdinaryPaths(t *testing.T) {
	home, state := sandboxTryState(t)
	first, second, link := filepath.Join(home, "first"), filepath.Join(home, "second"), filepath.Join(home, ".toolrc")
	writeFile(t, first, "first configuration")
	writeFile(t, second, "other configuration")
	if err := os.Symlink(first, link); err != nil {
		t.Fatal(err)
	}
	try, _ := scriptedTry(t, state)
	p, err := try.Suggested("read ~/.toolrc", "read configuration")
	if err != nil || p.Refused != "" {
		t.Fatalf("initial row = %+v, %v", p, err)
	}
	try.Rows = append(try.Rows, p)
	try.TickReads()
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(second, link); err != nil {
		t.Fatal(err)
	}
	if dropped, err := try.Prepare(); err != nil || len(dropped) != 1 || p.Ticked || p.Credential {
		t.Fatalf("ordinary retarget kept its selection: %+v, dropped %v, %v", p, dropped, err)
	}
}
