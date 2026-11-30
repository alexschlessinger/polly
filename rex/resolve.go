package rex

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type targetResolveContext struct {
	SessionID string `json:"session_id,omitempty"`
	BlockID   string `json:"block_id,omitempty"`
	ClientID  string `json:"client_id,omitempty"`
}

type targetResolveScope struct {
	Session string `json:"session,omitempty"`
	Window  string `json:"window,omitempty"`
}

type targetResolveRequest struct {
	Kinds   []string              `json:"kinds"`
	Queries []string              `json:"queries"`
	Context *targetResolveContext `json:"context,omitempty"`
	Scope   *targetResolveScope   `json:"scope,omitempty"`
}

type resolvedTarget struct {
	Kind      string `json:"kind"`
	SessionID string `json:"session_id,omitempty"`
	WindowID  string `json:"window_id,omitempty"`
	BlockID   string `json:"block_id,omitempty"`
	ClientID  string `json:"client_id,omitempty"`
	Label     string `json:"label,omitempty"`
	Ordinal   int    `json:"ordinal,omitempty"`
	Where     string `json:"where,omitempty"`
}

type targetResolveEntry struct {
	Query      string           `json:"query"`
	Status     string           `json:"status"`
	Target     *resolvedTarget  `json:"target,omitempty"`
	Reason     string           `json:"reason,omitempty"`
	Candidates []resolvedTarget `json:"candidates,omitempty"`
}

type targetResolveResponse struct {
	Results []targetResolveEntry `json:"results"`
}

func isCanonicalSessionID(s string) bool {
	return strings.HasPrefix(s, "session:") && len(s) > len("session:")
}

func isCanonicalBlockID(s string) bool {
	return strings.HasPrefix(s, "block:") && len(s) > len("block:")
}

func isCanonicalClientID(s string) bool {
	return strings.HasPrefix(s, "client:") && len(s) > len("client:")
}

func (c *Client) ambientResolveContext() *targetResolveContext {
	if c.server != "" || c.getenv == nil {
		return nil
	}
	sid := strings.TrimSpace(c.getenv("REX_SESSION"))
	bid := strings.TrimSpace(c.getenv("REX_BLOCK"))
	if sid == "" && bid == "" {
		return nil
	}
	return &targetResolveContext{
		SessionID: sid,
		BlockID:   bid,
	}
}

func (c *Client) resolveTargetDirect(ctx context.Context, pool *controlPool, ep endpoint, req targetResolveRequest) (*resolvedTarget, error) {
	encoded, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("rex target.resolve: encode: %w", err)
	}
	raw, err := pool.call(ctx, ep, "", "target.resolve", encoded)
	if err != nil {
		return nil, err
	}
	var resp targetResolveResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("rex target.resolve: decode: %w", err)
	}
	if len(resp.Results) == 0 {
		return nil, &APIError{Method: "target.resolve", Status: 404, Code: "not_found", Message: "target not found"}
	}
	entry := resp.Results[0]
	switch entry.Status {
	case "resolved":
		if entry.Target == nil {
			return nil, &APIError{Method: "target.resolve", Status: 404, Code: "not_found", Message: "target not found"}
		}
		return entry.Target, nil
	case "ambiguous":
		return nil, &APIError{
			Method:  "target.resolve",
			Status:  400,
			Code:    "bad_request",
			Message: cmp.Or(entry.Reason, fmt.Sprintf("ambiguous target %q", entry.Query)),
		}
	default:
		code := "not_found"
		if len(req.Kinds) == 1 && req.Kinds[0] == "session" {
			code = "session_not_found"
		}
		return nil, &APIError{
			Method:  "target.resolve",
			Status:  404,
			Code:    code,
			Message: cmp.Or(entry.Reason, fmt.Sprintf("target %q not found", entry.Query)),
		}
	}
}

// resolveSessionDirect resolves a session named by its id, a label, or a
// block it holds. A block's session is remembered, but a block moves with its
// window to another session, and nothing says so while the session it left
// lives on. cacheOK is for a caller whose request would fail on the session
// the block left, and who retries on that failure (see callDirect). Anyone
// else would be answered by the wrong session without a word, and asks
// afresh.
func (c *Client) resolveSessionDirect(ctx context.Context, pool *controlPool, ep endpoint, rawSession string, cacheOK bool) (sessionID string, cached bool, err error) {
	rawSession = strings.TrimSpace(rawSession)
	if isCanonicalSessionID(rawSession) {
		return rawSession, false, nil
	}
	if cacheOK && isCanonicalBlockID(rawSession) {
		if sid, ok := pool.cachedBlockSession(rawSession); ok {
			return sid, true, nil
		}
	}
	target, err := c.resolveTargetDirect(ctx, pool, ep, targetResolveRequest{
		Kinds:   []string{"session"},
		Queries: []string{rawSession},
		Context: c.ambientResolveContext(),
	})
	if err != nil {
		return "", false, err
	}
	if target.SessionID == "" {
		return "", false, &APIError{Method: "target.resolve", Status: 404, Code: "session_not_found", Message: fmt.Sprintf("session %q not found", rawSession)}
	}
	if isCanonicalBlockID(rawSession) {
		pool.putBlockSession(rawSession, target.SessionID)
	}
	return target.SessionID, false, nil
}

func (c *Client) resolveBlockDirect(ctx context.Context, pool *controlPool, ep endpoint, sessionID, rawBlock string) (string, error) {
	rawBlock = strings.TrimSpace(rawBlock)
	if isCanonicalBlockID(rawBlock) {
		return rawBlock, nil
	}
	req := targetResolveRequest{
		Kinds:   []string{"block"},
		Queries: []string{rawBlock},
		Context: c.ambientResolveContext(),
	}
	if sessionID != "" {
		req.Scope = &targetResolveScope{Session: sessionID}
	}
	target, err := c.resolveTargetDirect(ctx, pool, ep, req)
	if err != nil {
		return "", err
	}
	if target.BlockID == "" {
		return "", &APIError{Method: "target.resolve", Status: 404, Code: "block_not_found", Message: fmt.Sprintf("block %q not found", rawBlock)}
	}
	return target.BlockID, nil
}

func (c *Client) resolveClientDirect(ctx context.Context, pool *controlPool, ep endpoint, rawClient string) (string, error) {
	rawClient = strings.TrimSpace(rawClient)
	if isCanonicalClientID(rawClient) {
		return rawClient, nil
	}
	target, err := c.resolveTargetDirect(ctx, pool, ep, targetResolveRequest{
		Kinds:   []string{"client"},
		Queries: []string{rawClient},
		Context: c.ambientResolveContext(),
	})
	if err != nil {
		return "", err
	}
	if target.ClientID == "" {
		return "", &APIError{Method: "target.resolve", Status: 404, Code: "not_found", Message: fmt.Sprintf("client %q not found", rawClient)}
	}
	return target.ClientID, nil
}

func (c *Client) resolveBlockForCall(ctx context.Context, session, blockID string) (string, error) {
	bid := c.resolveBlock(blockID)
	if bid == "" || isCanonicalBlockID(bid) {
		return bid, nil
	}
	ep, ok := c.useDirectAPI()
	if !ok {
		return bid, nil
	}
	pool := c.ensurePool()
	sid, _, err := c.resolveSessionDirect(ctx, pool, ep, c.resolveSession(session), false)
	if err != nil {
		return "", err
	}
	return c.resolveBlockDirect(ctx, pool, ep, sid, bid)
}

// callDirect executes a single server or block RPC method over /api/control,
// resolving session_id (including labels and block-ID-as-session) and
// retrying once if a cached block->session mapping became stale after a window
// transfer. Only a request that names a block uses the cached mapping: the
// session that block left refuses it, which is what the retry waits for. A
// session-wide request the old session can still answer resolves afresh.
func (c *Client) callDirect(ctx context.Context, pool *controlPool, ep endpoint, session, method string, args json.RawMessage, applyTimeout bool) (json.RawMessage, error) {
	if applyTimeout && c.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}

	rawSession := strings.TrimSpace(session)
	needSession := rawSession != "" || methodAcceptsSessionFlag(method)
	if rawSession == "" && needSession {
		rawSession = c.EffectiveSession()
	}

	// Inspect JSON object payload so we can inject or canonicalize session_id.
	var obj map[string]json.RawMessage
	trimmed := bytes.TrimSpace(args)
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		if err := json.Unmarshal(trimmed, &obj); err != nil {
			return nil, fmt.Errorf("rex %s: decode args object: %w", method, err)
		}
	}
	if obj == nil {
		obj = make(map[string]json.RawMessage)
	}

	// If args itself carried a session_id (for example via rex_api or
	// client.action / client.list), honor it when explicit session wasn't set.
	if rawSession == "" {
		if rawVal, ok := obj["session_id"]; ok {
			var s string
			if json.Unmarshal(rawVal, &s) == nil && strings.TrimSpace(s) != "" {
				rawSession = strings.TrimSpace(s)
				needSession = true
			}
		}
	}

	attachSession := ""
	usedCache := false
	if needSession {
		sid, cached, err := c.resolveSessionDirect(ctx, pool, ep, rawSession, namesBlock(obj))
		if err != nil {
			return nil, err
		}
		usedCache = cached
		if methodAcceptsSessionFlag(method) || method == "client.action" {
			attachSession = sid
		}
		if encodedSID, err := json.Marshal(sid); err == nil {
			obj["session_id"] = encodedSID
		}
	}

	payload, err := marshalObjectOrEmpty(obj)
	if err != nil {
		return nil, fmt.Errorf("rex %s: encode payload: %w", method, err)
	}

	res, err := pool.call(ctx, ep, attachSession, method, payload)
	if err != nil && usedCache && isStaleSessionError(err) {
		pool.evictBlockSession(rawSession)
		sid, _, rerr := c.resolveSessionDirect(ctx, pool, ep, rawSession, false)
		if rerr != nil {
			return nil, err
		}
		if methodAcceptsSessionFlag(method) || method == "client.action" {
			attachSession = sid
		}
		if encodedSID, merr := json.Marshal(sid); merr == nil {
			obj["session_id"] = encodedSID
		}
		payload, merr := marshalObjectOrEmpty(obj)
		if merr != nil {
			return nil, err
		}
		res, err = pool.call(ctx, ep, attachSession, method, payload)
	}
	return res, err
}

// namesBlock reports whether a request's payload names the block it acts on.
func namesBlock(obj map[string]json.RawMessage) bool {
	var block string
	return json.Unmarshal(obj["block_id"], &block) == nil && block != ""
}

func marshalObjectOrEmpty(obj map[string]json.RawMessage) (json.RawMessage, error) {
	if len(obj) == 0 {
		return nil, nil
	}
	return json.Marshal(obj)
}

func isStaleSessionError(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.Code {
	case "session_not_found", "not_found", "block_not_found":
		return true
	default:
		return false
	}
}
