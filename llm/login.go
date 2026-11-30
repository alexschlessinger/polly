package llm

import (
	"fmt"
	"strings"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
)

// Login is a sign-in a provider draws its credential from at request time,
// as a provider served on a subscription plan does; Credential and Account
// describe it. ErrNotSignedIn is the refusal when the sign-in is missing,
// and ErrLoginClosed reports an interactive sign-in closed before completion.
type (
	Login        = contract.Login
	Credential   = contract.Credential
	Account      = contract.Account
	BrowserLogin = contract.BrowserLogin
	DeviceLogin  = contract.DeviceLogin
	LoginStore   = contract.LoginStore
)

var (
	ErrNotSignedIn = contract.ErrNotSignedIn
	ErrLoginClosed = contract.ErrLoginClosed
)

// WithLogin gives the provider named by prefix its sign-in. A provider
// that needs one refuses requests until it is given.
func WithLogin(provider string, login Login) ClientOption {
	return func(c *clientConfig) {
		if c.logins == nil {
			c.logins = map[string]Login{}
		}
		c.logins[strings.ToLower(strings.TrimSpace(provider))] = login
	}
}

// LoginProviders lists the public providers authenticated by interactive
// sign-in rather than an API key, in canonical order.
func LoginProviders() []string {
	var out []string
	for _, entry := range providerOrder() {
		if !entry.spec.internal && entry.spec.signIn {
			out = append(out, entry.name)
		}
	}
	return out
}

// LoginProviderLabel returns the human-readable account label for a sign-in
// provider, falling back to provider when none is configured.
func LoginProviderLabel(provider string) string {
	name := strings.ToLower(strings.TrimSpace(provider))
	if label := providerFor(name).loginLabel; label != "" {
		return label
	}
	return name
}

// OpenLoginStore opens the persistent sign-in store for provider at path.
func OpenLoginStore(provider, path string) (LoginStore, error) {
	name := strings.ToLower(strings.TrimSpace(provider))
	spec := providerFor(name)
	if !spec.signIn || spec.openLoginStore == nil {
		return nil, fmt.Errorf("provider %q does not support interactive sign-in", provider)
	}
	return spec.openLoginStore(path), nil
}

// ProviderRequiresLogin reports whether model's provider is served on a
// sign-in rather than an API key.
func ProviderRequiresLogin(model string) bool {
	provider, _, _ := strings.Cut(model, "/")
	return providerFor(provider).signIn
}

// LoginRequired reports whether a request for model would be refused for
// lack of a sign-in: its provider needs one and none is in place.
func (m *MultiPass) LoginRequired(model string) bool {
	provider, _, ok := strings.Cut(model, "/")
	if !ok {
		return false
	}
	spec := m.providers[strings.ToLower(provider)]
	return spec.signIn && !spec.signedIn()
}

// Account describes the sign-in a provider is using, without revealing
// credential material; ok is false when the provider has none or needs
// none.
func (m *MultiPass) Account(provider string) (Account, bool) {
	spec := m.providers[strings.ToLower(strings.TrimSpace(provider))]
	if spec.login == nil {
		return Account{}, false
	}
	return spec.login.Account()
}
