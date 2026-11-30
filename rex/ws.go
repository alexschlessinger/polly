package rex

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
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
	"time"
	"unicode/utf8"
)

const (
	wsGUID               = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	wsOpcodeContinuation = 0x0
	wsOpcodeText         = 0x1
	wsOpcodeBinary       = 0x2
	wsOpcodeClose        = 0x8
	wsOpcodePing         = 0x9
	wsOpcodePong         = 0xA

	wsFragmentSize = 64 * 1024

	// wsAbortGrace is how long a frame already being written gets to finish
	// once its context ends. A write to a peer that is reading finishes far
	// sooner, so a call canceled just as its request goes out does not cut
	// the frame and cost every other call the connection; a stalled one
	// fails this much later.
	wsAbortGrace = 100 * time.Millisecond
)

// errNothingWritten wraps a context's error when a write gave up while still
// waiting its turn: no byte of the message reached the wire, and the
// connection is as good as it was. Any other write error leaves a frame or a
// fragmented message cut short, and the stream unusable.
var errNothingWritten = errors.New("websocket write not started")

// ctxMutex is a mutex whose Lock gives up when a context ends.
type ctxMutex chan struct{}

func newCtxMutex() ctxMutex { return make(ctxMutex, 1) }

func (m ctxMutex) Lock(ctx context.Context) error {
	select {
	case m <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m ctxMutex) Unlock() { <-m }

type wsCloseError struct {
	Code   uint16
	Reason string
}

func (e *wsCloseError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("websocket closed (status=%d): %s", e.Code, e.Reason)
	}
	if e.Code != 0 {
		return fmt.Sprintf("websocket closed (status=%d)", e.Code)
	}
	return "websocket closed"
}

// wsConn is a minimal RFC 6455 client connection speaking uncompressed frames
// over an arbitrary net.Conn (Unix socket or TCP/TLS). Compression extensions
// are intentionally omitted so the initial Rex hello frame (<512 bytes) is
// always sent uncompressed.
type wsConn struct {
	conn net.Conn
	br   *bufio.Reader

	// writeTimeout bounds each frame's write when set, so a peer that
	// stopped reading fails the write instead of holding it, and every
	// writer queued behind it, forever. It is set once, after the handshake
	// (which runs under the connection's own deadline) and before the
	// connection is shared.
	writeTimeout time.Duration

	dataWrite  ctxMutex // serializes multi-fragment data messages
	frameWrite ctxMutex // serializes individual frames so Pong can interleave
	closed     atomic.Bool
}

func dialWebSocket(ctx context.Context, dialFn DialFunc, ep endpoint, subprotocol string) (*wsConn, error) {
	if dialFn == nil {
		var d net.Dialer
		dialFn = d.DialContext
	}
	rawConn, err := dialEndpointConn(ctx, dialFn, ep)
	if err != nil {
		return nil, err
	}

	// Abort the HTTP Upgrade handshake promptly if ctx is canceled.
	done := make(chan struct{})
	var canceled atomic.Bool
	go func() {
		select {
		case <-ctx.Done():
			canceled.Store(true)
			_ = rawConn.SetDeadline(time.Now())
		case <-done:
		}
	}()
	if deadline, ok := ctx.Deadline(); ok {
		_ = rawConn.SetDeadline(deadline)
	} else {
		_ = rawConn.SetDeadline(time.Now().Add(10 * time.Second))
	}

	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		close(done)
		_ = rawConn.Close()
		return nil, fmt.Errorf("websocket key: %w", err)
	}
	wsKey := base64.StdEncoding.EncodeToString(nonce[:])

	var reqBuf strings.Builder
	fmt.Fprintf(&reqBuf, "GET %s HTTP/1.1\r\n", ep.controlPath)
	fmt.Fprintf(&reqBuf, "Host: %s\r\n", ep.hostHeader)
	reqBuf.WriteString("Upgrade: websocket\r\n")
	reqBuf.WriteString("Connection: Upgrade\r\n")
	fmt.Fprintf(&reqBuf, "Sec-WebSocket-Key: %s\r\n", wsKey)
	reqBuf.WriteString("Sec-WebSocket-Version: 13\r\n")
	if subprotocol != "" {
		fmt.Fprintf(&reqBuf, "Sec-WebSocket-Protocol: %s\r\n", subprotocol)
	}
	reqBuf.WriteString("\r\n")

	if _, err := io.WriteString(rawConn, reqBuf.String()); err != nil {
		close(done)
		_ = rawConn.Close()
		if canceled.Load() {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: write upgrade: %w", ErrUnreachable, err)
	}

	br := bufio.NewReaderSize(rawConn, 16*1024)
	dummyReq := &http.Request{Method: http.MethodGet}
	resp, err := http.ReadResponse(br, dummyReq)
	close(done)
	if err != nil {
		_ = rawConn.Close()
		if canceled.Load() {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: read upgrade response: %w", ErrUnreachable, err)
	}

	if resp.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		_ = resp.Body.Close()
		_ = rawConn.Close()
		return nil, httpAPIError("connect", resp.StatusCode, body)
	}
	_ = resp.Body.Close()

	if !strings.EqualFold(strings.TrimSpace(resp.Header.Get("Upgrade")), "websocket") ||
		!headerHasToken(resp.Header.Values("Connection"), "upgrade") {
		_ = rawConn.Close()
		return nil, fmt.Errorf("websocket handshake: server did not upgrade connection")
	}
	if resp.Header.Get("Sec-WebSocket-Accept") != computeWebSocketAccept(wsKey) {
		_ = rawConn.Close()
		return nil, fmt.Errorf("websocket handshake: invalid Sec-WebSocket-Accept")
	}
	if subprotocol != "" && strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Protocol")) != subprotocol {
		_ = rawConn.Close()
		return nil, fmt.Errorf("websocket handshake: server selected subprotocol %q, want %q", resp.Header.Get("Sec-WebSocket-Protocol"), subprotocol)
	}

	if err := rawConn.SetDeadline(time.Time{}); err != nil {
		_ = rawConn.Close()
		return nil, fmt.Errorf("websocket handshake: clear deadline: %w", err)
	}
	return &wsConn{conn: rawConn, br: br, dataWrite: newCtxMutex(), frameWrite: newCtxMutex()}, nil
}

func dialEndpointConn(ctx context.Context, dialFn DialFunc, ep endpoint) (net.Conn, error) {
	network := "tcp"
	if ep.kind == endpointUnix {
		network = "unix"
	}
	rawConn, err := dialFn(ctx, network, ep.addr)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: dial %s %s: %w", ErrUnreachable, network, ep.addr, err)
	}
	if ep.tls {
		tlsConn := tls.Client(rawConn, &tls.Config{
			ServerName: ep.tlsServerName,
			MinVersion: tls.VersionTLS12,
		})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = rawConn.Close()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("%w: tls handshake %s: %w", ErrUnreachable, ep.addr, err)
		}
		return tlsConn, nil
	}
	return rawConn, nil
}

func computeWebSocketAccept(key string) string {
	h := sha1.New()
	_, _ = io.WriteString(h, key)
	_, _ = io.WriteString(h, wsGUID)
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func headerHasToken(values []string, token string) bool {
	for _, v := range values {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

func httpAPIError(method string, status int, body []byte) *APIError {
	msg := strings.TrimSpace(string(body))
	var parsed struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &parsed); err == nil && strings.TrimSpace(parsed.Error) != "" {
		msg = strings.TrimSpace(parsed.Error)
	}
	if msg == "" {
		msg = http.StatusText(status)
	}
	code := ""
	switch status {
	case http.StatusBadRequest:
		code = "bad_request"
	case http.StatusForbidden:
		code = "refused"
	case http.StatusNotFound:
		code = "not_found"
	case http.StatusConflict:
		code = "conflict"
	}
	return &APIError{
		Method:  method,
		Status:  status,
		Code:    code,
		Message: msg,
		Stderr:  strings.TrimSpace(string(body)),
	}
}

// WriteText writes one UTF-8 text message, fragmenting payloads larger than
// wsFragmentSize so control frames (Ping/Pong) can interleave safely.
func (w *wsConn) WriteText(payload []byte) error {
	return w.WriteTextContext(context.Background(), payload)
}

// WriteTextContext is WriteText giving up when ctx ends, whether it is
// waiting behind another message or its own frame is stuck on a peer that
// stopped reading. An error wrapping errNothingWritten left the connection
// untouched; any other means it must be dropped.
func (w *wsConn) WriteTextContext(ctx context.Context, payload []byte) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", errNothingWritten, err)
	}
	if err := w.dataWrite.Lock(ctx); err != nil {
		return fmt.Errorf("%w: %w", errNothingWritten, err)
	}
	defer w.dataWrite.Unlock()

	if len(payload) <= wsFragmentSize {
		return w.writeFrame(ctx, true, wsOpcodeText, payload)
	}
	for offset := 0; offset < len(payload); offset += wsFragmentSize {
		end := offset + wsFragmentSize
		if end > len(payload) {
			end = len(payload)
		}
		opcode := byte(wsOpcodeContinuation)
		if offset == 0 {
			opcode = wsOpcodeText
		}
		fin := end == len(payload)
		if err := w.writeFrame(ctx, fin, opcode, payload[offset:end]); err != nil {
			if offset > 0 && errors.Is(err, errNothingWritten) {
				// Earlier fragments are on the wire: the message is cut.
				return fmt.Errorf("websocket message cut short after %d bytes: %w", offset, ctx.Err())
			}
			return err
		}
	}
	return nil
}

func (w *wsConn) WritePing(payload []byte) error {
	if len(payload) > 125 {
		payload = payload[:125]
	}
	return w.writeFrame(context.Background(), true, wsOpcodePing, payload)
}

func (w *wsConn) WritePong(payload []byte) error {
	if len(payload) > 125 {
		payload = payload[:125]
	}
	return w.writeFrame(context.Background(), true, wsOpcodePong, payload)
}

// Close sends a WebSocket Close frame (if not already sent) and closes the
// underlying network connection.
func (w *wsConn) Close(code uint16, reason string) error {
	if !w.closed.CompareAndSwap(false, true) {
		return w.conn.Close()
	}
	var payload []byte
	if code != 0 {
		if len(reason) > 123 {
			reason = reason[:123]
		}
		payload = make([]byte, 2+len(reason))
		binary.BigEndian.PutUint16(payload[:2], code)
		copy(payload[2:], reason)
	}
	// Best effort, and briefly: a write stuck on a peer that stopped reading
	// may hold the frame lock, and must not hold the close up with it.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = w.writeFrame(ctx, true, wsOpcodeClose, payload)
	return w.conn.Close()
}

// writeFrame writes one frame, waiting its turn behind any other. An error
// wrapping errNothingWritten means ctx ended during that wait.
func (w *wsConn) writeFrame(ctx context.Context, fin bool, opcode byte, payload []byte) error {
	var header [14]byte
	headerLen := 2
	b0 := opcode & 0x0f
	if fin {
		b0 |= 0x80
	}
	header[0] = b0

	n := len(payload)
	switch {
	case n <= 125:
		header[1] = 0x80 | byte(n)
	case n <= 65535:
		header[1] = 0x80 | 126
		binary.BigEndian.PutUint16(header[2:4], uint16(n))
		headerLen = 4
	default:
		header[1] = 0x80 | 127
		binary.BigEndian.PutUint64(header[2:10], uint64(n))
		headerLen = 10
	}

	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return fmt.Errorf("websocket mask: %w", err)
	}
	copy(header[headerLen:headerLen+4], mask[:])
	headerLen += 4

	frame := make([]byte, headerLen+n)
	copy(frame[:headerLen], header[:headerLen])
	for i := range n {
		frame[headerLen+i] = payload[i] ^ mask[i&3]
	}

	if err := w.frameWrite.Lock(ctx); err != nil {
		return fmt.Errorf("%w: %w", errNothingWritten, err)
	}
	defer w.frameWrite.Unlock()
	return w.writeLocked(ctx, frame)
}

// writeLocked puts frame on the wire, giving up when the write timeout passes
// or, after a short grace, when ctx ends. Either leaves the frame cut short.
// The caller holds frameWrite, so the deadlines set here are this frame's
// alone.
func (w *wsConn) writeLocked(ctx context.Context, frame []byte) error {
	if w.writeTimeout > 0 {
		_ = w.conn.SetWriteDeadline(time.Now().Add(w.writeTimeout))
	}
	var mu sync.Mutex
	written := false
	stop := context.AfterFunc(ctx, func() {
		mu.Lock()
		defer mu.Unlock()
		if !written {
			_ = w.conn.SetWriteDeadline(time.Now().Add(wsAbortGrace))
		}
	})
	_, err := w.conn.Write(frame)
	mu.Lock()
	written = true
	mu.Unlock()
	if !stop() && err == nil {
		// ctx ended as the frame went out whole. The deadline that set must
		// not fail the next frame of a connection that sets none of its own.
		_ = w.conn.SetWriteDeadline(time.Time{})
	}
	return err
}

// ReadText reads the next complete text message, answering Ping frames
// automatically and enforcing maxBytes on the reassembled payload.
func (w *wsConn) ReadText(maxBytes int) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = 1 << 20
	}
	var (
		assembling bool
		msg        []byte
	)
	for {
		fin, opcode, payload, err := w.readFrame(maxBytes - len(msg))
		if err != nil {
			return nil, err
		}
		switch opcode {
		case wsOpcodePing:
			_ = w.WritePong(payload)
			continue
		case wsOpcodePong:
			continue
		case wsOpcodeClose:
			var ce wsCloseError
			if len(payload) >= 2 {
				ce.Code = binary.BigEndian.Uint16(payload[:2])
				if len(payload) > 2 {
					ce.Reason = string(payload[2:])
				}
			}
			_ = w.Close(1000, "")
			return nil, &ce
		case wsOpcodeText:
			if assembling {
				return nil, errors.New("websocket protocol error: unexpected text frame during fragmented message")
			}
			if fin {
				if !utf8.Valid(payload) {
					return nil, errors.New("websocket protocol error: invalid UTF-8 text frame")
				}
				return payload, nil
			}
			assembling = true
			msg = append(msg[:0], payload...)
		case wsOpcodeContinuation:
			if !assembling {
				return nil, errors.New("websocket protocol error: unexpected continuation frame")
			}
			msg = append(msg, payload...)
			if fin {
				if !utf8.Valid(msg) {
					return nil, errors.New("websocket protocol error: invalid UTF-8 text message")
				}
				return msg, nil
			}
		case wsOpcodeBinary:
			return nil, errors.New("websocket protocol error: unexpected binary frame on control connection")
		default:
			return nil, fmt.Errorf("websocket protocol error: unknown opcode %d", opcode)
		}
	}
}

func (w *wsConn) readFrame(maxPayload int) (fin bool, opcode byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err := io.ReadFull(w.br, hdr[:]); err != nil {
		return false, 0, nil, err
	}
	if hdr[0]&0x70 != 0 {
		return false, 0, nil, errors.New("websocket protocol error: non-zero RSV bits")
	}
	fin = hdr[0]&0x80 != 0
	opcode = hdr[0] & 0x0f
	masked := hdr[1]&0x80 != 0
	length := uint64(hdr[1] & 0x7f)

	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(w.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(w.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		if ext[0]&0x80 != 0 {
			return false, 0, nil, errors.New("websocket protocol error: invalid 64-bit frame length")
		}
		length = binary.BigEndian.Uint64(ext[:])
	}

	if opcode >= 0x8 {
		if !fin || length > 125 {
			return false, 0, nil, errors.New("websocket protocol error: invalid control frame")
		}
	} else if maxPayload >= 0 && length > uint64(maxPayload) {
		return false, 0, nil, fmt.Errorf("websocket message exceeds limit (%d bytes)", maxPayload)
	}

	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(w.br, mask[:]); err != nil {
			return false, 0, nil, err
		}
	}

	payload = make([]byte, length)
	if length > 0 {
		if _, err := io.ReadFull(w.br, payload); err != nil {
			return false, 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= mask[i&3]
			}
		}
	}
	return fin, opcode, payload, nil
}
