package codex

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

// Exercise the real kernel API with synthetic grants where the process can
// both write and read its user keyring.
func TestLinuxSessionSurvivesProcessRestart(t *testing.T) {
	if dir := os.Getenv("POLLY_TEST_VOLATILE_DIR"); dir != "" {
		a, err := OpenAccounts(AccountConfig{AppName: "Keyring test", DataDir: dir, Remote: true})
		if err != nil {
			t.Fatal(err)
		}
		a.issuer = os.Getenv("POLLY_TEST_VOLATILE_ISSUER")
		if !strings.HasPrefix(a.issuer, "http://127.0.0.1:") {
			t.Fatal("expected a local test issuer")
		}
		list, err := a.List()
		if err != nil || len(list) != 1 || !list[0].PlanAccess {
			t.Fatal("session missing in new process", err)
		}
		login := a.Login(list[0].ID)
		cred, err := login.Credential(t.Context())
		if err != nil || cred.AccessToken != "opaque-linux" {
			t.Fatal("lost sign-in after restart", err)
		}
		if _, err := login.Refresh(t.Context(), cred.AccessToken); err != nil {
			t.Fatal(err)
		}
		return
	}
	ring := userKeyring{}
	probe := uuid.New().URN()
	if err := ring.replace(probe, []byte("test")); err != nil {
		if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) || errors.Is(err, unix.ENOSYS) {
			t.Skipf("Linux keyring unavailable: %v", err)
		}
		t.Fatal(err)
	}
	payload, readErr := ring.load(probe)
	if err := ring.replace(probe, nil); err != nil {
		t.Fatal(err)
	}
	if errors.Is(readErr, unix.EPERM) || errors.Is(readErr, unix.EACCES) {
		t.Skipf("Linux keyring read unavailable: %v", readErr)
	}
	if readErr != nil || string(payload) != "test" {
		t.Fatalf("keyring probe did not round trip: %q, %v", payload, readErr)
	}
	dir := t.TempDir()
	f := newFakeIssuer(t)
	a := f.accounts(t, dir, "Keyring test")
	a.volatile = ring
	acct := f.register(t, a, "linux")
	s, err := a.read()
	if err != nil {
		t.Fatal(err)
	}
	defer ring.replace(s.Host, nil)
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLinuxSessionSurvivesProcessRestart$")
	cmd.Env = append(os.Environ(), "POLLY_TEST_VOLATILE_DIR="+dir, "POLLY_TEST_VOLATILE_ISSUER="+f.URL)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("restart: %v %s", err, out)
	}
	if cred, err := a.Login(acct.ID).Credential(t.Context()); err != nil || cred.AccessToken != "renewed-linux" || f.rotations.Load() != 1 {
		t.Fatal("renewed token missing", err)
	}
}
