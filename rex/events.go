package rex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

// SubscribeOptions configures live server/session event streaming.
type SubscribeOptions struct {
	SessionID string
	All       bool
}

// Event is one decoded JSON event emitted by Rex.
type Event struct {
	Type      string          `json:"type"`
	Event     string          `json:"event,omitempty"`
	SessionID string          `json:"session_id,omitempty"`
	WindowID  string          `json:"window_id,omitempty"`
	BlockID   string          `json:"block_id,omitempty"`
	Creator   string          `json:"creator,omitempty"`
	Data      json.RawMessage `json:"data,omitempty"`
	Raw       json.RawMessage `json:"-"`
}

// EventStream delivers live server/session events from Rex over /api/control
// (or "rex events --json" in CLI mode). Call Close when finished to stop the
// stream cleanly.
type EventStream struct {
	events chan Event
	proc   StreamProcess
	ws     *wsConn
	cancel context.CancelFunc

	done chan struct{}
	mu   sync.Mutex
	err  error
}

// Events returns the channel of decoded events. It closes when the stream
// finishes, errors, or is closed.
func (s *EventStream) Events() <-chan Event { return s.events }

// Err returns the terminal error, if any, after the Events channel closes.
func (s *EventStream) Err() error {
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Close cancels the event stream and closes the underlying connection or process.
func (s *EventStream) Close() error {
	if s == nil {
		return nil
	}
	if s.cancel != nil {
		s.cancel()
	}
	var closeErr error
	if s.ws != nil {
		closeErr = s.ws.Close(1000, "")
	}
	if s.proc != nil {
		closeErr = s.proc.Kill()
	}
	<-s.done
	if closeErr != nil && !errors.Is(closeErr, io.EOF) {
		return closeErr
	}
	return nil
}

// Subscribe starts a live event subscription over /api/control (or via
// "rex events --json" in CLI mode).
func (c *Client) Subscribe(ctx context.Context, opts SubscribeOptions) (*EventStream, error) {
	if ep, ok := c.useDirectAPI(); ok {
		return c.subscribeDirect(ctx, ep, opts)
	}
	subArgs := []string{"events", "--json"}
	if opts.All {
		subArgs = append(subArgs, "--all")
	} else if sid := c.resolveSession(opts.SessionID); sid != "" {
		subArgs = append(subArgs, "-s", sid)
	}
	runCtx, cancel := context.WithCancel(ctx)
	proc, err := c.startStream(runCtx, subArgs, nil)
	if err != nil {
		cancel()
		return nil, err
	}

	stream := &EventStream{
		events: make(chan Event, 32),
		proc:   proc,
		cancel: cancel,
		done:   make(chan struct{}),
	}

	go stream.pump(runCtx)
	return stream, nil
}

func (c *Client) subscribeDirect(ctx context.Context, ep endpoint, opts SubscribeOptions) (*EventStream, error) {
	var targetSID string
	if !opts.All {
		rawSID := c.resolveSession(opts.SessionID)
		sid, _, err := c.resolveSessionDirect(ctx, c.ensurePool(), ep, rawSID, false)
		if err != nil {
			return nil, err
		}
		targetSID = sid
	}

	ws, err := dialWebSocket(ctx, c.dialFn, ep, controlSubprotocol)
	if err != nil {
		return nil, err
	}

	hsDeadline := time.Now().Add(5 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(hsDeadline) {
		hsDeadline = d
	}
	_ = ws.conn.SetDeadline(hsDeadline)

	helloBytes, err := encodeHello(c.clientInfo)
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
		return nil, fmt.Errorf("%w: read welcome: %w", ErrUnreachable, err)
	}
	var welcome wireWelcome
	if err := json.Unmarshal(welcomeRaw, &welcome); err != nil || welcome.Type != "welcome" || welcome.Protocol != controlSubprotocol {
		_ = ws.Close(1002, "unexpected welcome")
		return nil, fmt.Errorf("rex events: invalid welcome")
	}
	var attachMethod string
	var attachPayload json.RawMessage
	if opts.All {
		attachMethod = "session.attach_all"
		attachPayload = json.RawMessage(`{"event_scope":"all"}`)
	} else {
		attachMethod = "session.attach"
		attachPayload, err = json.Marshal(map[string]string{"session_id": targetSID})
		if err != nil {
			_ = ws.Close(1000, "")
			return nil, err
		}
	}
	reqBytes, err := json.Marshal(wireRequest{
		Type:    "request",
		ID:      "attach",
		Method:  attachMethod,
		Payload: attachPayload,
	})
	if err != nil {
		_ = ws.Close(1000, "")
		return nil, err
	}
	if err := ws.WriteText(reqBytes); err != nil {
		_ = ws.Close(1000, "")
		return nil, fmt.Errorf("%w: %s: %w", ErrUnreachable, attachMethod, err)
	}

	// Wait for attach response; buffer any events that arrive ahead of it.
	var earlyEvents []struct {
		seq int64
		ev  Event
	}
	var attachSeq int64
	for {
		raw, err := ws.ReadText(maxInboundMessageBytes)
		if err != nil {
			_ = ws.Close(1000, "")
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("rex events: %w", err)
		}
		var msg wireMessage
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		switch msg.Type {
		case "response":
			if msg.ID != "attach" {
				continue
			}
			if msg.Error != nil {
				_ = ws.Close(1000, "")
				return nil, &APIError{
					Method:  attachMethod,
					Status:  msg.Error.Status,
					Code:    msg.Error.Code,
					Message: msg.Error.Message,
				}
			}
			attachSeq = msg.Seq
			goto attached
		case "event":
			if ev, ok := decodeControlEvent(raw, msg.Payload); ok {
				earlyEvents = append(earlyEvents, struct {
					seq int64
					ev  Event
				}{seq: msg.Seq, ev: ev})
			}
		}
	}
attached:
	_ = ws.conn.SetDeadline(time.Time{})

	runCtx, cancel := context.WithCancel(ctx)
	stream := &EventStream{
		events: make(chan Event, 64),
		ws:     ws,
		cancel: cancel,
		done:   make(chan struct{}),
	}

	var queued []Event
	for _, item := range earlyEvents {
		if item.seq > attachSeq {
			queued = append(queued, item.ev)
		}
	}
	go stream.pumpWS(runCtx, queued)
	return stream, nil
}

func (s *EventStream) pumpWS(ctx context.Context, initial []Event) {
	defer close(s.done)
	defer close(s.events)

	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		ticker := time.NewTicker(controlPingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				_ = s.ws.Close(1000, "")
				return
			case <-ticker.C:
				if err := s.ws.WritePing(nil); err != nil {
					_ = s.ws.Close(1000, "")
					return
				}
			case <-stopWatch:
				return
			}
		}
	}()

	for _, ev := range initial {
		select {
		case s.events <- ev:
		case <-ctx.Done():
			s.setErr(ctx.Err())
			return
		}
	}

	for {
		raw, err := s.ws.ReadText(maxInboundMessageBytes)
		if err != nil {
			if ctx.Err() != nil {
				s.setErr(ctx.Err())
			} else if !errors.Is(err, io.EOF) {
				s.setErr(fmt.Errorf("rex events: %w", err))
			}
			return
		}
		var msg wireMessage
		if err := json.Unmarshal(raw, &msg); err != nil || msg.Type != "event" {
			continue
		}
		ev, ok := decodeControlEvent(raw, msg.Payload)
		if !ok {
			continue
		}
		select {
		case s.events <- ev:
		case <-ctx.Done():
			s.setErr(ctx.Err())
			return
		}
	}
}

func (s *EventStream) setErr(err error) {
	s.mu.Lock()
	s.err = err
	s.mu.Unlock()
}

func decodeControlEvent(raw []byte, payload json.RawMessage) (Event, bool) {
	var outer struct {
		Type    string          `json:"type"`
		Payload json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal(payload, &outer); err != nil || outer.Type == "" {
		return Event{}, false
	}

	rawCopy := append(json.RawMessage(nil), raw...)

	if outer.Type == "session_event" {
		var se struct {
			SessionID string `json:"session_id"`
			Event     struct {
				Type    string          `json:"type"`
				Payload json.RawMessage `json:"payload"`
			} `json:"event"`
		}
		if err := json.Unmarshal(outer.Payload, &se); err != nil || se.Event.Type == "" {
			return Event{}, false
		}
		if se.Event.Type == "block_event" {
			var be struct {
				BlockID     string          `json:"block_id"`
				CreatorName string          `json:"creator_name"`
				Name        string          `json:"name"`
				Payload     json.RawMessage `json:"payload"`
			}
			if err := json.Unmarshal(se.Event.Payload, &be); err != nil {
				return Event{}, false
			}
			evType := be.Name
			if be.CreatorName != "" && be.Name != "" {
				evType = be.CreatorName + "." + be.Name
			}
			return Event{
				Type:      evType,
				Event:     be.Name,
				SessionID: se.SessionID,
				BlockID:   be.BlockID,
				Creator:   be.CreatorName,
				Data:      be.Payload,
				Raw:       rawCopy,
			}, true
		}

		var fields struct {
			WindowID string `json:"window_id"`
			BlockID  string `json:"block_id"`
		}
		_ = json.Unmarshal(se.Event.Payload, &fields)
		return Event{
			Type:      se.Event.Type,
			SessionID: se.SessionID,
			WindowID:  fields.WindowID,
			BlockID:   fields.BlockID,
			Data:      se.Event.Payload,
			Raw:       rawCopy,
		}, true
	}

	var serverFields struct {
		SessionID string `json:"session_id"`
		Session   *struct {
			SessionID string `json:"session_id"`
		} `json:"session"`
	}
	_ = json.Unmarshal(outer.Payload, &serverFields)
	sid := serverFields.SessionID
	if sid == "" && serverFields.Session != nil {
		sid = serverFields.Session.SessionID
	}
	return Event{
		Type:      outer.Type,
		SessionID: sid,
		Data:      outer.Payload,
		Raw:       rawCopy,
	}, true
}

func (s *EventStream) pump(ctx context.Context) {
	defer close(s.done)
	defer close(s.events)

	var stderrBuf strings.Builder
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		if se := s.proc.Stderr(); se != nil {
			_, _ = io.Copy(&stderrBuf, se)
		}
	}()

	reader := bufio.NewReaderSize(s.proc.Stdout(), 64*1024)
	var streamErr error
	for {
		line, err := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			ev, parseErr := decodeEvent(trimmed)
			if parseErr != nil {
				streamErr = fmt.Errorf("rex events: decode event: %w", parseErr)
				break
			}
			select {
			case s.events <- ev:
			case <-ctx.Done():
				streamErr = ctx.Err()
			}
			if streamErr != nil {
				break
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				streamErr = err
			}
			break
		}
	}

	if ctx.Err() != nil {
		_ = s.proc.Kill()
	}
	waitErr := s.proc.Wait()
	<-stderrDone

	if streamErr == nil && ctx.Err() == nil && waitErr != nil {
		if msg := cleanErrorMessage(stderrBuf.String()); msg != "" {
			streamErr = fmt.Errorf("rex events: %s", msg)
		} else {
			streamErr = fmt.Errorf("rex events: %w", waitErr)
		}
	} else if streamErr == nil && ctx.Err() != nil {
		streamErr = ctx.Err()
	}

	s.mu.Lock()
	s.err = streamErr
	s.mu.Unlock()
}

func decodeEvent(raw []byte) (Event, error) {
	var ev Event
	if err := json.Unmarshal(raw, &ev); err != nil {
		return Event{}, err
	}
	ev.Raw = append(json.RawMessage(nil), raw...)
	return ev, nil
}

// WaitEvent subscribes to events and blocks until match returns true, ctx is
// canceled, or the stream terminates. The subscription is always closed before
// WaitEvent returns.
func (c *Client) WaitEvent(ctx context.Context, opts SubscribeOptions, match func(Event) bool) (Event, error) {
	if match == nil {
		return Event{}, fmt.Errorf("rex wait event: match predicate is required")
	}
	stream, err := c.Subscribe(ctx, opts)
	if err != nil {
		return Event{}, err
	}
	defer stream.Close()

	for {
		select {
		case <-ctx.Done():
			return Event{}, ctx.Err()
		case ev, ok := <-stream.Events():
			if !ok {
				if err := stream.Err(); err != nil {
					return Event{}, err
				}
				return Event{}, io.EOF
			}
			if match(ev) {
				return ev, nil
			}
		}
	}
}
