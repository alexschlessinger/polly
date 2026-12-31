package codex

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"github.com/alexschlessinger/pollytool/llm/internal/httpx"
	"github.com/alexschlessinger/pollytool/llm/openai"
	"github.com/alexschlessinger/pollytool/llm/streaming"
	"github.com/alexschlessinger/pollytool/messages"
)

// DefaultBaseURL is the public resource for ChatGPT plan grants. Its endpoint is
// {base}/responses.
const DefaultBaseURL = "https://api.openai.com/v1"

const codexBaseURL = "https://chatgpt.com/backend-api/codex"

// BaseURLFor selects the resource that issued the grant. Only the explicit
// single-account store uses the Codex protocol.
func BaseURLFor(login contract.Login) string {
	if singleAccount(login) {
		return codexBaseURL
	}
	return DefaultBaseURL
}

func singleAccount(login contract.Login) bool {
	switch login.(type) {
	case *Store, contract.LoginStore:
		return true
	}
	return false
}

// ReplayAccountID keeps encrypted reasoning and cached tool calls scoped to
// both the account and its protocol, even if two IDs happen to match.
func ReplayAccountID(login contract.Login) string {
	if login == nil {
		return ""
	}
	account, _ := login.Account()
	return replayID(login, account.ID)
}

func replayID(login contract.Login, id string) string {
	if singleAccount(login) {
		return "store/" + id
	}
	return id
}

// Option configures a Provider.
type Option func(*Provider)

// WithHTTPClient supplies a caller-owned client, reused without mutation.
func WithHTTPClient(client *http.Client) Option {
	return func(p *Provider) { p.httpClient = client }
}

var _ contract.LLM = (*Provider)(nil)

// Provider sends Responses completions on a signed-in ChatGPT
// account. It speaks the stateless Responses dialect through llm/openai's
// transport, signs each request with the account's current token, and
// refreshes the sign-in once when the backend rejects it.
type Provider struct {
	login      contract.Login
	baseURL    string
	httpClient *http.Client
}

// NewProvider binds both built-in sign-ins to their own resource. A custom
// Login may select another baseURL for a test service.
func NewProvider(login contract.Login, baseURL string, opts ...Option) *Provider {
	trimmed := strings.TrimSpace(baseURL)
	if _, managed := login.(*binding); managed || trimmed == "" || singleAccount(login) {
		trimmed = BaseURLFor(login)
	}
	p := &Provider{login: login, baseURL: trimmed}
	for _, opt := range opts {
		opt(p)
	}
	if p.httpClient == nil {
		p.httpClient = httpx.DefaultClient()
	}
	return p
}

// ChatCompletionStream implements the event-based streaming interface.
func (p *Provider) ChatCompletionStream(ctx context.Context, req *contract.CompletionRequest, processor contract.EventStreamProcessor) <-chan *messages.StreamEvent {
	scope := ReplayAccountID(p.login) + "/" + req.Model
	return contract.RunStream(ctx, req.Timeout, req.Deadline, processor, newAdapter(scope), func(ctx context.Context, core *streaming.StreamingCore) {
		if err := p.stream(ctx, req, core, scope); err != nil {
			core.EmitError(err)
		}
	})
}

// stream sends one completion. The backend answers only streams, so a
// buffered request streams too and the consumer collects it. A missing
// sign-in fails here, before any request is built.
func (p *Provider) stream(ctx context.Context, req *contract.CompletionRequest, core *streaming.StreamingCore, scope string) error {
	if p.login == nil {
		return errors.New("codex: no sign-in is configured")
	}
	cred, err := p.login.Credential(ctx)
	if err != nil {
		return err
	}
	if singleAccount(p.login) && replayID(p.login, cred.AccountID)+"/"+req.Model != scope {
		return errAccountChanged
	}
	call := &callState{accountID: cred.AccountID, onUsage: func(u Usage) { core.GetState().SetMetadata(usageStateKey, u) }}
	ns := toolNamespace
	if singleAccount(p.login) {
		ns = ""
	}
	body := prepareRequest(req, ns)
	body.scope = scope
	client := openai.NewClient("", p.baseURL, openai.WithHTTPClient(p.signing("text/event-stream", call, body, req.CacheSessionID)), openai.WithTerminalError(isTerminal))
	slog.Debug("codex_responses_started", "base_url", p.baseURL, "model", body.Model, "service_tier", body.ServiceTier)
	if err := openai.StreamResponses(ctx, client, body, core); err != nil {
		return describe(err, call)
	}
	return nil
}

// signing returns a copy of the provider's client whose transport signs
// requests for this call; the provider's client is never mutated.
func (p *Provider) signing(accept string, call *callState, body *request, sessionID string) *http.Client {
	client := *p.httpClient
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	client.CheckRedirect = refuseRedirect
	tr := &transport{base: base, login: p.login, accept: accept, call: call}
	if singleAccount(p.login) {
		tr.singleAccount = true
		if body != nil {
			tr.sessionID = sessionID
			tr.routingHint = routingHint(body.Model, body.ServiceTier)
		}
	}
	client.Transport = tr
	return &client
}
