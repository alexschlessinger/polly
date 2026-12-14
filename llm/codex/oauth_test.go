package codex

import (
	"errors"
	"testing"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
)

func TestIdentityOnlyCannotUseCatalogOrSendHistory(t *testing.T) {
	f := newFakeIssuer(t)
	f.mu.Lock()
	f.scope = "openid email"
	f.mu.Unlock()
	a := f.accounts(t, t.TempDir(), "Test")
	acct := f.register(t, a, "workspace")
	if !acct.SignedIn || acct.PlanAccess || acct.Default {
		t.Fatalf("identity-only account %v", acct)
	}
	login := a.Login(acct.ID)
	b := newFakeBackend(t)
	if _, err := ListModels(t.Context(), b.Client(), contract.ModelTarget{BaseURL: b.baseURL()}, login); !errors.Is(err, ErrPlanAccess) {
		t.Fatal(err)
	}
	if _, err := contract.Complete(t.Context(), newTestProvider(t, b, login), userRequest("model", "history")); err == nil || b.count() != 0 {
		t.Fatal("sent history without plan consent")
	}
	f.mu.Lock()
	f.scope = scopes
	f.mu.Unlock()
	l, q := f.start(t, a, acct.ID, true)
	if q.Get("force_reconsent") != "true" {
		t.Fatal("missing explicit consent")
	}
	if updated, err := finishLogin(t, l, q, ""); err != nil || !updated.PlanAccess || !updated.Default {
		t.Fatal("grant not enabled", err)
	}
}
