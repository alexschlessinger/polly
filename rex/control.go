package rex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

const (
	controlSubprotocol     = "rex.control.v1"
	controlAPIRevision     = 24
	controlAPIMinRevision  = 1
	defaultMaxMessageBytes = 65536
	// maxInboundMessageBytes bounds one message read from the server. The
	// welcome's max_message_bytes is the server's limit on what it accepts,
	// not on what it sends: a scrollback read or a session view may be far
	// larger, and must not cost the connection.
	maxInboundMessageBytes = 64 << 20
	helloMaxBytes          = 512
	defaultIdleTimeout     = 30 * time.Second
	controlPingInterval    = 120 * time.Second
	// controlWriteTimeout bounds one frame's write on a connection in
	// service. Rex reads continuously, so a frame that cannot be written
	// for this long means it stopped: the connection is dropped, which
	// frees every call waiting on it.
	controlWriteTimeout = 10 * time.Second
)

type wireHello struct {
	Type           string      `json:"type"`
	ReconnectToken string      `json:"reconnect_token,omitempty"`
	Client         *ClientInfo `json:"client,omitempty"`
	APIRevision    int         `json:"api_revision"`
	APIMinRevision int         `json:"api_min_revision"`
}

type wireWelcome struct {
	Type     string `json:"type"`
	Protocol string `json:"protocol"`
	Limits   struct {
		MaxMessageBytes int `json:"max_message_bytes"`
	} `json:"limits"`
	Client *struct {
		ID             string `json:"id"`
		ReconnectToken string `json:"reconnect_token"`
		Resumed        bool   `json:"resumed"`
	} `json:"client,omitempty"`
	APIRevision       int `json:"api_revision"`
	APIServerRevision int `json:"api_server_revision"`
	APIMinRevision    int `json:"api_min_revision"`
}

type wireRequest struct {
	Type    string          `json:"type"`
	ID      string          `json:"id"`
	Method  string          `json:"method"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

type wireError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Status  int    `json:"status"`
}

type wireMessage struct {
	Type    string          `json:"type"`
	ID      string          `json:"id,omitempty"`
	Seq     int64           `json:"seq,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
	Error   *wireError      `json:"error,omitempty"`
}

type rpcOutcome struct {
	payload json.RawMessage
	err     error
}

var errConnBeforeSend = errors.New("rex control connection closed before send")

type controlConn struct {
	ws              *wsConn
	maxMessageBytes int
	apiRevision     int
	clientID        string
	reconnectToken  string
	endpoint        endpoint

	nextID  atomic.Uint64
	onEvent func(json.RawMessage)

	mu       sync.Mutex
	pending  map[string]chan rpcOutcome
	dead     bool
	closeErr error

	stopPing chan struct{}
	done     chan struct{}
}

func openControlConn(ctx context.Context, dialFn DialFunc, ep endpoint, info ClientInfo, onEvent func(json.RawMessage)) (*controlConn, error) {
	ws, err := dialWebSocket(ctx, dialFn, ep, controlSubprotocol)
	if err != nil {
		return nil, err
	}

	// Handshake timeout: Rex requires hello within 5s of WebSocket open.
	hsDeadline := time.Now().Add(5 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(hsDeadline) {
		hsDeadline = d
	}
	_ = ws.conn.SetDeadline(hsDeadline)

	helloBytes, err := encodeHello(info)
	if err != nil {
		_ = ws.Close(1000, "")
		return nil, err
	}
	if err := ws.WriteText(helloBytes); err != nil {
		_ = ws.Close(1000, "")
		return nil, fmt.Errorf("%w: send hello: %w", ErrUnreachable, err)
	}

	welcomeRaw, err := ws.ReadText(defaultMaxMessageBytes)
	if err != nil {
		_ = ws.Close(1000, "")
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var ce *wsCloseError
		if errors.As(err, &ce) {
			return nil, &APIError{Method: "hello", Status: int(ce.Code), Message: ce.Error()}
		}
		return nil, fmt.Errorf("%w: read welcome: %w", ErrUnreachable, err)
	}
	_ = ws.conn.SetDeadline(time.Time{})
	ws.writeTimeout = controlWriteTimeout

	var welcome wireWelcome
	if err := json.Unmarshal(welcomeRaw, &welcome); err != nil {
		_ = ws.Close(1002, "invalid welcome")
		return nil, fmt.Errorf("rex hello: decode welcome: %w", err)
	}
	if welcome.Type != "welcome" || welcome.Protocol != controlSubprotocol {
		_ = ws.Close(1002, "unexpected welcome")
		return nil, fmt.Errorf("rex hello: unexpected welcome (type=%q protocol=%q)", welcome.Type, welcome.Protocol)
	}
	maxMsg := welcome.Limits.MaxMessageBytes
	if maxMsg < defaultMaxMessageBytes {
		maxMsg = defaultMaxMessageBytes
	}

	cc := &controlConn{
		ws:              ws,
		maxMessageBytes: maxMsg,
		apiRevision:     welcome.APIRevision,
		endpoint:        ep,
		onEvent:         onEvent,
		pending:         make(map[string]chan rpcOutcome),
		stopPing:        make(chan struct{}),
		done:            make(chan struct{}),
	}
	if welcome.Client != nil {
		cc.clientID = welcome.Client.ID
		cc.reconnectToken = welcome.Client.ReconnectToken
	}

	go cc.readLoop()
	go cc.pingLoop()
	return cc, nil
}

func encodeHello(info ClientInfo) ([]byte, error) {
	ci := info
	if ci.Kind == "" {
		ci.Kind = "cli"
	}
	if ci.Platform == "" {
		ci.Platform = defaultClientPlatform()
	}
	if ci.Name == "" {
		ci.Name = "polly"
	}
	h := wireHello{
		Type:           "hello",
		Client:         &ci,
		APIRevision:    controlAPIRevision,
		APIMinRevision: controlAPIMinRevision,
	}
	data, err := json.Marshal(h)
	if err != nil {
		return nil, fmt.Errorf("rex hello: encode: %w", err)
	}
	if len(data) < helloMaxBytes {
		return data, nil
	}
	// Rex requires the hello frame to stay strictly under 512 bytes.
	h.Client = nil
	data, err = json.Marshal(h)
	if err != nil {
		return nil, fmt.Errorf("rex hello: encode minimal: %w", err)
	}
	return data, nil
}

func (cc *controlConn) isDead() bool {
	cc.mu.Lock()
	defer cc.mu.Unlock()
	return cc.dead
}

func (cc *controlConn) closeWithError(err error, sendClose bool) {
	cc.mu.Lock()
	if cc.dead {
		cc.mu.Unlock()
		return
	}
	cc.dead = true
	cc.closeErr = err
	pending := cc.pending
	cc.pending = nil
	close(cc.stopPing)
	cc.mu.Unlock()

	if sendClose {
		_ = cc.ws.Close(1000, "")
	} else {
		_ = cc.ws.conn.Close()
	}

	failErr := err
	if failErr == nil {
		failErr = fmt.Errorf("%w: connection closed", ErrUnreachable)
	}
	for _, ch := range pending {
		ch <- rpcOutcome{err: failErr}
	}
}

func (cc *controlConn) Close() error {
	cc.closeWithError(io.EOF, true)
	<-cc.done
	return nil
}

func (cc *controlConn) readLoop() {
	defer close(cc.done)
	for {
		raw, err := cc.ws.ReadText(maxInboundMessageBytes)
		if err != nil {
			var ce *wsCloseError
			if errors.As(err, &ce) {
				cc.closeWithError(fmt.Errorf("%w: %s", ErrUnreachable, ce.Error()), false)
			} else {
				cc.closeWithError(fmt.Errorf("%w: %w", ErrUnreachable, err), false)
			}
			return
		}
		var msg wireMessage
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		switch msg.Type {
		case "response":
			cc.mu.Lock()
			ch, ok := cc.pending[msg.ID]
			if ok {
				delete(cc.pending, msg.ID)
			}
			cc.mu.Unlock()
			if !ok {
				continue
			}
			if msg.Error != nil {
				ch <- rpcOutcome{err: &APIError{
					Status:  msg.Error.Status,
					Code:    msg.Error.Code,
					Message: msg.Error.Message,
				}}
			} else {
				ch <- rpcOutcome{payload: msg.Payload}
			}
		case "event":
			if cc.onEvent != nil {
				cc.onEvent(raw)
			}
		default:
			// Per Rex spec, skip unknown message types for forward compatibility.
		}
	}
}

func (cc *controlConn) pingLoop() {
	ticker := time.NewTicker(controlPingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if err := cc.ws.WritePing(nil); err != nil {
				cc.closeWithError(fmt.Errorf("%w: ping: %w", ErrUnreachable, err), false)
				return
			}
		case <-cc.stopPing:
			return
		}
	}
}

func (cc *controlConn) call(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		trimmed = nil
	}
	id := fmt.Sprintf("%d", cc.nextID.Add(1))
	reqBytes, err := json.Marshal(wireRequest{
		Type:    "request",
		ID:      id,
		Method:  method,
		Payload: trimmed,
	})
	if err != nil {
		return nil, fmt.Errorf("rex %s: encode request: %w", method, err)
	}
	if len(reqBytes) > cc.maxMessageBytes {
		return nil, &APIError{
			Method:  method,
			Status:  413,
			Code:    "too_large",
			Message: fmt.Sprintf("request size %d exceeds server limit %d", len(reqBytes), cc.maxMessageBytes),
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ch := make(chan rpcOutcome, 1)
	cc.mu.Lock()
	if cc.dead {
		cc.mu.Unlock()
		return nil, errConnBeforeSend
	}
	cc.pending[id] = ch
	cc.mu.Unlock()

	// The write is under ctx too: a server that stopped reading would
	// otherwise hold it, and every call queued behind it, past any
	// cancellation or timeout.
	if err := cc.ws.WriteTextContext(ctx, reqBytes); err != nil {
		cc.mu.Lock()
		delete(cc.pending, id)
		cc.mu.Unlock()
		if errors.Is(err, errNothingWritten) {
			// ctx ended while waiting behind another write. Nothing of this
			// request is on the wire, and the connection is whole.
			return nil, ctx.Err()
		}
		cc.closeWithError(fmt.Errorf("%w: write %s: %w", ErrUnreachable, method, err), false)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, errConnBeforeSend
	}

	select {
	case res := <-ch:
		if res.err != nil {
			var apiErr *APIError
			if errors.As(res.err, &apiErr) && apiErr.Method == "" {
				apiErr.Method = method
			}
			return nil, res.err
		}
		return res.payload, nil
	case <-ctx.Done():
		cc.mu.Lock()
		if cc.pending != nil {
			delete(cc.pending, id)
		}
		cc.mu.Unlock()
		return nil, ctx.Err()
	}
}

// controlPool manages a single persistent, lazily dialed /api/control
// connection shared across cloned Client handles targeting the same server.
type controlPool struct {
	dialFn      DialFunc
	clientInfo  ClientInfo
	idleTimeout time.Duration

	dialMu sync.Mutex

	mu               sync.Mutex
	conn             *controlConn
	attachedAll      bool
	attachedSessions map[string]bool
	inFlight         int
	idleTimer        *time.Timer
	blockSessions    map[string]string
}

func newControlPool(dialFn DialFunc, info ClientInfo) *controlPool {
	return &controlPool{
		dialFn:        dialFn,
		clientInfo:    info,
		idleTimeout:   defaultIdleTimeout,
		blockSessions: make(map[string]string),
	}
}

func (p *controlPool) cachedBlockSession(blockID string) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	sid, ok := p.blockSessions[blockID]
	return sid, ok
}

func (p *controlPool) putBlockSession(blockID, sessionID string) {
	if !isCanonicalBlockID(blockID) || !isCanonicalSessionID(sessionID) {
		return
	}
	p.mu.Lock()
	if p.blockSessions == nil {
		p.blockSessions = make(map[string]string)
	}
	p.blockSessions[blockID] = sessionID
	p.mu.Unlock()
}

func (p *controlPool) evictBlockSession(blockID string) {
	p.mu.Lock()
	delete(p.blockSessions, blockID)
	p.mu.Unlock()
}

func (p *controlPool) handleEvent(raw json.RawMessage) {
	// Only inspect lifecycle events to keep the block->session cache fresh.
	var outer struct {
		Payload struct {
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(raw, &outer); err != nil {
		return
	}
	switch outer.Payload.Type {
	case "session_destroyed":
		var ev struct {
			SessionID string `json:"session_id"`
		}
		if json.Unmarshal(outer.Payload.Payload, &ev) == nil && ev.SessionID != "" {
			p.mu.Lock()
			for b, s := range p.blockSessions {
				if s == ev.SessionID {
					delete(p.blockSessions, b)
				}
			}
			delete(p.attachedSessions, ev.SessionID)
			p.mu.Unlock()
		}
	case "session_event":
		var se struct {
			Event struct {
				Type    string          `json:"type"`
				Payload json.RawMessage `json:"payload"`
			} `json:"event"`
		}
		if json.Unmarshal(outer.Payload.Payload, &se) == nil && se.Event.Type == "block_closed" {
			var bc struct {
				BlockID string `json:"block_id"`
			}
			if json.Unmarshal(se.Event.Payload, &bc) == nil && bc.BlockID != "" {
				p.evictBlockSession(bc.BlockID)
			}
		}
	}
}

func (p *controlPool) acquire(ctx context.Context, ep endpoint) (*controlConn, bool, error) {
	p.mu.Lock()
	if p.conn != nil && !p.conn.isDead() {
		cc := p.conn
		attachedAll := p.attachedAll
		p.inFlight++
		if p.idleTimer != nil {
			p.idleTimer.Stop()
		}
		p.mu.Unlock()
		return cc, attachedAll, nil
	}
	p.mu.Unlock()

	p.dialMu.Lock()
	defer p.dialMu.Unlock()

	// Re-check after acquiring dialMu in case a concurrent caller just connected.
	p.mu.Lock()
	if p.conn != nil && !p.conn.isDead() {
		cc := p.conn
		attachedAll := p.attachedAll
		p.inFlight++
		if p.idleTimer != nil {
			p.idleTimer.Stop()
		}
		p.mu.Unlock()
		return cc, attachedAll, nil
	}
	p.mu.Unlock()

	cc, err := openControlConn(ctx, p.dialFn, ep, p.clientInfo, p.handleEvent)
	if err != nil {
		return nil, false, err
	}

	// Attach across all sessions with "session" scope so session-scoped RPCs
	// work without joining session.list_clients or receiving block_event noise.
	attachedAll := false
	_, attachErr := cc.call(ctx, "session.attach_all", json.RawMessage(`{"event_scope":"session"}`))
	if attachErr == nil {
		attachedAll = true
	} else {
		var apiErr *APIError
		if !errors.As(attachErr, &apiErr) || (apiErr.Code != "method_not_found" && apiErr.Code != "not_found") {
			_ = cc.Close()
			return nil, false, attachErr
		}
	}

	p.mu.Lock()
	p.conn = cc
	p.attachedAll = attachedAll
	p.attachedSessions = make(map[string]bool)
	// The mappings were kept fresh by the last connection's events. Whatever
	// closed or moved while there was none went unseen, so they start over.
	p.blockSessions = make(map[string]string)
	p.inFlight++
	if p.idleTimer != nil {
		p.idleTimer.Stop()
	}
	p.mu.Unlock()
	return cc, attachedAll, nil
}

func (p *controlPool) release(cc *controlConn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inFlight > 0 {
		p.inFlight--
	}
	if p.inFlight == 0 && p.conn == cc && !cc.isDead() && p.idleTimeout > 0 {
		if p.idleTimer != nil {
			p.idleTimer.Stop()
		}
		p.idleTimer = time.AfterFunc(p.idleTimeout, func() {
			p.closeIfIdle(cc)
		})
	}
}

func (p *controlPool) closeIfIdle(target *controlConn) {
	p.mu.Lock()
	if p.conn != target || p.inFlight > 0 {
		p.mu.Unlock()
		return
	}
	p.conn = nil
	p.attachedAll = false
	p.attachedSessions = nil
	p.mu.Unlock()
	_ = target.Close()
}

func (p *controlPool) ensureSessionAttached(ctx context.Context, cc *controlConn, attachedAll bool, sessionID string) error {
	if attachedAll || sessionID == "" {
		return nil
	}
	p.mu.Lock()
	already := p.conn == cc && p.attachedSessions[sessionID]
	p.mu.Unlock()
	if already {
		return nil
	}
	payload, err := json.Marshal(map[string]string{"session_id": sessionID})
	if err != nil {
		return err
	}
	if _, err := cc.call(ctx, "session.attach", payload); err != nil {
		return err
	}
	p.mu.Lock()
	if p.conn == cc {
		if p.attachedSessions == nil {
			p.attachedSessions = make(map[string]bool)
		}
		p.attachedSessions[sessionID] = true
	}
	p.mu.Unlock()
	return nil
}

// call executes one RPC method over the persistent control connection. If a
// cached connection closed before the request frame was written, it reconnects
// once cleanly; once bytes are on the wire, a disconnect returns an error
// rather than risking duplicate execution.
func (p *controlPool) call(ctx context.Context, ep endpoint, sessionID, method string, payload json.RawMessage) (json.RawMessage, error) {
	for attempt := range 2 {
		cc, attachedAll, err := p.acquire(ctx, ep)
		if err != nil {
			return nil, err
		}
		if err := p.ensureSessionAttached(ctx, cc, attachedAll, sessionID); err != nil {
			p.release(cc)
			if errors.Is(err, errConnBeforeSend) && attempt == 0 {
				continue
			}
			return nil, err
		}
		raw, err := cc.call(ctx, method, payload)
		p.release(cc)
		if errors.Is(err, errConnBeforeSend) && attempt == 0 {
			continue
		}
		if errors.Is(err, errConnBeforeSend) {
			return nil, fmt.Errorf("rex %s: %w", method, ErrUnreachable)
		}
		return raw, err
	}
	return nil, fmt.Errorf("rex %s: %w", method, ErrUnreachable)
}

func (p *controlPool) Close() error {
	p.mu.Lock()
	if p.idleTimer != nil {
		p.idleTimer.Stop()
		p.idleTimer = nil
	}
	cc := p.conn
	p.conn = nil
	p.attachedAll = false
	p.attachedSessions = nil
	p.blockSessions = make(map[string]string)
	p.mu.Unlock()
	if cc != nil {
		return cc.Close()
	}
	return nil
}

func (p *controlPool) fetchHelpHTTP(ctx context.Context, ep endpoint) (*APIList, error) {
	dialFn := p.dialFn
	if dialFn == nil {
		var d net.Dialer
		dialFn = d.DialContext
	}
	transport := &http.Transport{
		DisableCompression: true,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if ep.kind == endpointUnix {
				return dialFn(ctx, "unix", ep.addr)
			}
			return dialFn(ctx, network, ep.addr)
		},
	}
	defer transport.CloseIdleConnections()

	httpClient := &http.Client{Transport: transport}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.httpBaseURL()+ep.helpPath, nil)
	if err != nil {
		return nil, fmt.Errorf("rex api.list: build request: %w", err)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: %w", ErrUnreachable, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, fmt.Errorf("rex api.list: read body: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, httpAPIError("api.list", resp.StatusCode, body)
	}
	var out APIList
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("rex api.list: decode json: %w", err)
	}
	return &out, nil
}
