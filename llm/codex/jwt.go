package codex

import (
	"context"
	"errors"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"
)

type identity struct {
	Subject         string `json:"sub"`
	Email           string `json:"email"`
	AuthorizedParty string `json:"azp"`
}

func (a *Accounts) discovery(ctx context.Context) (*oidc.Provider, error) {
	provider, err := oidc.NewProvider(oidc.ClientContext(ctx, a.client), a.issuer)
	if err != nil {
		return nil, errors.New("codex: cannot verify OpenAI discovery document")
	}
	return provider, nil
}

// Only the verified ID token supplies identity. Access tokens are opaque.
func (a *Accounts) verify(ctx context.Context, raw, clientID, nonce string) (identity, error) {
	var id identity
	if raw == "" {
		return id, errors.New("codex: missing ID token")
	}
	provider, err := a.discovery(ctx)
	if err != nil {
		return id, err
	}
	var metadata struct {
		Keys string `json:"jwks_uri"`
	}
	if provider.Claims(&metadata) != nil || !strings.HasPrefix(metadata.Keys, a.issuer+"/") {
		return id, errors.New("codex: invalid signing key endpoint")
	}
	verifier := provider.Verifier(&oidc.Config{ClientID: clientID, SupportedSigningAlgs: []string{oidc.RS256}})
	token, err := verifier.Verify(ctx, raw)
	if err != nil || (nonce != "" && token.Nonce != nonce) || token.Claims(&id) != nil || id.Subject == "" || (id.AuthorizedParty != "" && id.AuthorizedParty != clientID) || (len(token.Audience) > 1 && id.AuthorizedParty == "") {
		return identity{}, errors.New("codex: ID token verification failed")
	}
	return id, nil
}
