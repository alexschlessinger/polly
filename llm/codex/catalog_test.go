package codex

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
)

// catalogJSON is shaped like the backend's answer on 2026-09-25: a hidden
// row, a retiring model with its successor, reasoning levels beyond what
// api.openai.com takes, and service tiers on the rows that name them.
const catalogJSON = `{"models":[
  {"slug":"gpt-6-sol","display_name":"GPT-6-Sol","description":"Frontier.","context_window":272000,"max_output_tokens":128000,"supported_reasoning_levels":[{"effort":"low"},{"effort":"medium"},{"effort":"high"},{"effort":"xhigh"},{"effort":"max"},{"effort":"ultra"}],"default_reasoning_level":"medium","visibility":"list","minimal_client_version":"0.155.0","upgrade":null,"service_tiers":[{"id":"priority","name":"Fast","description":"1.5x speed"}],"additional_speed_tiers":["fast"]},
  {"slug":"gpt-5.5","display_name":"GPT-5.5","context_window":272000,"supported_reasoning_levels":["low","medium","high"],"input_modalities":["text","image"],"visibility":"list","upgrade":{"model":"gpt-5.6-sol","retirement_at":"2026-10-14T19:00:00Z"},"service_tiers":[],"additional_speed_tiers":[]},
  {"slug":"gpt-reserve","display_name":"GPT-Reserve","context_window":272000,"visibility":"hide"},
  "not a record"
]}`

// catalogServer answers the catalog endpoint, checking the request is
// signed, and records how many times it was asked.
func catalogServer(t *testing.T, status int, body string) (*httptest.Server, *int) {
	t.Helper()
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/v1/models" || r.URL.RawQuery != "" {
			t.Errorf("request %s", r.URL)
		}
		if r.Header.Get("Authorization") != "Bearer tok-1" || r.Header.Get("chatgpt-account-id") != "" || r.Header.Get("originator") != "" || r.Header.Get("Accept") != "application/json" {
			t.Errorf("headers %v", r.Header)
		}
		if _, sent := r.Header["Session-Id"]; sent {
			t.Error("catalog request carries a session id")
		}
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(server.Close)
	return server, &calls
}

func TestListModelsDecodesTheBackendCatalog(t *testing.T) {
	server, calls := catalogServer(t, 200, catalogJSON)
	target := contract.ModelTarget{Provider: "codex", BaseURL: server.URL + "/v1"}
	cat, err := ListModels(context.Background(), server.Client(), target, newFakeLogin())
	if err != nil {
		t.Fatal(err)
	}
	if *calls != 1 || len(cat.Models) != 2 || !cat.Partial {
		t.Fatalf("catalog = %+v after %d calls", cat, *calls)
	}
	sol, five := cat.Models[0], cat.Models[1]
	if five.ID != "gpt-5.5" || sol.ID != "gpt-6-sol" {
		t.Fatalf("order = %s, %s", five.ID, sol.ID)
	}
	if sol.Name != "GPT-6-Sol" || sol.Description != "Frontier." || *sol.ContextTokens != 272000 || *sol.OutputTokens != 128000 || !*sol.Chat || !*sol.Tools || !*sol.Reasoning {
		t.Fatalf("sol = %+v", sol)
	}
	if strings.Join(sol.ReasoningEfforts, ",") != "low,medium,high,xhigh,max,ultra" || !sol.ReasoningEffortsComplete || *sol.ReasoningDefaultEffort != "medium" {
		t.Fatalf("sol reasoning = %+v", sol.ModelCapabilities)
	}
	if five.Lifecycle["shutdown_date"] != "2026-10-14T19:00:00Z" || five.Lifecycle["successor"] != "gpt-5.6-sol" || len(sol.Lifecycle) != 0 {
		t.Fatalf("lifecycle: 5.5 %v, sol %v", five.Lifecycle, sol.Lifecycle)
	}
	if strings.Join(sol.InputModalities, ",") != "image,text" || strings.Join(five.InputModalities, ",") != "image,text" || five.OutputTokens != nil {
		t.Fatalf("modalities: sol %v, 5.5 %v (%v)", sol.InputModalities, five.InputModalities, five.OutputTokens)
	}
	if strings.Join(five.ReasoningEfforts, ",") != "low,medium,high" {
		t.Fatalf("5.5 reasoning = %v", five.ReasoningEfforts)
	}
	if !sol.Parameters[contract.ParameterServiceTier] || len(sol.Parameters) != 1 || five.Parameters == nil || five.Parameters[contract.ParameterServiceTier] || sol.ParametersComplete {
		t.Fatalf("fast tier: sol %v, 5.5 %v", sol.Parameters, five.Parameters)
	}

	target.Model = "gpt-5.5"
	cat, err = ListModels(context.Background(), server.Client(), target, newFakeLogin())
	if err != nil || len(cat.Models) != 1 || cat.Models[0].ID != "gpt-5.5" {
		t.Fatalf("named lookup = %+v, %v", cat, err)
	}
	target.Model = "gpt-4"
	if _, err := ListModels(context.Background(), server.Client(), target, newFakeLogin()); !errors.Is(err, contract.ErrModelMetadataUnknown) {
		t.Fatalf("unknown model: %v", err)
	}
	// A hidden model is left off the listing but answers to its name.
	target.Model = "gpt-reserve"
	if cat, err := ListModels(context.Background(), server.Client(), target, newFakeLogin()); err != nil || len(cat.Models) != 1 || cat.Models[0].ID != "gpt-reserve" || cat.Models[0].Parameters != nil {
		t.Fatalf("hidden model by name = %+v, %v", cat, err)
	}
}

func TestDecodeModelServiceTiers(t *testing.T) {
	for _, tc := range []struct {
		record    map[string]any
		tiers     []string
		supported bool
	}{
		{map[string]any{"service_tiers": []any{map[string]any{"id": "priority"}}}, []string{"priority"}, true},
		{map[string]any{"service_tiers": []any{map[string]any{"id": "ultrafast"}}}, []string{"ultrafast"}, true},
		{map[string]any{"service_tiers": []any{map[string]any{"id": "flex", "name": "Fast"}}}, []string{"flex"}, false},
		{map[string]any{"additional_speed_tiers": []any{"fast"}}, []string{"priority"}, true},
		{map[string]any{"additional_speed_tiers": []any{"ultrafast"}}, []string{"ultrafast"}, true},
		{map[string]any{"service_tiers": []any{map[string]any{"id": "ultrafast"}}, "additional_speed_tiers": []any{"fast", "ultrafast"}}, []string{"priority", "ultrafast"}, true},
		{map[string]any{"service_tiers": []any{}}, []string{}, false},
		{map[string]any{"additional_speed_tiers": []any{}}, []string{}, false},
		{map[string]any{"service_tiers": nil}, []string{}, false},
		{map[string]any{"service_tiers": nil, "additional_speed_tiers": []any{"fast"}}, []string{"priority"}, true},
		{map[string]any{"service_tiers": nil, "additional_speed_tiers": []any{"priority", "turbo", nil}}, []string{}, false},
		{map[string]any{}, nil, false},
	} {
		m := decodeModel(tc.record)
		if got := m.ServiceTiers; !reflect.DeepEqual(got, tc.tiers) {
			t.Errorf("%v: tiers = %#v, want %#v", tc.record, got, tc.tiers)
		}
		if supported, known := m.Parameters[contract.ParameterServiceTier]; supported != tc.supported || known != (tc.tiers != nil) {
			t.Errorf("%v: supported = %t, known = %t", tc.record, supported, known)
		}
	}
}

func TestListModelsDoesNotGuessPlanAccess(t *testing.T) {
	for _, status := range []int{200, 500} {
		server, _ := catalogServer(t, status, `{"data":[{"id":"gpt-5.5"}]}`)
		for _, model := range []string{"", "gpt-5.5"} {
			cat, err := ListModels(t.Context(), server.Client(), contract.ModelTarget{Model: model, BaseURL: server.URL + "/v1"}, newFakeLogin())
			if err == nil || len(cat.Models) != 0 {
				t.Fatalf("guessed model availability %v %v", cat, err)
			}
		}
	}
}

func TestListModelsNeedsASignIn(t *testing.T) {
	server, calls := catalogServer(t, 200, catalogJSON)
	target := contract.ModelTarget{Provider: "codex", BaseURL: server.URL + "/v1"}
	login := newFakeLogin()
	login.signedOut = true
	if _, err := ListModels(context.Background(), server.Client(), target, login); !errors.Is(err, contract.ErrModelMetadataUnknown) {
		t.Fatalf("signed out: %v", err)
	}
	if _, err := ListModels(context.Background(), server.Client(), target, nil); !errors.Is(err, contract.ErrModelMetadataUnknown) {
		t.Fatalf("no login: %v", err)
	}
	if *calls != 0 {
		t.Fatalf("backend asked %d times without a sign-in", *calls)
	}
}
func TestSingleStoreCatalogRetriesOnlyForSameAccount(t *testing.T) {
	for _, change := range []bool{false, true} {
		f := newLegacyIssuer(t)
		s := newTestStore(t, f)
		if _, err := s.Save(f.tokens()); err != nil {
			t.Fatal(err)
		}
		calls := 0
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.URL.Host != "chatgpt.com" || r.Header.Get(accountHeader) != "acct_1" {
				t.Fatalf("wrong resource or account: %v", r.URL)
			}
			if calls == 1 {
				if change {
					f.account = "acct_2"
					if _, err := NewStore(s.Path()).Save(f.tokens()); err != nil {
						t.Fatal(err)
					}
				}
				return &http.Response{StatusCode: 401, Body: http.NoBody}, nil
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"models":[{"slug":"a"}]}`))}, nil
		})}
		cat, err := ListModels(t.Context(), client, contract.ModelTarget{BaseURL: "https://example.invalid"}, s)
		if change {
			if !errors.Is(err, errAccountChanged) || calls != 1 || len(cat.Models) != 0 || f.tokenCalls() != 0 {
				t.Fatalf("account changed: catalog=%v, err=%v, calls=%d", cat, err, calls)
			}
		} else if err != nil || calls != 2 || len(cat.Models) != 1 || f.tokenCalls() != 1 {
			t.Fatalf("rotation: catalog=%v, err=%v, calls=%d", cat, err, calls)
		}
	}
}

func TestSingleStoreCatalogOutageAndRefusal(t *testing.T) {
	f := newLegacyIssuer(t)
	s := newTestStore(t, f)
	if _, err := s.Save(f.tokens()); err != nil {
		t.Fatal(err)
	}
	for _, status := range []int{500, 403} {
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: status, Body: http.NoBody}, nil
		})}
		cat, err := ListModels(t.Context(), client, contract.ModelTarget{Model: "gpt-5.5"}, s)
		if err == nil || cat.Partial != (status == 500) || (len(cat.Models) > 0) != (status == 500) {
			t.Fatalf("status %d: catalog=%v, err=%v", status, cat, err)
		}
	}
}
