package codex

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/alexschlessinger/pollytool/internal/safefile"
	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"github.com/google/uuid"
)

// AccountConfig identifies an application and a private directory on this host.
type AccountConfig struct {
	AppName, DataDir string
	// Remote requires volatile credential storage on a self-hosted Linux machine.
	Remote bool
}

type Accounts struct {
	volatile          volatileStore
	app, path, issuer string
	client            *http.Client
}

type storeFile struct {
	WrappingKey        []byte `json:"wrapping_key,omitempty"`
	Version            int
	App, Host, Default string
	Registrations      []registration
}
type registration struct {
	ID, ClientID, Subject, Email string
	ExpiresAt                    time.Time
	tokens
}

func (r registration) account() contract.Account {
	return contract.Account{ID: r.ID, Email: r.Email, ExpiresAt: r.ExpiresAt, SignedIn: r.AccessToken != "",
		PlanAccess: slices.Contains(strings.Fields(r.Scope), planScope)}
}

func (s *storeFile) find(id string) *registration {
	for i := range s.Registrations {
		if s.Registrations[i].ID == id {
			return &s.Registrations[i]
		}
	}
	return nil
}

func OpenAccounts(c AccountConfig) (*Accounts, error) {
	name := strings.TrimSpace(c.AppName)
	if name == "" || strings.IndexFunc(name, unicode.IsControl) >= 0 || !filepath.IsAbs(c.DataDir) {
		return nil, errors.New("codex: provide an application name and an absolute private data directory")
	}
	sum := sha256.Sum256([]byte(name))
	dir, err := resolveDataDir(c.DataDir)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "chatgpt-"+hex.EncodeToString(sum[:12])+".json")
	a := &Accounts{app: name, path: path, issuer: Issuer, client: &http.Client{Timeout: 20 * time.Second, CheckRedirect: refuseRedirect}}
	if c.Remote {
		a.volatile = userKeyring{}
	}
	return a, nil
}

func resolveDataDir(path string) (string, error) {
	// Resolve system aliases such as macOS /var before the no-follow walk.
	dir := filepath.Clean(path)
	var missing []string
	for {
		resolved, err := filepath.EvalSymlinks(dir)
		if err == nil {
			dir = resolved
			break
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(dir) == dir {
			return "", fmt.Errorf("codex: resolve data directory: %w", err)
		}
		missing = append(missing, filepath.Base(dir))
		dir = filepath.Dir(dir)
	}
	for i := len(missing) - 1; i >= 0; i-- {
		dir = filepath.Join(dir, missing[i])
	}
	return dir, nil
}

func (a *Accounts) read() (*storeFile, error) {
	f, err := safefile.OpenRegular(a.path, os.O_RDONLY, 0)
	if errors.Is(err, os.ErrNotExist) {
		return &storeFile{Version: 1, App: a.app}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("codex: open accounts: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("codex: account file must be private (0600)")
	}
	var s storeFile
	data, err := io.ReadAll(io.LimitReader(f, 8<<20))
	if err != nil || json.Unmarshal(data, &s) != nil || s.App != a.app || s.Version != 1 || s.Host == "" {
		return nil, errors.New("codex: invalid account file")
	}
	if a.volatile != nil && s.WrappingKey == nil {
		return nil, errors.New("codex: refusing to use disk credentials over SSH")
	}
	if s.WrappingKey != nil {
		store := a.volatile
		if store == nil {
			store = userKeyring{}
		}
		if err := s.loadSecrets(store); err != nil {
			return nil, err
		}
	}
	return &s, nil
}

// Serialize the entire read/rotate/replace operation, including across processes.
func (a *Accounts) update(ctx context.Context, edit func(*storeFile) (bool, error)) error {
	dir := filepath.Dir(a.path)
	if err := safefile.MkdirAllNoFollow(dir, 0700); err != nil {
		return fmt.Errorf("codex: create account directory: %w", err)
	}
	unlock, err := lockFile(ctx, a.path+".lock")
	if err != nil {
		return fmt.Errorf("codex: lock accounts: %w", err)
	}
	defer unlock()
	s, err := a.read()
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	changed, opErr := edit(s)
	if !changed {
		return opErr
	}
	tmp, err := os.CreateTemp(dir, ".chatgpt-*")
	if err != nil {
		return fmt.Errorf("codex: create account file: %w", err)
	}
	defer os.Remove(tmp.Name())
	if a.volatile != nil || s.WrappingKey != nil {
		store := a.volatile
		if store == nil {
			store = userKeyring{}
		}
		if err = s.saveSecrets(store); err != nil {
			tmp.Close()
			return err
		}
	}
	if err = json.NewEncoder(tmp).Encode(s); err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), a.path)
	}
	if err != nil {
		return fmt.Errorf("codex: save accounts: %w", err)
	}
	return opErr
}

// List includes signed-out registrations so they can be reconnected.
func (a *Accounts) List() ([]contract.Account, error) {
	s, err := a.read()
	if err != nil {
		return nil, err
	}
	var list []contract.Account
	for _, r := range s.Registrations {
		item := r.account()
		item.Default = r.ID == s.Default
		list = append(list, item)
	}
	return list, nil
}

func (a *Accounts) SetDefault(ctx context.Context, id string) error {
	return a.update(ctx, func(s *storeFile) (bool, error) {
		r := s.find(id)
		if err := r.available(); err != nil {
			return false, err
		}
		s.Default = id
		return true, nil
	})
}

func (a *Accounts) SignOut(ctx context.Context, id string) error {
	return a.update(ctx, func(s *storeFile) (bool, error) {
		r := s.find(id)
		if r == nil {
			return false, contract.ErrNotSignedIn
		}
		var warning error
		if r.RefreshToken != "" && a.revoke(ctx, *r) != nil {
			warning = errors.New("signed out locally. Remote revocation was not confirmed. Disconnect the app in ChatGPT Settings")
		}
		r.clear()
		return true, warning
	})
}

func (r *registration) clear() {
	r.tokens = tokens{}
	r.ExpiresAt = time.Time{}
}
func (r *registration) available() error {
	if r == nil || r.AccessToken == "" {
		return fmt.Errorf("codex: reconnect the selected account or explicitly switch accounts: %w", contract.ErrNotSignedIn)
	}
	if !r.account().PlanAccess {
		return ErrPlanAccess
	}
	return nil
}

// Login binds every request and retry to one registration, never a moving default.
func (a *Accounts) Login(id string) contract.Login { return &binding{a, id} }

type binding struct {
	accounts *Accounts
	id       string
}

func (b *binding) Account() (contract.Account, bool) {
	s, err := b.accounts.read()
	if err != nil {
		return contract.Account{}, false
	}
	r := s.find(b.id)
	if r == nil {
		return contract.Account{}, false
	}
	return r.account(), r.available() == nil
}

func (b *binding) Credential(ctx context.Context) (contract.Credential, error) {
	// Wait for an in-flight sign-out or token rotation before authorizing a request.
	unlock, err := lockFile(ctx, b.accounts.path+".lock")
	if errors.Is(err, os.ErrNotExist) {
		return contract.Credential{}, contract.ErrNotSignedIn
	}
	if err != nil {
		return contract.Credential{}, fmt.Errorf("codex: lock account: %w", err)
	}
	s, err := b.accounts.read()
	unlock()
	if err != nil {
		return contract.Credential{}, err
	}
	r := s.find(b.id)
	if err := r.available(); err != nil {
		return contract.Credential{}, err
	}
	if time.Until(r.ExpiresAt) > 2*time.Minute || time.Now().Before(parseTimestamp(strings.Trim(string(r.EarliestRefresh), `"`))) && time.Now().Before(r.ExpiresAt) {
		return r.credential(), nil
	}
	return b.refresh(ctx, r.AccessToken, true)
}

func (r *registration) credential() contract.Credential {
	return contract.Credential{AccountID: r.ID, AccessToken: r.AccessToken, ExpiresAt: r.ExpiresAt}
}

func (b *binding) Refresh(ctx context.Context, rejected string) (contract.Credential, error) {
	return b.refresh(ctx, rejected, false)
}
func (b *binding) refresh(ctx context.Context, rejected string, proactive bool) (contract.Credential, error) {
	var cred contract.Credential
	err := b.accounts.update(ctx, func(s *storeFile) (bool, error) {
		r := s.find(b.id)
		if err := r.available(); err != nil {
			return false, err
		}
		if r.AccessToken != rejected {
			cred = r.credential()
			return false, nil
		}
		if r.RefreshToken == "" {
			if proactive && time.Now().Before(r.ExpiresAt) {
				cred = r.credential()
				return false, nil
			}
			r.clear()
			return true, contract.ErrNotSignedIn
		}
		t, err := b.accounts.grant(ctx, r.ClientID, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {r.RefreshToken}})
		if errors.Is(err, contract.ErrNotSignedIn) {
			r.clear()
			return true, err
		}
		if err != nil {
			if proactive && time.Now().Before(r.ExpiresAt) && ctx.Err() == nil {
				cred = r.credential()
				return false, nil
			}
			return false, err
		}
		if t.IDToken != "" {
			id, err := b.accounts.verify(ctx, t.IDToken, r.ClientID, "")
			if err != nil || id.Subject != r.Subject {
				r.clear()
				return true, fmt.Errorf("codex: could not verify renewed identity: %w", contract.ErrNotSignedIn)
			}
		} else {
			t.IDToken = r.IDToken
		}
		if t.RefreshToken == "" {
			t.RefreshToken = r.RefreshToken
		}
		if t.Scope == "" {
			t.Scope = r.Scope
		}
		r.tokens = t
		r.ExpiresAt = time.Now().Add(time.Duration(t.ExpiresIn) * time.Second)
		if err := r.available(); err != nil {
			return true, err
		}
		cred = r.credential()
		return true, nil
	})
	return cred, err
}

func (a *Accounts) prepare(ctx context.Context, id string) (host string, selected registration, err error) {
	err = a.update(ctx, func(s *storeFile) (bool, error) {
		if id != "" {
			r := s.find(id)
			if r == nil {
				return false, contract.ErrNotSignedIn
			}
			selected = *r
		}
		host = s.Host
		if host != "" {
			return false, nil
		}
		host = uuid.New().URN()
		s.Host = host
		return true, nil
	})
	return
}
