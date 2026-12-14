// Package codex implements Sign in with ChatGPT for open-source clients.
package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
)

const (
	Issuer        = "https://auth.openai.com"
	dynamicClient = "dynamic_agent_client"
	planScope     = "chatgpt.tokens.use.direct"
	scopes        = "openid profile email offline_access resource.invoke " + planScope
	callbackPath  = "/auth/callback"
)

var ErrPlanAccess = errors.New("ChatGPT plan access is off. Enable plan access for this account or choose another account")

type tokens struct {
	AccessToken     string          `json:"access_token,omitempty"`
	RefreshToken    string          `json:"refresh_token,omitempty"`
	IDToken         string          `json:"id_token,omitempty"`
	Scope           string          `json:"scope,omitempty"`
	ExpiresIn       int             `json:"expires_in,omitempty"`
	TokenType       string          `json:"token_type,omitempty"`
	EarliestRefresh json.RawMessage `json:"earliest_refresh_at,omitempty"`
}

func refuseRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func (a *Accounts) post(ctx context.Context, endpoint string, form url.Values) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, 0, errors.New("codex: invalid authorization endpoint")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("codex: contacting authorization service: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return body, resp.StatusCode, err
}

func (a *Accounts) grant(ctx context.Context, id string, form url.Values) (tokens, error) {
	form.Set("client_id", id)
	form.Set("resource", DefaultBaseURL)
	body, status, err := a.post(ctx, a.issuer+"/api/accounts/oauth/token", form)
	if err != nil {
		return tokens{}, err
	}
	if status != http.StatusOK {
		// Never expose error descriptions, which may echo the grant.
		var result struct{ Error string }
		if form.Get("grant_type") == "refresh_token" && status >= 400 && status < 500 && json.Unmarshal(body, &result) == nil {
			switch result.Error {
			case "invalid_grant", "invalid_refresh_token", "token_expired", "refresh_token_expired", "refresh_token_invalidated", "refresh_token_reused":
				return tokens{}, fmt.Errorf("codex: reconnect the selected account: %w", contract.ErrNotSignedIn)
			}
		}
		return tokens{}, fmt.Errorf("codex: authorization failed (HTTP %d)", status)
	}
	var t tokens
	if json.Unmarshal(body, &t) != nil || t.AccessToken == "" || t.ExpiresIn <= 0 || t.ExpiresIn > 86400 || (t.TokenType != "" && !strings.EqualFold(t.TokenType, "bearer")) {
		return tokens{}, errors.New("codex: incomplete token response")
	}
	return t, nil
}

func (a *Accounts) revoke(ctx context.Context, r registration) error {
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt) * 250 * time.Millisecond):
			}
		}
		provider, err := a.discovery(ctx)
		if err != nil {
			continue
		}
		var config struct {
			Revocation string `json:"revocation_endpoint"`
		}
		if provider.Claims(&config) != nil || !strings.HasPrefix(config.Revocation, a.issuer+"/") {
			break
		}
		_, status, err := a.post(ctx, config.Revocation, url.Values{"client_id": {r.ClientID}, "token": {r.RefreshToken}, "token_type_hint": {"refresh_token"}})
		if err == nil && status == http.StatusOK {
			return nil
		}
		if err == nil && status < 500 {
			break
		}
	}
	return errors.New("revocation not confirmed")
}
