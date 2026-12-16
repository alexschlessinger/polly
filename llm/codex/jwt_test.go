package codex

import "testing"

func TestIDTokenVerification(t *testing.T) {
	f := newFakeIssuer(t)
	a := f.accounts(t, t.TempDir(), "Test")
	for _, invalid := range []string{"signature", "exp", "sub", "iss", "aud", "nonce"} {
		f.mu.Lock()
		f.invalid = invalid
		f.mu.Unlock()
		l, q := f.start(t, a, "", false)
		if _, err := finishLogin(t, l, q, "issued"); err == nil {
			t.Errorf("accepted invalid %s", invalid)
		}
		if list, err := a.List(); err != nil || len(list) != 0 {
			t.Fatal("stored unverified identity")
		}
	}
}
