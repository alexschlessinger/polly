package codex

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"golang.org/x/oauth2"
)

// StartLogin registers a new workspace when id is empty or reconnects the named
// registration. Request consent again only on an explicit enable-plan action.
func (a *Accounts) StartLogin(ctx context.Context, id string, enablePlan bool) (contract.BrowserLogin, error) {
	return a.StartLoginOnPort(ctx, id, enablePlan, 0)
}

// StartLoginOnPort reserves a specific loopback port for SSH local forwarding.
// Port zero lets the operating system pick a free port.
func (a *Accounts) StartLoginOnPort(ctx context.Context, id string, enablePlan bool, port int) (contract.BrowserLogin, error) {
	host, r, err := a.prepare(ctx, id)
	if err != nil {
		return nil, err
	}
	l := &login{accounts: a, selected: r, host: host, nonce: rand.Text(), verifier: oauth2.GenerateVerifier(), state: rand.Text(), result: make(chan callback, 1)}
	q := url.Values{
		"client_id": {dynamicClient}, "ext_agent_host_id": {host}, "response_type": {"code"},
		"scope": {scopes}, "resource": {DefaultBaseURL}, "state": {l.state}, "nonce": {l.nonce},
		"code_challenge_method": {"S256"}, "code_challenge": {oauth2.S256ChallengeFromVerifier(l.verifier)},
	}
	if id == "" {
		q.Set("agent_name_hint", a.app)
	} else {
		q.Set("client_id", r.ClientID)
		if r.IDToken != "" {
			q.Set("id_token_hint", r.IDToken)
		}
		if r.Email != "" {
			q.Set("login_hint", r.Email)
		}
		if enablePlan {
			q.Set("force_reconsent", "true")
		}
	}
	if err := l.listen(ctx, q, port); err != nil {
		return nil, err
	}
	return l, nil
}

type login struct {
	accounts                                     *Accounts
	selected                                     registration
	nonce, state, verifier, host, link, callback string
	server                                       *http.Server
	result                                       chan callback
	ctx                                          context.Context
	cancel                                       context.CancelFunc
}

func (l *login) URL() string      { return l.link }
func (l *login) Callback() string { return l.callback }
func (l *login) Close()           { l.cancel(); l.server.Close() }

func (l *login) Wait(ctx context.Context) (contract.Account, error) {
	defer l.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(l.ctx, cancel)
	defer stop()
	select {
	case <-ctx.Done():
		if l.ctx.Err() != nil {
			return contract.Account{}, contract.ErrLoginClosed
		}
		return contract.Account{}, ctx.Err()
	case cb := <-l.result:
		if cb.err != nil {
			return contract.Account{}, cb.err
		}
		t, err := l.accounts.grant(ctx, cb.client, url.Values{"grant_type": {"authorization_code"}, "code": {cb.code}, "code_verifier": {l.verifier}, "redirect_uri": {l.callback}})
		if err != nil {
			return contract.Account{}, err
		}
		id, err := l.accounts.verify(ctx, t.IDToken, cb.client, l.nonce)
		if err != nil {
			return contract.Account{}, err
		}
		return l.save(ctx, cb.client, t, id)
	}
}

func (l *login) save(ctx context.Context, client string, t tokens, id identity) (contract.Account, error) {
	var acct contract.Account
	err := l.accounts.update(ctx, func(s *storeFile) (bool, error) {
		if s.Host != l.host {
			return false, errors.New("codex: host changed during sign-in")
		}
		var r *registration
		for i := range s.Registrations {
			existing := &s.Registrations[i]
			if existing.ClientID == client {
				r = existing
				break
			}
		}
		if r == nil {
			if l.selected.ID != "" {
				return false, contract.ErrNotSignedIn
			}
			s.Registrations = append(s.Registrations, registration{ID: strings.ToLower(rand.Text()[:12]), ClientID: client, Subject: id.Subject})
			r = &s.Registrations[len(s.Registrations)-1]
		} else if r.Subject != id.Subject || l.selected.ID != "" && r.ID != l.selected.ID {
			return false, errors.New("codex: authorization returned a different account")
		}
		if id.Email != "" {
			r.Email = strings.Map(func(r rune) rune {
				if unicode.IsControl(r) {
					return -1
				}
				return r
			}, id.Email)
		}
		r.tokens = t
		r.ExpiresAt = time.Now().Add(time.Duration(t.ExpiresIn) * time.Second)
		acct = r.account()
		if s.Default == "" && acct.PlanAccess {
			s.Default = r.ID
		}
		acct.Default = s.Default == r.ID
		return true, nil
	})
	return acct, err
}
