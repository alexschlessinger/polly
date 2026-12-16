package codex

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
)

func TestAccountStorageIsolationAndSignOut(t *testing.T) {
	f := newFakeIssuer(t)
	dir := t.TempDir()
	old := filepath.Join(dir, "auth.json")
	if err := os.WriteFile(old, []byte("older credentials"), 0600); err != nil {
		t.Fatal(err)
	}
	a := f.accounts(t, dir, "App One")
	b := f.accounts(t, dir, "App Two")
	first := f.register(t, a, "personal")
	second := f.register(t, a, "work")
	third := f.register(t, b, "other")
	if first.Email != second.Email || first.ID == second.ID || !first.Default || second.Default {
		t.Fatal("registrations merged")
	}
	if err := a.SetDefault(t.Context(), second.ID); err != nil {
		t.Fatal(err)
	}
	restored := f.accounts(t, dir, "App One")
	list, err := restored.List()
	if err != nil || len(list) != 2 || !list[1].Default || list[0].Default {
		t.Fatalf("default %v %v", list, err)
	}
	info, err := os.Stat(a.path)
	if err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatal("credentials not private", err)
	}
	if _, err := b.Login(first.ID).Credential(t.Context()); !errors.Is(err, contract.ErrNotSignedIn) {
		t.Fatal("app used another app's login")
	}
	if err := restored.SignOut(t.Context(), first.ID); err != nil {
		t.Fatal(err)
	}
	if f.revocations.Load() != 1 {
		t.Fatal("missing revocation")
	}
	if _, err := a.Login(first.ID).Credential(t.Context()); !errors.Is(err, contract.ErrNotSignedIn) {
		t.Fatal("signed out account still usable")
	}
	if _, err := a.Login(second.ID).Credential(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Login(third.ID).Credential(t.Context()); err != nil {
		t.Fatal(err)
	}
	l, q := f.start(t, a, first.ID, false)
	if q.Get("client_id") != "personal" || q.Has("id_token_hint") {
		t.Fatal("registration lost or hint retained")
	}
	l.Close()
	if raw, err := os.ReadFile(old); err != nil || string(raw) != "older credentials" {
		t.Fatal("legacy file changed")
	}
	f.revokeFail.Store(true)
	if err := a.SignOut(t.Context(), second.ID); err == nil || !strings.Contains(err.Error(), "not confirmed") || f.revocations.Load() != 4 {
		t.Fatal("missing revocation warning", err)
	}
	if _, ok := a.Login(second.ID).Account(); ok {
		t.Fatal("local tokens retained")
	}
}

func TestAccountRefreshAndTerminalRefusal(t *testing.T) {
	f := newFakeIssuer(t)
	a := f.accounts(t, t.TempDir(), "App")
	acct := f.register(t, a, "issued")
	l := a.Login(acct.ID)
	err := a.update(t.Context(), func(s *storeFile) (bool, error) {
		s.find(acct.ID).ExpiresAt = time.Now().Add(time.Minute)
		return true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.refreshError = "temporarily_unavailable"
	f.mu.Unlock()
	if c, err := l.Credential(t.Context()); err != nil || c.AccessToken != "opaque-issued" {
		t.Fatal("lost still-valid grant", err)
	}
	f.mu.Lock()
	f.refreshError = ""
	f.mu.Unlock()
	if c, err := l.Credential(t.Context()); err != nil || c.AccessToken != "renewed-issued" {
		t.Fatal("did not renew", err)
	}
	if s, err := a.read(); err != nil || s.find(acct.ID).RefreshToken != "replacement-issued" {
		t.Fatal("did not retain replacement", err)
	}
	other := f.register(t, a, "blocked")
	f.mu.Lock()
	f.refreshError = "invalid_grant"
	f.mu.Unlock()
	if _, err := a.Login(other.ID).Refresh(t.Context(), "opaque-blocked"); !errors.Is(err, contract.ErrNotSignedIn) || strings.Contains(err.Error(), "secret") {
		t.Fatal(err)
	}
	if _, ok := a.Login(other.ID).Account(); ok {
		t.Fatal("revoked account still active")
	}
	if _, ok := l.Account(); !ok {
		t.Fatal("other account disabled")
	}
}

func TestAccountRefreshAcrossProcesses(t *testing.T) {
	if path := os.Getenv("POLLY_FAKE_ISSUER_DIR"); path != "" {
		a, err := OpenAccounts(AccountConfig{AppName: "App", DataDir: path})
		if err != nil {
			t.Fatal(err)
		}
		a.issuer = os.Getenv("POLLY_FAKE_AUTH_URL")
		if !strings.HasPrefix(a.issuer, "http://127.0.0.1:") {
			t.Fatal("expected loopback")
		}
		cred, err := a.Login(os.Getenv("POLLY_FAKE_ACCOUNT")).Refresh(context.Background(), "opaque-issued")
		if err != nil || cred.AccessToken != "renewed-issued" {
			t.Fatal("missing renewed credential", err)
		}
		return
	}
	f := newFakeIssuer(t)
	dir := t.TempDir()
	a := f.accounts(t, dir, "App")
	acct := f.register(t, a, "issued")
	unlock, err := lockFile(t.Context(), a.path+".lock")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	_, err = a.Login(acct.ID).Refresh(ctx, "opaque-issued")
	unlock()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lock did not respect cancellation %v", err)
	}
	errc := make(chan error, 8)
	for range 4 {
		go func() {
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestAccountRefreshAcrossProcesses$")
			cmd.Env = append(os.Environ(), "POLLY_FAKE_ISSUER_DIR="+dir, "POLLY_FAKE_AUTH_URL="+f.URL, "POLLY_FAKE_ACCOUNT="+acct.ID)
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
			errc <- cmd.Run()
		}()
		go func() { _, err := a.Login(acct.ID).Refresh(t.Context(), "opaque-issued"); errc <- err }()
	}
	for range 8 {
		if err := <-errc; err != nil {
			t.Error(err)
		}
	}
	if f.rotations.Load() != 1 {
		t.Fatalf("rotated %d times", f.rotations.Load())
	}
}

func TestInvalidAccountFileIsNeverReplaced(t *testing.T) {
	f := newFakeIssuer(t)
	a := f.accounts(t, t.TempDir(), "App")
	if err := os.WriteFile(a.path, []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.StartLogin(t.Context(), "", false); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatal("invalid file accepted", err)
	}
	if raw, _ := os.ReadFile(a.path); string(raw) != "secret" {
		t.Fatal("damaged file overwritten")
	}
}

type fakeKeyring struct {
	data []byte
	fail bool
}

func (k *fakeKeyring) load(string) ([]byte, error) { return k.data, nil }
func (k *fakeKeyring) replace(_ string, v []byte) error {
	if k.fail {
		return errors.New("keyring unavailable")
	}
	k.data = v
	return nil
}

func TestIndependentHostsAndVolatileRemoteRestart(t *testing.T) {
	f := newFakeIssuer(t)
	local := f.accounts(t, t.TempDir(), "App")
	dir := t.TempDir()
	remote := f.accounts(t, dir, "App")
	ring := &fakeKeyring{}
	remote.volatile = ring
	laptop := f.register(t, local, "laptop")
	server := f.register(t, remote, "server")
	before, _ := remote.read()
	other, _ := local.read()
	if before.Host == other.Host {
		t.Fatal("shared host ID")
	}
	disk, err := os.ReadFile(remote.path)
	if err != nil || len(ring.data) == 0 {
		t.Fatal(err)
	}
	for _, v := range []string{"access_token", "id_token", "refresh_token", "opaque-server", "refresh-server"} {
		if bytes.Contains(disk, []byte(v)) || bytes.Contains(ring.data, []byte(v)) {
			t.Fatal("exposed token data")
		}
	}
	restart := f.accounts(t, dir, "App")
	restart.volatile = ring
	cred, err := restart.Login(server.ID).Refresh(t.Context(), "opaque-server")
	if err != nil || cred.AccessToken != "renewed-server" {
		t.Fatal("remote session did not survive restart", err)
	}
	if c, err := local.Login(laptop.ID).Refresh(t.Context(), "opaque-laptop"); err != nil || c.AccessToken != "renewed-laptop" {
		t.Fatal("laptop lost access", err)
	}
	if c, err := remote.Login(server.ID).Credential(t.Context()); err != nil || c.AccessToken != cred.AccessToken {
		t.Fatal("remote lost access", err)
	}
	ring.data[0] ^= 1
	if _, err := restart.List(); err == nil {
		t.Fatal("accepted damaged ciphertext")
	}
	ring.data = nil
	if _, ok := remote.Login(server.ID).Account(); ok {
		t.Fatal("lost keyring fell back to disk")
	}
	ring.fail = true
	l, q := f.start(t, remote, server.ID, false)
	if _, err := finishLogin(t, l, q, ""); err == nil {
		t.Fatal("silently saved to disk")
	}
}
