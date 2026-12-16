package codex

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sync/atomic"
	"time"
)

type callback struct {
	client, code string
	err          error
}

// The terminal and browser launcher receive only a short-lived loopback
// link. The authorization URL can carry a private ID-token hint.
func (l *login) listen(ctx context.Context, q url.Values, port int) error {
	listener, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return fmt.Errorf("codex: start loopback listener: %w", err)
	}
	host := listener.Addr().String()
	start := "/start/" + rand.Text()
	l.link = "http://" + host + start
	l.callback = "http://" + host + callbackPath
	q.Set("redirect_uri", l.callback)
	authorize := l.accounts.issuer + "/api/accounts/authorize?" + q.Encode()
	var used atomic.Bool
	l.server = &http.Server{ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 10 * time.Second, MaxHeaderBytes: 16384, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if r.Host == host && r.Method == http.MethodHead && r.URL.Path == start && !used.Load() {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Host != host || r.Method != http.MethodGet || used.Load() {
			http.NotFound(w, r)
			return
		}
		switch r.URL.Path {
		case start:
			w.Header().Set("Location", authorize)
			w.WriteHeader(http.StatusFound)
		case callbackPath:
			cb, err := l.validate(r.URL.RawQuery)
			if err != nil || !used.CompareAndSwap(false, true) {
				http.Error(w, "Invalid sign-in callback", http.StatusBadRequest)
				return
			}
			fmt.Fprintln(w, "Return to the terminal to check your sign-in.")
			http.NewResponseController(w).Flush()
			l.result <- cb
		default:
			http.NotFound(w, r)
		}
	})}
	l.ctx, l.cancel = context.WithTimeout(ctx, 10*time.Minute)
	context.AfterFunc(l.ctx, func() { l.server.Close() })
	go func() {
		if err := l.server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			l.cancel()
		}
	}()
	return nil
}

func (l *login) validate(raw string) (callback, error) {
	invalid := errors.New("codex: invalid callback")
	q, err := url.ParseQuery(raw)
	if err != nil || l.state == "" || q.Get("state") != l.state {
		return callback{}, invalid
	}
	for _, k := range []string{"state", "code", "error", "client_id"} {
		if len(q[k]) > 1 {
			return callback{}, invalid
		}
	}
	if q.Has("error") {
		return callback{err: errors.New("codex: authorization declined or cancelled")}, nil
	}
	client := q.Get("client_id")
	if l.selected.ID != "" {
		if q.Has("client_id") && client != l.selected.ClientID {
			return callback{}, invalid
		}
		client = l.selected.ClientID
	}
	if client == "" || client == dynamicClient || q.Get("code") == "" {
		return callback{}, invalid
	}
	return callback{client: client, code: q.Get("code")}, nil
}
