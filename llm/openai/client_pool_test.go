package openai

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"github.com/alexschlessinger/pollytool/messages"
)

func TestProviderReusesHTTPConnectionsAcrossConcurrentRounds(t *testing.T) {
	for _, tc := range []struct {
		name      string
		streaming bool
	}{
		{name: "streaming_sse_done", streaming: true},
		{name: "buffered_json_newline", streaming: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const (
				workers = 32
				rounds  = 5
			)

			var (
				acceptedConns atomic.Int64
				totalRequests atomic.Int64
				roundMu       sync.Mutex
				roundReady    = make(chan struct{})
				roundInFlight int
			)

			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				totalRequests.Add(1)
				roundMu.Lock()
				ch := roundReady
				roundInFlight++
				if roundInFlight == workers {
					roundInFlight = 0
					roundReady = make(chan struct{})
					close(ch)
				}
				roundMu.Unlock()

				select {
				case <-ch:
				case <-r.Context().Done():
					return
				}

				if tc.streaming {
					w.Header().Set("Content-Type", "text/event-stream")
					flusher, _ := w.(http.Flusher)
					fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n")
					if flusher != nil {
						flusher.Flush()
					}
					fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":1}}\n\n")
					if flusher != nil {
						flusher.Flush()
					}
					fmt.Fprint(w, "data: [DONE]\n\n")
					if flusher != nil {
						flusher.Flush()
					}
					return
				}

				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, "{\"choices\":[{\"message\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":1}}\n")
			}))
			server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				if state == http.StateNew {
					acceptedConns.Add(1)
				}
			}
			server.Start()
			defer server.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			streamMode := contract.Buffered
			if tc.streaming {
				streamMode = contract.Streaming
			}

			for round := range rounds {
				var wg sync.WaitGroup
				errCh := make(chan error, workers)
				for range workers {
					wg.Add(1)
					go func() {
						defer wg.Done()
						// Build a fresh Provider per call as direct callers do; all
						// share httpx's pooled default HTTP client/transport.
						p := NewProvider("test-key", server.URL+"/v1")
						events := p.ChatCompletionStream(ctx, &contract.CompletionRequest{
							Model:      "test-model",
							Messages:   messages.User("hi"),
							StreamMode: streamMode,
						}, messages.NewStreamProcessor())
						var complete *messages.ChatMessage
						for ev := range events {
							if ev == nil {
								continue
							}
							switch ev.Type {
							case messages.EventTypeError:
								errCh <- ev.Error
								return
							case messages.EventTypeComplete:
								complete = ev.Message
							}
						}
						if complete == nil || complete.Content != "ok" {
							errCh <- fmt.Errorf("unexpected completion: %+v", complete)
						}
					}()
				}
				wg.Wait()
				close(errCh)
				for err := range errCh {
					t.Fatalf("round %d failed: %v", round, err)
				}
			}

			if got := totalRequests.Load(); got != workers*rounds {
				t.Fatalf("totalRequests = %d, want %d", got, workers*rounds)
			}
			if got := acceptedConns.Load(); got > workers {
				t.Fatalf("accepted TCP connections = %d across %d requests (%d rounds x %d concurrent), want <= %d", got, workers*rounds, rounds, workers, workers)
			}
		})
	}
}
