package rex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// mockRexServer is an in-process Rex control WebSocket + /api/help HTTP server
// speaking rex.control.v1 over net.Pipe() connections (works cleanly in any
// sandbox without requiring host Unix-socket connect permissions).
type mockRexServer struct {
	t *testing.T

	mu             sync.Mutex
	helpStatus     int
	helpBody       string
	rejectHTTPCode int
	rejectHTTPBody string
	maxMsgBytes    int
	apiRevision    int
	handler        func(conn *mockWSConn, method string, payload json.RawMessage) (any, *wireError)

	conns          atomic.Int32
	closedCleanly  atomic.Int32
	lastHello      wireHello
	recordedCalls  []string
	activeWS       []*mockWSConn
	sendPingOnCall bool
	// stallReads, once set, stops the server reading after the request it
	// is on, until the channel closes: a server alive but no longer
	// draining its socket.
	stallReads chan struct{}
}

func newMockRexServer(t *testing.T) *mockRexServer {
	t.Helper()
	return &mockRexServer{
		t:           t,
		helpStatus:  http.StatusOK,
		maxMsgBytes: 1 << 20,
		apiRevision: controlAPIRevision,
	}
}

func (s *mockRexServer) dialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	clientConn, serverConn := net.Pipe()
	s.conns.Add(1)
	go s.serveConn(serverConn)
	return clientConn, nil
}

func (s *mockRexServer) serveConn(conn net.Conn) {
	defer conn.Close()
	br := bufio.NewReader(conn)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}

	s.mu.Lock()
	rejectCode := s.rejectHTTPCode
	rejectBody := s.rejectHTTPBody
	helpStatus := s.helpStatus
	helpBody := s.helpBody
	s.mu.Unlock()

	if rejectCode != 0 {
		writeHTTPResp(conn, rejectCode, rejectBody)
		return
	}

	if req.URL.Path == "/api/help" {
		if helpStatus == http.StatusOK && helpBody == "" {
			helpBody = `{"methods":[]}`
		}
		writeHTTPResp(conn, helpStatus, helpBody)
		return
	}

	if !strings.EqualFold(req.Header.Get("Upgrade"), "websocket") {
		writeHTTPResp(conn, http.StatusBadRequest, `{"error":"expected websocket"}`)
		return
	}
	if req.Header.Get("Sec-WebSocket-Protocol") != controlSubprotocol {
		writeHTTPResp(conn, http.StatusBadRequest, `{"error":"missing subprotocol"}`)
		return
	}
	accept := computeWebSocketAccept(req.Header.Get("Sec-WebSocket-Key"))
	resp := fmt.Sprintf("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\nSec-WebSocket-Protocol: %s\r\n\r\n", accept, controlSubprotocol)
	if _, err := io.WriteString(conn, resp); err != nil {
		return
	}

	mws := &mockWSConn{conn: conn, br: br}
	s.mu.Lock()
	s.activeWS = append(s.activeWS, mws)
	maxMsg := s.maxMsgBytes
	rev := s.apiRevision
	s.mu.Unlock()

	// Read hello.
	helloRaw, op, err := mws.readMessage()
	if err != nil || op != wsOpcodeText {
		return
	}
	var hello wireHello
	if err := json.Unmarshal(helloRaw, &hello); err != nil || hello.Type != "hello" {
		return
	}
	s.mu.Lock()
	s.lastHello = hello
	s.mu.Unlock()

	welcome := map[string]any{
		"type":         "welcome",
		"protocol":     controlSubprotocol,
		"limits":       map[string]any{"max_message_bytes": maxMsg},
		"client":       map[string]any{"id": "client:test-1", "reconnect_token": "tok-1"},
		"api_revision": rev,
	}
	_ = mws.writeJSON(welcome)

	for {
		s.mu.Lock()
		stall := s.stallReads
		s.mu.Unlock()
		if stall != nil {
			<-stall
		}
		raw, opcode, err := mws.readMessage()
		if err != nil {
			return
		}
		switch opcode {
		case wsOpcodePing:
			_ = mws.writeFrame(wsOpcodePong, raw)
			continue
		case wsOpcodePong:
			continue
		case wsOpcodeClose:
			if len(raw) >= 2 && binary.BigEndian.Uint16(raw[:2]) == 1000 {
				s.closedCleanly.Add(1)
			}
			_ = mws.writeFrame(wsOpcodeClose, raw)
			return
		case wsOpcodeText:
		default:
			return
		}

		var reqMsg wireRequest
		if err := json.Unmarshal(raw, &reqMsg); err != nil {
			return
		}

		s.mu.Lock()
		s.recordedCalls = append(s.recordedCalls, reqMsg.Method)
		fn := s.handler
		pingFirst := s.sendPingOnCall
		s.mu.Unlock()

		if pingFirst {
			_ = mws.writeFrame(wsOpcodePing, []byte("hi"))
		}

		go func(id, method string, payload json.RawMessage) {
			var (
				res  any
				werr *wireError
			)
			if fn != nil {
				res, werr = fn(mws, method, payload)
			} else if method == "session.attach_all" {
				res = map[string]any{"sessions": []any{}}
			} else {
				res = map[string]any{}
			}
			respMsg := map[string]any{
				"type": "response",
				"id":   id,
				"seq":  0,
			}
			if werr != nil {
				respMsg["error"] = werr
			} else {
				respMsg["payload"] = res
			}
			_ = mws.writeJSON(respMsg)
		}(reqMsg.ID, reqMsg.Method, reqMsg.Payload)
	}
}

func writeHTTPResp(conn net.Conn, status int, body string) {
	fmt.Fprintf(conn, "HTTP/1.1 %d %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		status, http.StatusText(status), len(body), body)
}

type mockWSConn struct {
	conn net.Conn
	br   *bufio.Reader
	wmu  sync.Mutex
	seq  atomic.Int64
}

func (m *mockWSConn) writeJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return m.writeFrame(wsOpcodeText, b)
}

func (m *mockWSConn) sendEvent(inner any) error {
	return m.writeJSON(map[string]any{
		"type":    "event",
		"seq":     m.seq.Add(1),
		"payload": inner,
	})
}

func (m *mockWSConn) writeFrame(opcode byte, payload []byte) error {
	m.wmu.Lock()
	defer m.wmu.Unlock()
	var hdr [10]byte
	hdr[0] = 0x80 | (opcode & 0x0f)
	n := len(payload)
	hdrLen := 2
	switch {
	case n <= 125:
		hdr[1] = byte(n)
	case n <= 65535:
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		hdrLen = 4
	default:
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		hdrLen = 10
	}
	buf := make([]byte, hdrLen+n)
	copy(buf[:hdrLen], hdr[:hdrLen])
	copy(buf[hdrLen:], payload)
	_, err := m.conn.Write(buf)
	return err
}

func (m *mockWSConn) readMessage() ([]byte, byte, error) {
	var (
		assembling bool
		msgOp      byte
		msg        []byte
	)
	for {
		var hdr [2]byte
		if _, err := io.ReadFull(m.br, hdr[:]); err != nil {
			return nil, 0, err
		}
		fin := hdr[0]&0x80 != 0
		op := hdr[0] & 0x0f
		masked := hdr[1]&0x80 != 0
		length := uint64(hdr[1] & 0x7f)
		switch length {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(m.br, ext[:]); err != nil {
				return nil, 0, err
			}
			length = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(m.br, ext[:]); err != nil {
				return nil, 0, err
			}
			length = binary.BigEndian.Uint64(ext[:])
		}
		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(m.br, mask[:]); err != nil {
				return nil, 0, err
			}
		}
		payload := make([]byte, length)
		if length > 0 {
			if _, err := io.ReadFull(m.br, payload); err != nil {
				return nil, 0, err
			}
			if masked {
				for i := range payload {
					payload[i] ^= mask[i&3]
				}
			}
		}
		if op >= 0x8 {
			return payload, op, nil
		}
		if op == wsOpcodeContinuation {
			msg = append(msg, payload...)
			if fin {
				return msg, msgOp, nil
			}
			continue
		}
		if fin {
			return payload, op, nil
		}
		assembling = true
		msgOp = op
		msg = append(msg[:0], payload...)
		_ = assembling
	}
}

func TestDirectAPIMultiplexingTargetResolveAndRetry(t *testing.T) {
	srv := newMockRexServer(t)
	var sessionForAnchor atomic.Value
	sessionForAnchor.Store("session:old")
	var resolveCalls atomic.Int32

	srv.handler = func(_ *mockWSConn, method string, payload json.RawMessage) (any, *wireError) {
		switch method {
		case "session.attach_all":
			return map[string]any{"sessions": []any{}}, nil
		case "target.resolve":
			resolveCalls.Add(1)
			var req targetResolveRequest
			_ = json.Unmarshal(payload, &req)
			switch req.Kinds[0] {
			case "session":
				return map[string]any{
					"results": []map[string]any{{
						"query":  req.Queries[0],
						"status": "resolved",
						"target": map[string]any{
							"kind":       "session",
							"session_id": sessionForAnchor.Load().(string),
						},
					}},
				}, nil
			case "block":
				return map[string]any{
					"results": []map[string]any{{
						"query":  req.Queries[0],
						"status": "resolved",
						"target": map[string]any{
							"kind":       "block",
							"session_id": sessionForAnchor.Load().(string),
							"block_id":   "block:resolved-1",
						},
					}},
				}, nil
			case "client":
				return map[string]any{
					"results": []map[string]any{{
						"query":  req.Queries[0],
						"status": "resolved",
						"target": map[string]any{
							"kind":      "client",
							"client_id": "client:app-1",
						},
					}},
				}, nil
			}
		case "session.view":
			var req struct {
				SessionID string `json:"session_id"`
			}
			_ = json.Unmarshal(payload, &req)
			cur := sessionForAnchor.Load().(string)
			if req.SessionID != cur {
				return nil, &wireError{Code: "session_not_found", Status: 404, Message: "moved"}
			}
			return map[string]any{"revision": 7, "session_id": req.SessionID}, nil
		case "com.superlogical.terminal.title":
			var req struct {
				SessionID string `json:"session_id"`
				BlockID   string `json:"block_id"`
			}
			_ = json.Unmarshal(payload, &req)
			return map[string]any{"title": req.SessionID + "/" + req.BlockID}, nil
		case "client.inspect":
			var req struct {
				ClientID string `json:"client_id"`
			}
			_ = json.Unmarshal(payload, &req)
			return map[string]any{
				"client":  map[string]any{"client_id": req.ClientID},
				"actions": []map[string]any{{"name": "session.select", "kind": "client"}},
			}, nil
		}
		return map[string]any{}, nil
	}

	c := NewClient(
		WithServer("http://127.0.0.1:7297"),
		WithDialContext(srv.dialContext),
		WithClientInfo(ClientInfo{Kind: "agent", Name: "polly-test"}),
		WithCLIFallback(false),
	)
	defer c.Close()

	// Concurrent calls across cloned handles must reuse one WebSocket connection.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			view, err := c.ForSession("block:anchor-1").InspectSession(context.Background(), "")
			if err != nil {
				errs <- err
				return
			}
			if view.SessionID != "session:old" || view.Revision != 7 {
				errs <- fmt.Errorf("unexpected view: %+v", view)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if got := srv.conns.Load(); got != 1 {
		t.Fatalf("opened %d connections for concurrent clones, want 1", got)
	}
	srv.mu.Lock()
	hello := srv.lastHello
	srv.mu.Unlock()
	if hello.Client == nil || hello.Client.Name != "polly-test" || hello.APIRevision != controlAPIRevision {
		t.Fatalf("unexpected hello: %+v", hello)
	}

	// Simulate session.transfer_window: anchor now belongs to session:new.
	// The stale cached block->session entry should be invalidated and retried once.
	sessionForAnchor.Store("session:new")
	view, err := c.InspectSession(context.Background(), "block:anchor-1")
	if err != nil {
		t.Fatalf("InspectSession after transfer: %v", err)
	}
	if view.SessionID != "session:new" {
		t.Fatalf("SessionID = %q, want session:new", view.SessionID)
	}

	// Non-canonical block label resolves through target.resolve.
	title, err := c.Title(context.Background(), "block:anchor-1", "editor")
	if err != nil {
		t.Fatalf("Title(editor): %v", err)
	}
	if title.Title != "session:new/block:resolved-1" {
		t.Fatalf("Title = %q", title.Title)
	}

	// Non-canonical client label resolves through target.resolve.
	actions, err := c.ListActions(context.Background(), "studio")
	if err != nil {
		t.Fatalf("ListActions(studio): %v", err)
	}
	if len(actions) != 1 || actions[0].Name != "session.select" {
		t.Fatalf("unexpected actions: %+v", actions)
	}

	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if srv.closedCleanly.Load() == 0 {
		t.Fatalf("expected clean WebSocket close frame 1000")
	}
}

func TestDirectAPIHelpWhoamiPromptSendKeyAndForwards(t *testing.T) {
	srv := newMockRexServer(t)
	srv.helpBody = `{
		"methods": [{"name":"session.view","description":"View session","input_schema":{"type":"object"}}],
		"block_types": [{"creator":"com.superlogical.terminal","methods":[{"name":"format","description":"Format screen","input_schema":{"type":"object"}}]}],
		"http": {"control_path":"/api/control","help_path":"/api/help"}
	}`

	var keyEvents []keyEvent
	var closedBlocks []string
	var mu sync.Mutex

	srv.handler = func(_ *mockWSConn, method string, payload json.RawMessage) (any, *wireError) {
		switch method {
		case "session.attach_all":
			return map[string]any{"sessions": []any{}}, nil
		case "server.whoami":
			return map[string]any{
				"account":   "alex",
				"principal": map[string]any{"kind": "peer", "transport": "unix", "uid": 501},
			}, nil
		case "server.status":
			return map[string]any{
				"pid":           4242,
				"instance_id":   "inst-1",
				"session_count": 1,
				"api_revision":  24,
				"listeners":     []map[string]any{{"endpoint": "unix:///tmp/rex.sock", "primary": true}},
			}, nil
		case "server.version":
			return map[string]any{"rex_version": "0.1.0-preview.24", "api_revision": 24}, nil
		case "target.resolve":
			var req targetResolveRequest
			_ = json.Unmarshal(payload, &req)
			return map[string]any{
				"results": []map[string]any{{
					"query":  req.Queries[0],
					"status": "resolved",
					"target": map[string]any{
						"kind":       req.Kinds[0],
						"session_id": "session:1",
						"window_id":  "window:1",
						"block_id":   "block:1",
					},
				}},
			}, nil
		case "client.keymap":
			return map[string]any{
				"actions": []map[string]any{{"name": "polly_ask", "kind": "lua"}},
			}, nil
		case "client.action":
			var req struct {
				Action string         `json:"action"`
				Args   map[string]any `json:"args"`
			}
			_ = json.Unmarshal(payload, &req)
			ask := req.Args["ask"].(map[string]any)
			if _, hasItems := ask["items"]; hasItems {
				return map[string]any{"result": map[string]any{"id": "row-2"}, "client_actions": []any{}}, nil
			}
			return map[string]any{"result": map[string]any{"text": "typed-line"}, "client_actions": []any{}}, nil
		case "session.describe_block":
			return map[string]any{
				"block": map[string]any{"block_id": "block:1", "creator_name": CreatorTerminal},
			}, nil
		case "com.superlogical.terminal.clear":
			return map[string]any{}, nil
		case "block.event":
			var req struct {
				Event struct {
					Type    string   `json:"type"`
					Payload keyEvent `json:"payload"`
				} `json:"event"`
			}
			_ = json.Unmarshal(payload, &req)
			if req.Event.Type != "key" {
				return nil, &wireError{Code: "bad_request", Status: 400, Message: "expected key event"}
			}
			mu.Lock()
			keyEvents = append(keyEvents, req.Event.Payload)
			mu.Unlock()
			return map[string]any{}, nil
		case "session.list_blocks":
			return map[string]any{
				"blocks": []map[string]any{
					{"block_id": "block:1", "creator_name": CreatorTerminal},
					{"block_id": "block:tun-1", "creator_name": creatorTunnel, "owner": "client:1"},
					{"block_id": "block:tun-2", "creator_name": creatorTunnel, "owner": ""},
				},
			}, nil
		case "com.superlogical.tunnel.info":
			var req struct {
				BlockID string `json:"block_id"`
			}
			_ = json.Unmarshal(payload, &req)
			return map[string]any{"flavor": "dial", "target": "127.0.0.1:8080", "client_address": "127.0.0.1:50000"}, nil
		case "block.close":
			var req struct {
				BlockID string `json:"block_id"`
			}
			_ = json.Unmarshal(payload, &req)
			mu.Lock()
			closedBlocks = append(closedBlocks, req.BlockID)
			mu.Unlock()
			return map[string]any{"block_id": req.BlockID, "revision": 2}, nil
		}
		return map[string]any{}, nil
	}

	c := NewClient(
		WithServer("http://127.0.0.1:7297"),
		WithDialContext(srv.dialContext),
		WithEnvLookup(envMap(nil)),
		WithCLIFallback(false),
	)
	defer c.Close()

	// 1. ListMethods via GET /api/help + DescribeMethod
	list, err := c.ListMethods(context.Background())
	if err != nil {
		t.Fatalf("ListMethods: %v", err)
	}
	if list.HTTP == nil || list.HTTP.ControlPath != "/api/control" || len(list.Methods) != 1 {
		t.Fatalf("unexpected APIList: %+v", list)
	}
	doc, err := c.DescribeMethod(context.Background(), "com.superlogical.terminal.format")
	if err != nil || doc.Name != "com.superlogical.terminal.format" {
		t.Fatalf("DescribeMethod = %+v, %v", doc, err)
	}
	if _, err := c.DescribeMethod(context.Background(), "no.such.method"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing method err = %v, want ErrNotFound", err)
	}

	// 2. Whoami composite
	who, err := c.Whoami(context.Background())
	if err != nil {
		t.Fatalf("Whoami: %v", err)
	}
	if who.Account != "alex" || who.PID != 4242 || who.RexVersion != "0.1.0-preview.24" || who.Endpoint != "unix:///tmp/rex.sock" {
		t.Fatalf("unexpected WhoamiInfo: %+v", who)
	}

	// 3. Pick and Input via client.action (no rex do!)
	ans, err := c.Pick(context.Background(), "session:1", "polly_ask", PickRequest{
		Title: "Pick one",
		Items: []PickItem{{ID: "row-1", Title: "One"}, {ID: "row-2", Title: "Two"}},
	})
	if err != nil || ans.ID != "row-2" {
		t.Fatalf("Pick = %+v, %v", ans, err)
	}
	txt, err := c.Input(context.Background(), "session:1", "polly_ask", InputRequest{Title: "Name"})
	if err != nil || txt != "typed-line" {
		t.Fatalf("Input = %q, %v", txt, err)
	}

	// 4. CallBlock without creator resolves creator via session.describe_block
	if err := c.CallBlock(context.Background(), "session:1", "block:1", "", "clear", nil, nil); err != nil {
		t.Fatalf("CallBlock unqualified: %v", err)
	}

	// 5. SendKey via block.event
	if err := c.SendKey(context.Background(), "session:1", "block:1", "ctrl+c", "enter"); err != nil {
		t.Fatalf("SendKey: %v", err)
	}
	mu.Lock()
	gotKeys := append([]keyEvent(nil), keyEvents...)
	mu.Unlock()
	if len(gotKeys) != 2 || gotKeys[0].Key != "key_c" || gotKeys[0].Mods != "ctrl" || gotKeys[1].Key != "enter" {
		t.Fatalf("unexpected key events: %+v", gotKeys)
	}

	// 6. ListForwards & CloseForwards via direct API
	fwds, err := c.ListForwards(context.Background(), "session:1", false)
	if err != nil || len(fwds) != 2 || fwds[0].State != "active" || fwds[1].State != "orphaned" {
		t.Fatalf("ListForwards = %+v, %v", fwds, err)
	}
	if err := c.CloseForwards(context.Background(), CloseForwardsRequest{SessionID: "session:1", Orphaned: true}); err != nil {
		t.Fatalf("CloseForwards: %v", err)
	}
	mu.Lock()
	gotClosed := append([]string(nil), closedBlocks...)
	mu.Unlock()
	if len(gotClosed) != 1 || gotClosed[0] != "block:tun-2" {
		t.Fatalf("closedBlocks = %v, want [block:tun-2]", gotClosed)
	}
}

func TestDirectAPISubscribeEventsAndCancellation(t *testing.T) {
	srv := newMockRexServer(t)
	srv.handler = func(ws *mockWSConn, method string, _ json.RawMessage) (any, *wireError) {
		if method == "session.attach" {
			go func() {
				time.Sleep(10 * time.Millisecond)
				_ = ws.sendEvent(map[string]any{
					"type": "session_event",
					"payload": map[string]any{
						"session_id": "session:1",
						"event": map[string]any{
							"type":    "session_view_changed",
							"payload": map[string]any{"revision": 3},
						},
					},
				})
				_ = ws.sendEvent(map[string]any{
					"type": "session_event",
					"payload": map[string]any{
						"session_id": "session:1",
						"event": map[string]any{
							"type": "block_event",
							"payload": map[string]any{
								"block_id":     "block:9",
								"creator_name": CreatorTerminal,
								"name":         "child_exited",
								"payload":      map[string]any{"exit_code": 0},
							},
						},
					},
				})
			}()
			return map[string]any{"session_id": "session:1"}, nil
		}
		return map[string]any{}, nil
	}

	c := NewClient(
		WithServer("http://127.0.0.1:7297"),
		WithDialContext(srv.dialContext),
		WithCLIFallback(false),
	)
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	ev, err := c.WaitEvent(ctx, SubscribeOptions{SessionID: "session:1"}, func(ev Event) bool {
		return ev.Creator == CreatorTerminal && ev.Event == "child_exited" && ev.BlockID == "block:9"
	})
	if err != nil {
		t.Fatalf("WaitEvent: %v", err)
	}
	if ev.Type != CreatorTerminal+".child_exited" || ev.SessionID != "session:1" || len(ev.Raw) == 0 {
		t.Fatalf("unexpected normalized event: %+v", ev)
	}
}

func TestDirectAPIFragmentationPingHTTP403AndSizeLimit(t *testing.T) {
	srv := newMockRexServer(t)
	srv.maxMsgBytes = 256 * 1024
	srv.sendPingOnCall = true
	srv.handler = func(_ *mockWSConn, method string, payload json.RawMessage) (any, *wireError) {
		if method == "session.attach_all" {
			return map[string]any{"sessions": []any{}}, nil
		}
		if method == "com.superlogical.terminal.write" {
			var req struct {
				Args struct {
					Data string `json:"data"`
				} `json:"args"`
			}
			_ = json.Unmarshal(payload, &req)
			return map[string]any{"bytes_written": len(req.Args.Data)}, nil
		}
		return map[string]any{}, nil
	}

	c := NewClient(
		WithServer("http://127.0.0.1:7297"),
		WithDialContext(srv.dialContext),
		WithCLIFallback(false),
	)
	defer c.Close()

	// Payload larger than 64 KiB exercises outgoing WebSocket fragmentation + Ping/Pong.
	big := strings.Repeat("a", 100*1024)
	n, err := c.Write(context.Background(), "session:1", "block:1", big)
	if err != nil {
		t.Fatalf("Write(100KiB): %v", err)
	}
	if n != len(big) {
		t.Fatalf("bytes_written = %d, want %d", n, len(big))
	}

	// Payload exceeding server's max_message_bytes fails client-side before sending.
	tooBig := strings.Repeat("b", 300*1024)
	if _, err := c.Write(context.Background(), "session:1", "block:1", tooBig); err == nil {
		t.Fatal("expected too_large error for 300KiB write")
	} else {
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Code != "too_large" {
			t.Fatalf("unexpected error for oversized write: %v", err)
		}
	}

	// HTTP 403 rejection returns structured *APIError.
	srv403 := newMockRexServer(t)
	srv403.rejectHTTPCode = http.StatusForbidden
	srv403.rejectHTTPBody = `{"error":"tailscale peer not allowed"}`
	c403 := NewClient(
		WithServer("http://127.0.0.1:7297"),
		WithDialContext(srv403.dialContext),
		WithCLIFallback(false),
	)
	defer c403.Close()
	_, err = c403.Version(context.Background())
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 403 || !strings.Contains(apiErr.Message, "tailscale peer not allowed") {
		t.Fatalf("HTTP 403 err = %v, want *APIError(status=403)", err)
	}
}

func TestDirectAPIHelpFallbackAndLazyAttach(t *testing.T) {
	srv := newMockRexServer(t)
	srv.helpStatus = http.StatusNotFound
	var attachedSessions []string
	var mu sync.Mutex
	srv.handler = func(_ *mockWSConn, method string, payload json.RawMessage) (any, *wireError) {
		switch method {
		case "session.attach_all":
			return nil, &wireError{Code: "method_not_found", Status: 404, Message: "unknown method"}
		case "session.attach":
			var req struct {
				SessionID string `json:"session_id"`
			}
			_ = json.Unmarshal(payload, &req)
			mu.Lock()
			attachedSessions = append(attachedSessions, req.SessionID)
			mu.Unlock()
			return map[string]any{"session_id": req.SessionID}, nil
		case "help.all":
			return map[string]any{
				"methods": []map[string]any{{"name": "server.version"}},
			}, nil
		case "session.view":
			return map[string]any{"session_id": "session:1", "revision": 1}, nil
		}
		return map[string]any{}, nil
	}

	c := NewClient(
		WithServer("http://127.0.0.1:7297"),
		WithDialContext(srv.dialContext),
		WithCLIFallback(false),
	)
	defer c.Close()

	list, err := c.ListMethods(context.Background())
	if err != nil || len(list.Methods) != 1 || list.Methods[0].Name != "server.version" {
		t.Fatalf("ListMethods fallback = %+v, %v", list, err)
	}
	if _, err := c.InspectSession(context.Background(), "session:1"); err != nil {
		t.Fatalf("InspectSession with lazy attach: %v", err)
	}
	mu.Lock()
	got := append([]string(nil), attachedSessions...)
	mu.Unlock()
	if len(got) != 1 || got[0] != "session:1" {
		t.Fatalf("attachedSessions = %v, want [session:1]", got)
	}
}

func TestDirectAPICLIFallbackAndDisabledFallback(t *testing.T) {
	srv := newMockRexServer(t)
	fr := &fakeRunner{
		run: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
			if bytes.Equal(spec.Stdin, []byte("return {ok = true}")) {
				return CommandResult{Stdout: []byte(`{"ok":true}`)}, nil
			}
			return CommandResult{Stdout: []byte(`{"rex_version":"remote-1"}`)}, nil
		},
	}

	// Direct API + CLI fallback enabled: EvalLua and -S host label route to CLI.
	c := NewClient(
		WithServer("http://127.0.0.1:7297"),
		WithDialContext(srv.dialContext),
		WithCommandRunner(fr),
	)
	defer c.Close()

	var luaRes struct {
		OK bool `json:"ok"`
	}
	if err := c.EvalLua(context.Background(), "return {ok = true}", LuaOptions{}, &luaRes); err != nil || !luaRes.OK {
		t.Fatalf("EvalLua via fallback = %+v, %v", luaRes, err)
	}
	ver, err := c.ForServer("devbox").Version(context.Background())
	if err != nil || ver.RexVersion != "remote-1" {
		t.Fatalf("ForServer(devbox).Version = %+v, %v", ver, err)
	}

	// WithCLIFallback(false) rejects CLI-only operations without invoking runner.
	noCLI := NewClient(
		WithServer("http://127.0.0.1:7297"),
		WithDialContext(srv.dialContext),
		WithCLIFallback(false),
	)
	defer noCLI.Close()
	if _, err := noCLI.EvalLuaRaw(context.Background(), "return 1", LuaOptions{}); err == nil {
		t.Fatal("EvalLuaRaw succeeded with CLI fallback disabled")
	}
	if _, err := noCLI.ForServer("devbox").Version(context.Background()); err == nil {
		t.Fatal("ForServer(devbox) succeeded with CLI fallback disabled")
	}
}

func TestDirectAPIReconnectNoReplayAndIdleClose(t *testing.T) {
	srv := newMockRexServer(t)
	var mutatingCalls atomic.Int32
	dropInFlight := make(chan struct{})
	srv.handler = func(ws *mockWSConn, method string, _ json.RawMessage) (any, *wireError) {
		switch method {
		case "session.attach_all":
			return map[string]any{"sessions": []any{}}, nil
		case "server.version":
			return map[string]any{"rex_version": "0.1.0-preview.24", "api_revision": 24}, nil
		case "session.create":
			mutatingCalls.Add(1)
			// Simulate the server dropping the connection mid-flight after receiving the request.
			_ = ws.conn.Close()
			<-dropInFlight
			return nil, nil
		}
		return map[string]any{}, nil
	}
	defer close(dropInFlight)

	c := NewClient(
		WithServer("http://127.0.0.1:7297"),
		WithDialContext(srv.dialContext),
		WithCLIFallback(false),
	)
	defer c.Close()

	// Configure a short idle timeout to verify clean idle reap.
	c.pool.idleTimeout = 40 * time.Millisecond

	if _, err := c.Version(context.Background()); err != nil {
		t.Fatalf("first Version: %v", err)
	}
	if got := srv.conns.Load(); got != 1 {
		t.Fatalf("conns after first call = %d, want 1", got)
	}

	// Wait for idle timeout to reap the connection cleanly.
	deadline := time.Now().Add(time.Second)
	for srv.closedCleanly.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if srv.closedCleanly.Load() == 0 {
		t.Fatalf("expected idle timeout to close WebSocket cleanly with 1000")
	}

	// Next call reconnects transparently on connection #2.
	if _, err := c.Version(context.Background()); err != nil {
		t.Fatalf("Version after idle reap: %v", err)
	}
	if got := srv.conns.Load(); got != 2 {
		t.Fatalf("conns after idle reconnect = %d, want 2", got)
	}

	// Mid-flight drop on a mutating RPC must return ErrUnreachable and NOT replay.
	_, err := c.CreateSession(context.Background(), CreateSessionRequest{Label: "once"})
	if !errors.Is(err, ErrUnreachable) {
		t.Fatalf("CreateSession mid-flight drop err = %v, want ErrUnreachable", err)
	}
	if got := mutatingCalls.Load(); got != 1 {
		t.Fatalf("mutatingCalls = %d, want 1 (must not replay after wire write)", got)
	}

	// Subsequent call after the drop opens a fresh connection cleanly.
	if _, err := c.Version(context.Background()); err != nil {
		t.Fatalf("Version after mid-flight drop: %v", err)
	}
	if got := srv.conns.Load(); got != 3 {
		t.Fatalf("conns after recovery = %d, want 3", got)
	}
}

// A response may be far larger than the request limit the welcome names: that
// limit is on what the server takes, and a reply over it must neither fail
// nor cost the connection.
func TestDirectAPIReadsResponseLargerThanRequestLimit(t *testing.T) {
	srv := newMockRexServer(t)
	srv.maxMsgBytes = 64 * 1024
	big := strings.Repeat("x", 200*1024)
	srv.handler = func(_ *mockWSConn, method string, _ json.RawMessage) (any, *wireError) {
		switch method {
		case "session.attach_all":
			return map[string]any{"sessions": []any{}}, nil
		case "session.view":
			return map[string]any{"text": big}, nil
		}
		return map[string]any{}, nil
	}
	c := NewClient(
		WithServer("http://127.0.0.1:7297"),
		WithDialContext(srv.dialContext),
		WithCLIFallback(false),
	)
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	raw, err := c.CallRaw(ctx, "session:1", "session.view", nil)
	if err != nil {
		t.Fatalf("CallRaw(200KiB response): %v", err)
	}
	if len(raw) < len(big) {
		t.Fatalf("response is %d bytes, want over %d", len(raw), len(big))
	}
	if _, err := c.CallRaw(ctx, "session:1", "session.focus_block", json.RawMessage(`{"block_id":"block:1"}`)); err != nil {
		t.Fatalf("the connection did not survive the large response: %v", err)
	}
	if got := srv.conns.Load(); got != 1 {
		t.Fatalf("connections = %d, want the one kept", got)
	}
}

// A server that stopped reading leaves a request's write blocked with no
// deadline of the connection's own. The call's context must still end it, and
// the connection it cut a frame on must not be used again.
func TestDirectAPIWriteToAStalledServerEndsWithItsContext(t *testing.T) {
	srv := newMockRexServer(t)
	c := NewClient(
		WithServer("http://127.0.0.1:7297"),
		WithDialContext(srv.dialContext),
		WithCLIFallback(false),
	)
	stall := make(chan struct{})
	defer c.Close()
	defer close(stall)

	ctx := context.Background()
	if _, err := c.CallRaw(ctx, "session:1", "session.view", nil); err != nil {
		t.Fatalf("opening call: %v", err)
	}
	srv.mu.Lock()
	srv.stallReads = stall
	srv.mu.Unlock()
	// The server answers this one and reads nothing after it.
	if _, err := c.CallRaw(ctx, "session:1", "session.view", nil); err != nil {
		t.Fatalf("last call before the stall: %v", err)
	}

	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := c.CallRaw(short, "session:1", "session.view", nil)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("stalled call = %v, want its context's deadline", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a write to a stalled server outlived its context")
	}

	// The frame was cut short, so the next call dials afresh.
	other := newMockRexServer(t)
	c.pool.dialFn = other.dialContext
	if _, err := c.CallRaw(ctx, "session:1", "session.view", nil); err != nil {
		t.Fatalf("call after the stall: %v", err)
	}
	if got := other.conns.Load(); got != 1 {
		t.Fatalf("connections after the stall = %d, want a fresh one", got)
	}
}

// A block moves with its window to another session while the session it left
// lives on, and no event says so. A session-wide request the old session can
// still answer must not go there on a remembered mapping; a request naming
// the block may, since the old session refuses it and the call retries.
func TestDirectAPIStaleBlockSessionNeverAnswersForTheSessionItLeft(t *testing.T) {
	srv := newMockRexServer(t)
	var holder atomic.Value
	holder.Store("session:old")
	var resolves atomic.Int32
	srv.handler = func(_ *mockWSConn, method string, payload json.RawMessage) (any, *wireError) {
		var req struct {
			SessionID string `json:"session_id"`
			BlockID   string `json:"block_id"`
		}
		_ = json.Unmarshal(payload, &req)
		switch method {
		case "session.attach_all":
			return map[string]any{"sessions": []any{}}, nil
		case "target.resolve":
			resolves.Add(1)
			return map[string]any{"results": []map[string]any{{
				"query": "block:anchor-1", "status": "resolved",
				"target": map[string]any{"kind": "session", "session_id": holder.Load().(string)},
			}}}, nil
		case "session.view":
			// Both sessions exist: the one the block left still answers.
			return map[string]any{"revision": 1, "session_id": req.SessionID}, nil
		case "com.superlogical.terminal.title":
			if req.SessionID != holder.Load().(string) {
				return nil, &wireError{Code: "block_not_found", Status: 404, Message: "no such block in this session"}
			}
			return map[string]any{"title": req.SessionID}, nil
		}
		return map[string]any{}, nil
	}
	c := NewClient(
		WithServer("http://127.0.0.1:7297"),
		WithDialContext(srv.dialContext),
		WithCLIFallback(false),
	)
	defer c.Close()
	ctx := context.Background()
	const anchor = "block:anchor-1"

	title := func(want string) {
		t.Helper()
		got, err := c.Title(ctx, anchor, anchor)
		if err != nil || got.Title != want {
			t.Fatalf("Title = %+v, %v; want %s", got, err, want)
		}
	}
	view := func(want string) {
		t.Helper()
		got, err := c.InspectSession(ctx, anchor)
		if err != nil || got.SessionID != want {
			t.Fatalf("InspectSession = %+v, %v; want %s", got, err, want)
		}
	}

	// Requests naming the block share one resolution.
	title("session:old")
	title("session:old")
	if got := resolves.Load(); got != 1 {
		t.Fatalf("resolutions for two block requests = %d, want the one remembered", got)
	}

	holder.Store("session:new")
	// The old session would answer this without complaint.
	view("session:new")
	// And refuses this, which sends the call round again.
	holder.Store("session:newer")
	title("session:newer")

	// A new connection saw none of what moved while there was none, so it
	// starts with nothing remembered.
	if sid, ok := c.pool.cachedBlockSession(anchor); !ok || sid != "session:newer" {
		t.Fatalf("remembered session = %q, %v; want session:newer", sid, ok)
	}
	c.pool.mu.Lock()
	cc := c.pool.conn
	c.pool.mu.Unlock()
	_ = cc.Close()
	if _, err := c.CallRaw(ctx, "", "server.version", nil); err != nil {
		t.Fatalf("call on a new connection: %v", err)
	}
	if got := srv.conns.Load(); got != 2 {
		t.Fatalf("connections = %d, want a second", got)
	}
	if sid, ok := c.pool.cachedBlockSession(anchor); ok {
		t.Fatalf("the new connection kept %q from the last one", sid)
	}
}
