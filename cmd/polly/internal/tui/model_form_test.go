package tui

import (
	"context"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"image"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/llm"
	tcell "github.com/gdamore/tcell/v3"
	ui "github.com/metaspartan/gotui/v5"
)

func formKey(r *managedREPL, key string) {
	r.handleModalEvent(ui.Event{Type: ui.KeyboardEvent, ID: key})
}
func newFormREPL(t *testing.T) (*managedREPL, *llm.MultiPass) {
	t.Helper()
	if os.Getenv("HOME") == testMainHome {
		t.Setenv("HOME", t.TempDir())
	}
	mp := llm.NewMultiPass(map[string]string{"openai": "environment-key"})
	a := llm.NewAgent(mp, nil, llm.AgentConfig{})
	t.Cleanup(func() { a.Close() })
	r := newManagedREPL(&appconfig.Config{}, "form", 0, 0)
	r.work.close()
	r.work = nil
	r.state = &engine.ConversationState{Agent: a, Settings: appconfig.Settings{Model: "openai/current"}}
	r.OpenSetupForm()
	return r, mp
}
func TestModelFormConfirmedTextToolsSuggestions(t *testing.T) {
	yes, no := true, false
	caps := llm.ModelCapabilities{Chat: &yes, Tools: &yes, InputModalities: []string{"text"}, OutputModalities: []string{"text"}}
	noTools := caps
	noTools.Tools = &no
	nonText := caps
	nonText.OutputModalities = []string{"image"}
	f := &modelForm{provider: "openrouter", selected: -1, infos: map[string]llm.ModelInfo{
		"good":      {ID: "good", ModelCapabilities: caps},
		"unknown":   {ID: "unknown"},
		"text-only": {ID: "text-only", ModelCapabilities: noTools},
		"image":     {ID: "image", ModelCapabilities: nonText},
		"route": {ID: "route", Routed: true, ModelCapabilities: noTools, Endpoints: []llm.ModelEndpointInfo{
			{ID: "works", ModelCapabilities: caps}, {ID: "no-tools", ModelCapabilities: noTools}, {ID: "offline", Status: "offline", ModelCapabilities: caps},
		}},
	}}
	f.updateSuggestions()
	// Models the catalog says nothing about are listed; those it rules out
	// are not.
	if !slices.Equal(f.suggestions, []string{"good", "route:works", "unknown"}) {
		t.Fatalf("suggestions: %v", f.suggestions)
	}
	f.model.SetText("route:w")
	f.updateSuggestions()
	if !slices.Equal(f.suggestions, []string{"route:works"}) {
		t.Fatalf("hosts: %v", f.suggestions)
	}
	f.selected = 0
	f.updateSuggestions()
	if f.selected != 0 {
		t.Fatal("refresh lost selection")
	}
}
func TestModelFormApplyCancelKeysAndPersistence(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	path := filepath.Join(home, appconfig.UserConfigDirName, appconfig.UserConfigFileName)
	const launchConfig = "POLLYTOOL_MODEL=openai/launch-default\n"
	writeFile(t, path, launchConfig)
	r, mp := newFormREPL(t)
	store := testOpenMemoryStore(t, nil)
	r.state.Session = testAcquireSession(t, store, "form")
	f := r.model.modal.modelForm
	f.provider = "openrouter"
	f.model.SetText("org/manual:host")
	f.infos["org/manual"] = llm.ModelInfo{ID: "org/manual", Endpoints: []llm.ModelEndpointInfo{{ID: "host"}}}
	f.key.SetText("draft-secret")
	f.keyChanged = true
	if mp.APIKeySource("openrouter") != "" || r.state.Settings.Model != "openai/current" {
		t.Fatal("draft applied early")
	}
	formKey(r, "<Escape>")
	if f.key.Text() != "" || mp.APIKeySource("openrouter") != "" {
		t.Fatal("cancel retained/installed secret")
	}
	if after, err := os.ReadFile(path); err != nil || string(after) != launchConfig {
		t.Fatalf("cancel rewrote launch defaults: %q, %v", after, err)
	}
	r.OpenSetupForm()
	f = r.model.modal.modelForm
	f.provider = "openrouter"
	f.model.SetText("org/manual:host")
	f.infos["org/manual"] = llm.ModelInfo{ID: "org/manual", Endpoints: []llm.ModelEndpointInfo{{ID: "host"}}}
	f.key.SetText("draft-secret")
	f.keyChanged = true
	f.contextLimit.SetText("32000")
	f.contextChanged = true
	formKey(r, "<Enter>")
	if r.model.modal != nil || mp.APIKeySource("openrouter") != "session" {
		t.Fatal("Apply failed")
	}
	md, err := r.state.Session.GetMetadata(context.Background())
	if err != nil || md.Model != "openrouter/org/manual" || md.ModelHost != "host" || md.MaxHistoryTokens != 32000 {
		t.Fatalf("session metadata: %+v %v", md, err)
	}
	got := strings.Join(transcriptTexts(r.model), "\n")
	if !strings.Contains(got, "defaults saved to "+appconfig.UserConfigDisplayPath) {
		t.Fatalf("confirmation lacks saved file: %s", got)
	}
	savedConfig, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fmt.Sprintf("%+v", md), "draft-secret") || strings.Contains(r.model.ed.Text(), "draft-secret") || strings.Contains(got, "draft-secret") || strings.Contains(string(savedConfig), "draft-secret") {
		t.Fatal("key escaped form")
	}
	r.OpenSetupForm()
	f = r.model.modal.modelForm
	if f.model.Text() != "org/manual:host" {
		t.Fatalf("pin not restored into the current model: %q", f.model.Text())
	}
	f.model.SetText("org/next")
	formKey(r, "<Enter>")
	if r.state.Settings.ModelHost != "" {
		t.Fatal("old host retained")
	}
	mp.SetAPIKey("ollama", "old-override")
	r.state.Settings.Model = "ollama/llama3"
	r.OpenKeyManager()
	formKey(r, "<C-u>")
	formKey(r, "<Enter>")
	if mp.APIKeySource("ollama") != "" {
		t.Fatal("clear did not remove override")
	}
	mp.SetAPIKey("openai", "old-override")
	r.state.Settings.Model = "openai/current"
	r.OpenKeyManager()
	formKey(r, "<C-u>")
	formKey(r, "<Enter>")
	if mp.APIKeySource("openai") != "environment" {
		t.Fatal("clear did not restore environment")
	}
}
func TestModelFormProviderRouteAndPaste(t *testing.T) {
	r, _ := newFormREPL(t)
	f := r.model.modal.modelForm
	for range len(appconfig.ValidModelProviders) {
		if f.provider == "huggingface" {
			break
		}
		formKey(r, "<Right>")
	}
	if f.provider != "huggingface" || f.focus != formFieldProvider || r.state.Settings.Model != "openai/current" {
		t.Fatal("provider selection applied early")
	}
	yes := true
	caps := llm.ModelCapabilities{Chat: &yes, Tools: &yes}
	f.infos = map[string]llm.ModelInfo{"org/model": {ID: "org/model", Routed: true, ModelCapabilities: caps, Endpoints: []llm.ModelEndpointInfo{{ID: "host", ModelCapabilities: caps}}}}
	formKey(r, "<Down>")
	f.model.SetText("org/")
	f.updateSuggestions()
	formKey(r, "<Tab>")
	formKey(r, "<Tab>")
	if f.model.Text() != "org/model:host" {
		t.Fatalf("Tab did not reach the host route: %q", f.model.Text())
	}
	formKey(r, "<Down>")
	formKey(r, pasteStartID)
	for _, ch := range "secret" {
		formKey(r, string(ch))
	}
	formKey(r, "<Enter>")
	formKey(r, "<Tab>")
	formKey(r, pasteEndID)
	if f.focus != formFieldKey || f.key.Text() != "secret" {
		t.Fatal("paste triggered form actions")
	}
	formKey(r, "<Enter>")
	if r.state.Settings.Model != "huggingface/org/model:host" || r.state.Settings.ModelHost != "" {
		t.Fatal("HF route lost")
	}
}
func TestModelFormTabCyclesOriginalQuery(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	r, _ := newFormREPL(t)
	r.closeModal()
	r.OpenSetupForm()
	f := r.model.modal.modelForm
	f.focus = formFieldModel
	yes := true
	f.infos = map[string]llm.ModelInfo{}
	for _, id := range []string{"alpha-one", "alpha-two", "beta"} {
		f.infos[id] = llm.ModelInfo{ID: id, ModelCapabilities: llm.ModelCapabilities{Chat: &yes, Tools: &yes}}
	}
	f.model.SetText("alpha")
	f.updateSuggestions()
	text := plainStyledText(f.text(20, 70))
	if !strings.Contains(text, "alpha│-one") || f.model.Text() != "alpha" {
		t.Fatal("completion shadow missing or changed the draft")
	}
	formKey(r, "<Left>")
	if strings.Contains(plainStyledText(f.text(20, 70)), "-one") {
		t.Fatal("shadow shown while editing inside the name")
	}
	formKey(r, "<End>")
	for _, want := range []string{"alpha-one", "alpha-two", "alpha-one"} {
		formKey(r, "<Tab>")
		if f.model.Text() != want || f.focus != 1 {
			t.Fatalf("got %s, want %s", f.model.Text(), want)
		}
	}
	if f.completionShadow() != " → alpha-two" {
		t.Fatal("shadow did not follow the next Tab result")
	}
	key := tcell.NewEventKey(tcell.KeyBacktab, "", tcell.ModNone)
	r.handleModalEvent(ui.Event{Type: ui.KeyboardEvent, ID: fmt.Sprintf("<Key:%v>", key.Key()), Payload: key})
	if f.model.Text() != "alpha-two" || f.focus != 1 {
		t.Fatal("Shift-Tab did not reverse completion")
	}
	formKey(r, "<C-u>")
	formKey(r, "b")
	formKey(r, "<Tab>")
	if f.model.Text() != "beta" {
		t.Fatal("editing did not reset completion query")
	}
}

func TestModelFormInvalidApplyKeepsDraftAndKey(t *testing.T) {
	r, mp := newFormREPL(t)
	f := r.model.modal.modelForm
	f.model.SetText("two words")
	f.key.SetText("secret")
	f.keyChanged = true
	formKey(r, "<Enter>")
	if r.model.modal == nil || f.err == "" || mp.APIKeySource("openai") != "environment" {
		t.Fatal("invalid Apply mutated settings/key")
	}
}
func TestModelFormNarrowWideMasksKey(t *testing.T) {
	r, _ := newFormREPL(t)
	f := r.model.modal.modelForm
	f.key.SetText("never-show-this-secret")
	f.keyChanged = true
	f.focus = 2
	for _, width := range []int{40, 60, 100} {
		text := plainStyledText(f.modal.text(24, width))
		if strings.Contains(text, "never-show") || !strings.Contains(text, "apply") || !strings.Contains(text, "***") || strings.Contains(text, "•") {
			t.Fatalf("render: %s", text)
		}
		for _, line := range strings.Split(text, "\n") {
			if len([]rune(line)) > width {
				t.Fatalf("overflow width %d: %s", width, line)
			}
		}
	}
}
func TestModelFormDisregardsLateDiscovery(t *testing.T) {
	for _, change := range []string{"key", "navigation", "revision", "draft"} {
		t.Run(change, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				close(entered)
				<-release
				fmt.Fprint(w, `{"data":[{"id":"new-model"}]}`)
			}))
			defer server.Close()
			r, mp := newFormREPL(t)
			r.closeModal()
			r.config.BaseURL = server.URL
			r.work = newREPLWork()
			defer r.work.close()
			r.uiTasks = make(chan func(), 4)
			r.OpenSetupForm()
			f := r.model.modal.modelForm
			<-entered
			switch change {
			case "key":
				mp.SetAPIKey("openai", "new-key")
			case "navigation":
				r.openModal(&replModal{title: "elsewhere"})
			case "revision":
				f.revision++
			case "draft":
				f.focus = 2
				formKey(r, "x")
			}
			close(release)
			select {
			case apply := <-r.uiTasks:
				apply()
			case <-time.After(100 * time.Millisecond):
			}
			if len(f.infos) != 0 {
				t.Fatal("stale discovery applied")
			}
		})
	}
}
func TestModelFormDiscoveryUsesDraftKeyWithoutInstalling(t *testing.T) {
	auth := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		auth <- req.Header.Get("Authorization")
		fmt.Fprint(w, `{"data":[]}`)
	}))
	defer server.Close()
	r, mp := newFormREPL(t)
	r.closeModal()
	r.config.BaseURL = server.URL
	r.OpenSetupForm()
	r.work = newREPLWork()
	defer r.work.close()
	r.uiTasks = make(chan func(), 8)
	f := r.model.modal.modelForm
	f.key.SetText("preview")
	f.keyChanged = true
	r.fetchFormCatalog(f, false)
	select {
	case got := <-auth:
		if got != "Bearer preview" {
			t.Fatal(got)
		}
	case <-time.After(time.Second):
		t.Fatal("no preview")
	}
	if mp.APIKeySource("openai") != "environment" {
		t.Fatal("preview installed key")
	}
	mp.SetAPIKey("openai", "runtime")
	f.key.Clear()
	r.fetchFormCatalog(f, false)
	select {
	case got := <-auth:
		if got != "Bearer environment-key" {
			t.Fatal(got)
		}
	case <-time.After(time.Second):
		t.Fatal("no clear preview")
	}
}
func TestModelFormRoutesKeepNativeModelIDs(t *testing.T) {
	for _, tc := range []struct{ provider, name, want, host string }{
		{"openrouter", "org/model:free", "openrouter/org/model:free", ""},
		{"openrouter", "org/model:free:host", "openrouter/org/model:free", "host"},
		{"openrouter", "org/model:free:unknown", "openrouter/org/model:free:unknown", ""},
		{"openrouter", "org/manual:variant", "openrouter/org/manual:variant", ""},
		{"openrouter", "org/manual:", "openrouter/org/manual:", ""},
		{"ollama", "model:latest", "ollama/model:latest", ""},
	} {
		f := &modelForm{provider: tc.provider, infos: map[string]llm.ModelInfo{"org/model:free": {ID: "org/model:free", Endpoints: []llm.ModelEndpointInfo{{ID: "host"}}}}}
		f.model.SetText(tc.name)
		model, host, err := f.route()
		if model != tc.want || host != tc.host || err != nil {
			t.Fatalf("%+v: %s %s %v", tc, model, host, err)
		}
	}
}

func TestModelFormSavedRouteSurvivesCatalogChanges(t *testing.T) {
	for _, route := range []struct{ model, host string }{
		{"org/model:variant", ""},
		{"org/model", "upstream"},
		{"org/model:variant", "upstream/turbo"},
	} {
		for _, state := range []string{"loading", "failed", "refresh", "key-edit", "restored-text"} {
			t.Run(route.model+":"+route.host+"/"+state, func(t *testing.T) {
				r, _ := newFormREPL(t)
				r.state.Settings.Model, r.state.Settings.ModelHost = "openrouter/"+route.model, route.host
				r.openSetupFormAt(formFieldContext)
				f := r.model.modal.modelForm
				f.hasKey = true
				switch state {
				case "loading":
					f.status = "Loading suggestions…"
				case "failed":
					f.setCatalog(llm.ModelCatalog{Partial: true, Error: "discovery unavailable"})
				case "refresh":
					// Even a conflicting exact catalog ID cannot reinterpret a saved pin.
					f.setCatalog(llm.ModelCatalog{Models: []llm.ModelInfo{{ID: f.model.Text()}}})
				case "key-edit":
					f.focus = formFieldKey
					formKey(r, "x")
					if !f.keyChanged || len(f.infos) != 0 {
						t.Fatal("credential edit did not clear discovery")
					}
				case "restored-text":
					f.infos["other"] = llm.ModelInfo{ID: "other"}
					f.model.SetText("other")
					_, _, _ = f.route()
					f.setCatalog(llm.ModelCatalog{})
					f.model.SetText(f.initialModel)
				}
				f.contextLimit.SetText("32000")
				f.contextChanged = true
				r.applyModelForm(f)
				if r.model.modal != nil || r.state.Settings.Model != "openrouter/"+route.model || r.state.Settings.ModelHost != route.host || r.state.Settings.MaxHistoryTokens != 32000 {
					t.Fatalf("context Apply changed route: model=%q host=%q error=%q", r.state.Settings.Model, r.state.Settings.ModelHost, f.err)
				}
			})
		}
	}
}

func TestModelFormDiscoveredSelectionSurvivesRefreshAndKeyEdit(t *testing.T) {
	for _, change := range []string{"refresh", "key-edit"} {
		t.Run(change, func(t *testing.T) {
			r, _ := newFormREPL(t)
			f := r.model.modal.modelForm
			f.provider = "openrouter"
			f.hasKey = true
			f.focus = formFieldModel
			f.model.Clear()
			yes := true
			caps := llm.ModelCapabilities{Chat: &yes, Tools: &yes}
			f.infos = map[string]llm.ModelInfo{"org/model:variant": {ID: "org/model:variant", Routed: true, ModelCapabilities: caps, Endpoints: []llm.ModelEndpointInfo{{ID: "host", ModelCapabilities: caps}}}}
			formKey(r, "<Tab>")
			formKey(r, "<Tab>")
			if f.model.Text() != "org/model:variant:host" {
				t.Fatalf("Tab completion = %q", f.model.Text())
			}
			if change == "refresh" {
				f.setCatalog(llm.ModelCatalog{Models: []llm.ModelInfo{{ID: "org/model:variant:host"}}})
			} else {
				f.focus = formFieldKey
				formKey(r, "x")
			}
			r.applyModelForm(f)
			if r.model.modal != nil || r.state.Settings.Model != "openrouter/org/model:variant" || r.state.Settings.ModelHost != "host" {
				t.Fatalf("selected route lost: model=%q host=%q error=%q", r.state.Settings.Model, r.state.Settings.ModelHost, f.err)
			}
		})
	}
}

func TestModelFormExactIDPrecedesDiscoveredRoute(t *testing.T) {
	f := &modelForm{provider: "openrouter", infos: map[string]llm.ModelInfo{
		"org/model":         {ID: "org/model", Endpoints: []llm.ModelEndpointInfo{{ID: "variant"}}},
		"org/model:variant": {ID: "org/model:variant"},
	}}
	f.model.SetText("org/model:variant")
	model, host, err := f.route()
	if err != nil || model != "openrouter/org/model:variant" || host != "" {
		t.Fatalf("exact ID was split: %q %q %v", model, host, err)
	}
	f.setCatalog(llm.ModelCatalog{})
	model, host, err = f.route()
	if err != nil || model != "openrouter/org/model:variant" || host != "" {
		t.Fatal("refresh lost exact ID provenance")
	}
}

// formClick clicks the first target of kind and n the last paint made.
func formClick(t *testing.T, r *managedREPL, f *modelForm, kind formHitKind, n int) {
	t.Helper()
	for _, hit := range f.hits {
		if hit.kind == kind && hit.n == n {
			r.handleModalEvent(mouseEvent("<MouseLeft>", f.modal.bounds.Min.Add(hit.rect.Min)))
			return
		}
	}
	t.Fatalf("no click target %d/%d in %+v", kind, n, f.hits)
}

func TestModelFormMouseTargets(t *testing.T) {
	r, mp := newFormREPL(t)
	mp.SetAPIKey(appconfig.ValidModelProviders[1], "second-key")
	f := r.model.modal.modelForm
	f.modal.text(20, 80)
	f.modal.bounds = image.Rect(0, 10, 80, 30)
	formClick(t, r, f, hitCycle, 1)
	if f.provider != appconfig.ValidModelProviders[1] || f.focus != formFieldProvider {
		t.Fatalf("mouse provider cycle failed: provider=%q focus=%d", f.provider, f.focus)
	}
	f.modal.text(20, 80)
	formClick(t, r, f, hitField, formFieldModel)
	if f.focus != formFieldModel {
		t.Fatalf("mouse field click focus=%d", f.focus)
	}
	f.model.SetText("manual")
	f.modal.text(20, 80)
	formClick(t, r, f, hitApply, 0)
	if r.model.modal != nil || r.state.Settings.Model != appconfig.ValidModelProviders[1]+"/manual" {
		t.Fatalf("mouse Apply failed: modal=%v model=%q err=%q", r.model.modal != nil, r.state.Settings.Model, f.err)
	}
}

func TestModelFormPersistenceFailureDoesNotInstallKey(t *testing.T) {
	r, mp := newFormREPL(t)
	store := testOpenMemoryStore(t, nil)
	r.state.Session = testAcquireSession(t, store, "closed-form")
	r.state.Session.Close()
	f := r.model.modal.modelForm
	f.model.SetText("new")
	f.key.SetText("new-secret")
	f.keyChanged = true
	r.applyModelForm(f)
	if f.err == "" || r.state.Settings.Model != "openai/current" || mp.APIKeySource("openai") != "environment" {
		t.Fatal("failed persistence applied draft")
	}
}

func TestModelFormArrowNavigation(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	r, _ := newFormREPL(t)
	r.closeModal()
	r.OpenSetupForm()
	f := r.model.modal.modelForm
	if f.status != "" {
		t.Fatal("unavailable catalog showed a notice")
	}
	f.suggestions = []string{"first", "second"}
	for _, step := range []struct {
		key   string
		focus int
	}{
		{"<Up>", 0}, {"<Up>", 0}, {"<Down>", 1}, {"<Down>", 2}, {"<Down>", 3},
		{"<Down>", 4}, {"<Down>", 5}, {"<Down>", 6}, {"<Down>", 7}, {"<Down>", 7},
		{"<Up>", 6}, {"<Up>", 5}, {"<Up>", 4}, {"<Up>", 3}, {"<Up>", 2}, {"<Up>", 1},
	} {
		formKey(r, step.key)
		if f.focus != step.focus {
			t.Fatalf("%s: focus=%d", step.key, f.focus)
		}
	}
	if f.model.Text() != "current" {
		t.Fatal("arrows changed model")
	}
	formKey(r, "<Up>")
	formKey(r, "<Tab>")
	if f.focus != 0 {
		t.Fatal("Tab changed provider focus")
	}
	previous := f.provider
	formKey(r, "<Right>")
	formKey(r, "<Left>")
	if f.provider != previous || f.focus != 0 {
		t.Fatal("horizontal provider navigation failed")
	}
}

func TestModelFormCatalogRefreshKeepsLoadedHostCompletions(t *testing.T) {
	yes := true
	caps := llm.ModelCapabilities{Chat: &yes, Tools: &yes}
	info := llm.ModelInfo{ID: "org/model", Routed: true, ModelCapabilities: caps, Endpoints: []llm.ModelEndpointInfo{{ID: "host", ModelCapabilities: caps}}}
	f := &modelForm{provider: "openrouter", selected: 0, completing: true, completionQuery: "org/", suggestions: []string{"org/model", "org/model:host"}, details: map[string]llm.ModelInfo{"org/model": info}}
	f.model.SetText("org/model")
	f.setCatalog(llm.ModelCatalog{Models: []llm.ModelInfo{{ID: "org/model", Routed: true, ModelCapabilities: caps}}})
	f.updateSuggestions()
	if !slices.Equal(f.suggestions, []string{"org/model", "org/model:host"}) || f.selected != 0 || f.model.Text() != "org/model" {
		t.Fatal("refresh lost host completion or changed the input")
	}
}

func TestStatusModelClickOpensFormWithoutChangingDraft(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	withDisplayTTY(t)
	r, screen := affordanceTestREPL(t)
	r.state = &engine.ConversationState{Settings: appconfig.Settings{Model: "openai/test-model"}}
	m := r.model
	m.status.modelName = r.state.Settings.Model
	m.ed.SetText("unfinished prompt")
	m.busy = true
	r.render()
	_, height := screen.Size()
	placement := m.status.modelField
	if placement.Cols == 0 {
		t.Fatal("model has no click target")
	}
	point := image.Pt(placement.X, height-1)
	hoverAt(t, r, point)
	if m.modal != nil || underlinedRun(t, screen, height-1) != "test-model" {
		t.Fatal("model hover did not underline its target")
	}
	r.handleEvent(mouseEvent("<MouseLeft>", point))
	if m.modal == nil || m.modal.modelForm == nil || m.modal.title != "Setup" || m.modal.modelForm.model.Text() != "test-model" {
		t.Fatal("model click did not open the setup form")
	}
	if m.ed.Text() != "unfinished prompt" || !m.busy {
		t.Fatal("model click disturbed the conversation")
	}
	r.closeModal()
	m.statusRow(8)
	if m.status.modelField.Cols != 0 {
		t.Fatal("hidden model retained a click target")
	}
	m.statusRow(100)
	m.quiet = true
	m.statusRow(100)
	if m.status.modelField.Cols != 0 {
		t.Fatal("quiet status retained model target")
	}
}

// The thinking field cycles the drafted model's own vocabulary, so the form
// cannot save an effort its provider would reject.
func TestModelFormThinkingCycleFollowsTheProvider(t *testing.T) {
	efforts := func(f *modelForm) []string {
		var seen []string
		for range 12 {
			f.cycleThinking(1)
			if slices.Contains(seen, f.thinking) {
				break
			}
			seen = append(seen, f.thinking)
		}
		return seen
	}
	f := &modelForm{provider: "anthropic", thinking: "off"}
	f.model.SetText("claude-sonnet-4-6")
	if got := efforts(f); !slices.Contains(got, "max") {
		t.Fatalf("a native provider lost a level it clamps: %v", got)
	}
	f = &modelForm{provider: "openrouter", thinking: "off"}
	f.model.SetText("org/model")
	if got := efforts(f); slices.Contains(got, "max") || !slices.Contains(got, "xhigh") {
		t.Fatalf("gateway vocabulary: %v", got)
	}
	// A model that advertises its own complete list is what the field follows.
	f.infos = map[string]llm.ModelInfo{"org/model": {ID: "org/model",
		ModelCapabilities: llm.ModelCapabilities{ReasoningEfforts: []string{"low", "max"}, ReasoningEffortsComplete: true}}}
	f.thinking = "off"
	if got := efforts(f); !slices.Equal(got, []string{"dynamic", "low", "max", "off"}) {
		t.Fatalf("advertised efforts: %v", got)
	}
}

func TestSetupFormFieldsAndSkipRecordsFirstRun(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	r, _ := newFormREPL(t)
	r.config.Setup = true
	r.config.BaseURL = "http://localhost:11434/v1"
	r.closeModal()
	r.OpenSetupForm()
	f := r.model.modal.modelForm
	if f.modal.title != "Setup" {
		t.Fatalf("setup form state: %+v", f)
	}
	text := plainStyledText(f.modal.text(30, 76))
	for _, want := range []string{"› Provider  ‹ openai ›", "Endpoint  http://localhost:11434/v1", "Effort    high", "Theme     default", "Sandbox   " + appconfig.DefaultSandboxPreset, "Enter apply"} {
		if !strings.Contains(text, want) {
			t.Fatalf("form lacks %q:\n%s", want, text)
		}
	}
	// Down walks through every extra field; the cycling fields step with
	// the arrows.
	for f.focus != formFieldThinking {
		formKey(r, "<Down>")
	}
	formKey(r, "<Right>")
	if f.thinking != "xhigh" {
		t.Fatalf("thinking after Right = %q", f.thinking)
	}
	// The cycle wraps: from the first word, Left lands on the last.
	f.thinking = "off"
	formKey(r, "<Left>")
	if f.thinking != "max" {
		t.Fatalf("thinking did not wrap: %q", f.thinking)
	}
	formKey(r, "<Down>")
	if f.focus != formFieldTheme {
		t.Fatalf("focus = %d, want the theme field", f.focus)
	}
	formKey(r, "<Right>")
	if f.theme == f.initialTheme || !slices.Contains(appconfig.AllThemeNames(), f.theme) {
		t.Fatalf("theme after Right = %q (initial %q)", f.theme, f.initialTheme)
	}
	formKey(r, "<Down>")
	if f.focus != formFieldSandbox {
		t.Fatalf("focus = %d, want the sandbox field", f.focus)
	}
	formKey(r, "<Right>")
	if f.sandbox {
		t.Fatal("sandbox did not flip to none")
	}
	if text := plainStyledText(f.modal.text(30, 76)); !strings.Contains(text, "› Sandbox   ‹ none ›") || !strings.Contains(text, "from the next launch") {
		t.Fatal("a flipped sandbox field is not rendered")
	}
	// Escape takes the previewed theme and the sandbox draft back.
	theme := f.initialTheme
	formKey(r, "<Escape>")
	if f.theme != theme || f.sandbox {
		t.Fatalf("Escape kept the draft: theme %q sandbox %v", f.theme, f.sandbox)
	}
	if r.model.modal != nil {
		t.Fatal("Escape did not close the first-run form")
	}
	path := filepath.Join(home, appconfig.UserConfigDirName, appconfig.UserConfigFileName)
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != appconfig.UserConfigHeader {
		t.Fatalf("skip should write a header-only file: %q %v", raw, err)
	}
	if !strings.Contains(strings.Join(transcriptTexts(r.model), "\n"), "Setup skipped") {
		t.Fatalf("notices: %v", transcriptTexts(r.model))
	}
}

func TestSkippedSetupNoticesAMissingKey(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	r, _ := newFormREPL(t)
	r.closeModal()
	// openai has an environment key: dismissing the form says nothing about it.
	r.OpenSetupForm()
	formKey(r, "<Escape>")
	if got := strings.Join(transcriptTexts(r.model), "\n"); strings.Contains(got, "no API key") {
		t.Fatalf("keyed provider noticed: %q", got)
	}
	// A session left on a provider without a key gets the launch refusal as a notice.
	r.state.Settings.Model = "anthropic/claude-sonnet-4-6"
	r.OpenSetupForm()
	formKey(r, "<Escape>")
	if got := strings.Join(transcriptTexts(r.model), "\n"); !strings.Contains(got, "POLLYTOOL_ANTHROPICKEY") {
		t.Fatalf("missing key not noticed: %q", got)
	}
}

func TestSetupFormApplySavesDefaults(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, key := range []string{appconfig.EnvVarModel, appconfig.EnvVarBaseURL, appconfig.EnvVarEffort, appconfig.EnvVarThinking, appconfig.EnvVarModelHost} {
		t.Setenv(key, "")
		os.Unsetenv(key)
	}
	r, mp := newFormREPL(t)
	store := testOpenMemoryStore(t, nil)
	r.state.Session = testAcquireSession(t, store, "form")
	r.closeModal()
	r.OpenSetupForm()
	f := r.model.modal.modelForm
	f.model.SetText("gpt-5.4")
	f.key.SetText("sk-saved")
	f.keyChanged = true
	f.endpoint.SetText(" http://localhost:8080/v1 ")
	f.thinking = "high"
	formKey(r, "<Enter>")
	if r.model.modal != nil {
		t.Fatalf("Apply left the form open: %q", f.err)
	}
	if mp.APIKeySource("openai") != "session" {
		t.Fatal("key not installed for the process")
	}
	if r.state.Settings.Model != "openai/gpt-5.4" || r.state.Settings.ThinkingEffort != "high" {
		t.Fatalf("session settings: %+v", r.state.Settings)
	}
	md, err := r.state.Session.GetMetadata(context.Background())
	if err != nil || md.Model != "openai/gpt-5.4" || md.ThinkingEffort != "high" {
		t.Fatalf("metadata: %+v %v", md, err)
	}
	if r.config.BaseURL != "http://localhost:8080/v1" || r.config.Launch.Model != "openai/gpt-5.4" || r.config.Launch.ThinkingEffort != "high" || r.state.MetadataBaseURL != "http://localhost:8080/v1" {
		t.Fatalf("process config: %+v", r.config)
	}
	raw, err := os.ReadFile(filepath.Join(home, appconfig.UserConfigDirName, appconfig.UserConfigFileName))
	if err != nil {
		t.Fatal(err)
	}
	want := appconfig.UserConfigHeader + "POLLYTOOL_BASEURL=http://localhost:8080/v1\nPOLLYTOOL_EFFORT=high\nPOLLYTOOL_MODEL=openai/gpt-5.4\nPOLLYTOOL_SANDBOX=" + appconfig.DefaultSandboxPreset + "\n"
	if string(raw) != want {
		t.Fatalf("file:\n%s\nwant:\n%s", raw, want)
	}
	got := strings.Join(transcriptTexts(r.model), "\n")
	if !strings.Contains(got, "defaults saved to "+appconfig.UserConfigDisplayPath) {
		t.Fatalf("setup confirmation lacks the saved file: %s", got)
	}
	// Setup's confirmation is the saved file, not a line per default: the
	// model, the process-only key, and the applied-where summary stay out.
	for _, unwanted := range []string{"model: openai/gpt-5.4", "key override applied", "launch defaults saved"} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("setup confirmation still says %q: %s", unwanted, got)
		}
	}
	if strings.Contains(got, "your environment") {
		t.Fatalf("unexpected shadowing notice: %s", got)
	}
	// Re-running setup with no endpoint drops that line and keeps the key.
	// Off is saved rather than dropped: the built-in default is an effort,
	// so an absent line would bring it back on the next launch.
	r.OpenSetupForm()
	f = r.model.modal.modelForm
	f.endpoint.Clear()
	f.thinking = "off"
	formKey(r, "<Enter>")
	raw, err = os.ReadFile(filepath.Join(home, appconfig.UserConfigDirName, appconfig.UserConfigFileName))
	if err != nil {
		t.Fatal(err)
	}
	want = appconfig.UserConfigHeader + "POLLYTOOL_EFFORT=off\nPOLLYTOOL_MODEL=openai/gpt-5.4\nPOLLYTOOL_SANDBOX=" + appconfig.DefaultSandboxPreset + "\n"
	if string(raw) != want {
		t.Fatalf("file after second setup:\n%s\nwant:\n%s", raw, want)
	}
	if r.config.BaseURL != "" || r.config.Launch.ThinkingEffort != "off" {
		t.Fatalf("cleared values still in the process config: %+v", r.config)
	}
	// A model exported by the shell beats the file; Apply says so.
	t.Setenv("POLLYTOOL_MODEL", "openai/shell")
	r.OpenSetupForm()
	f = r.model.modal.modelForm
	formKey(r, "<Enter>")
	if got := strings.Join(transcriptTexts(r.model), "\n"); !strings.Contains(got, "your environment") || !strings.Contains(got, "POLLYTOOL_MODEL") {
		t.Fatalf("no shadowing notice: %q", got)
	}
}

func TestSetupFormApplySavesThemeAndSandboxDefaults(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, key := range []string{appconfig.EnvVarTheme, appconfig.EnvVarNoSandbox, appconfig.EnvVarSandbox} {
		t.Setenv(key, "")
		os.Unsetenv(key)
	}
	r, _ := newFormREPL(t)
	store := testOpenMemoryStore(t, nil)
	r.state.Session = testAcquireSession(t, store, "form")
	r.closeModal()
	r.OpenSetupForm()
	f := r.model.modal.modelForm
	f.model.SetText("gpt-5.4")
	f.key.SetText("sk-saved")
	f.keyChanged = true
	f.theme = "amber-parrot"
	f.sandbox = false
	formKey(r, "<Enter>")
	if r.model.modal != nil {
		t.Fatalf("Apply left the form open: %q", f.err)
	}
	raw, err := os.ReadFile(filepath.Join(home, appconfig.UserConfigDirName, appconfig.UserConfigFileName))
	if err != nil {
		t.Fatal(err)
	}
	// Sandboxing is opt-in, so none writes no line: it is what polly does
	// untold, and a POLLYTOOL_NOSANDBOX line would only refuse a policy.
	want := appconfig.UserConfigHeader + "POLLYTOOL_EFFORT=high\nPOLLYTOOL_MODEL=openai/gpt-5.4\nPOLLYTOOL_THEME=amber-parrot\n"
	if string(raw) != want {
		t.Fatalf("file:\n%s\nwant:\n%s", raw, want)
	}
	if r.activeThemeName() != "amber-parrot" {
		t.Fatalf("active theme = %q", r.activeThemeName())
	}
	got := strings.Join(transcriptTexts(r.model), "\n")
	for _, want := range []string{"active theme: amber-parrot", "applied to UI now", "saved as default for later launches", "this launch's sandbox is unchanged"} {
		if !strings.Contains(got, want) {
			t.Fatalf("theme/sandbox confirmation lacks %q: %s", want, got)
		}
	}
	// Sandboxing is wired at launch, so the choice can only be a default.
	if !strings.Contains(got, "later launches run without the sandbox") || strings.Contains(got, "later launches sandbox tool calls") {
		t.Fatalf("no sandbox default notice: %q", got)
	}
	if r.config.NoSandbox {
		t.Fatal("the running launch changed posture")
	}
	// With no policy saved there is no line to read, so the reopened field
	// follows this launch, whose posture the save deliberately left alone.
	r.OpenSetupForm()
	f = r.model.modal.modelForm
	if !f.sandbox {
		t.Fatal("the reopened form ignored the launch it is running in")
	}
	// The field shows this launch's policy, not one anybody saved, so an
	// Apply that leaves it alone leaves the file without one.
	formKey(r, "<Enter>")
	if raw, err = os.ReadFile(filepath.Join(home, appconfig.UserConfigDirName, appconfig.UserConfigFileName)); err != nil || strings.Contains(string(raw), appconfig.EnvVarSandbox) {
		t.Fatalf("an untouched field saved this launch's policy: %v\n%s", err, raw)
	}
	// Cycling it away and back is choosing it, and writes its policy;
	// choosing the default theme still records it.
	r.OpenSetupForm()
	f = r.model.modal.modelForm
	r.focusModelForm(f, formFieldSandbox)
	formKey(r, "<Right>")
	formKey(r, "<Right>")
	if !f.sandbox {
		t.Fatal("two presses did not bring the field back")
	}
	f.theme = appconfig.ThemeNameDefault
	formKey(r, "<Enter>")
	raw, err = os.ReadFile(filepath.Join(home, appconfig.UserConfigDirName, appconfig.UserConfigFileName))
	if err != nil {
		t.Fatal(err)
	}
	want = appconfig.UserConfigHeader + "POLLYTOOL_EFFORT=high\nPOLLYTOOL_MODEL=openai/gpt-5.4\nPOLLYTOOL_SANDBOX=" + appconfig.DefaultSandboxPreset + "\nPOLLYTOOL_THEME=default\n"
	if string(raw) != want {
		t.Fatalf("file after second setup:\n%s\nwant:\n%s", raw, want)
	}
	// A saved policy leads the field whatever this launch is running, so a
	// later Apply cannot silently erase it.
	r.config.NoSandbox = true
	r.OpenSetupForm()
	f = r.model.modal.modelForm
	if !f.sandbox || f.sandboxPreset != appconfig.DefaultSandboxPreset {
		t.Fatalf("the reopened form did not start from the saved policy: on %v preset %q", f.sandbox, f.sandboxPreset)
	}
}

// Once polly is configured, Apply saves what the user changed. What the form
// only inherited from this launch, a one-off --baseurl or --model, applies to
// the session and stays out of the file.
func TestSetupFormLeavesInheritedFieldsOutOfTheFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, key := range []string{appconfig.EnvVarModel, appconfig.EnvVarBaseURL, appconfig.EnvVarEffort, appconfig.EnvVarThinking, appconfig.EnvVarModelHost, appconfig.EnvVarSandbox, appconfig.EnvVarNoSandbox} {
		t.Setenv(key, "")
		os.Unsetenv(key)
	}
	path := filepath.Join(home, appconfig.UserConfigDirName, appconfig.UserConfigFileName)
	if err := appconfig.WriteUserConfig(path, map[string]string{appconfig.EnvVarModel: "openai/saved", appconfig.EnvVarEffort: "low"}); err != nil {
		t.Fatal(err)
	}
	r, _ := newFormREPL(t)
	r.closeModal()
	// This launch was started with an endpoint and a model of its own.
	r.config.BaseURL = "http://localhost:8080/v1"
	r.config.NoSandbox = true
	r.OpenSetupForm()
	f := r.model.modal.modelForm
	f.thinking = "off"
	formKey(r, "<Enter>")
	if r.model.modal != nil {
		t.Fatalf("Apply left the form open: %q", f.err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := appconfig.UserConfigHeader + "POLLYTOOL_EFFORT=off\nPOLLYTOOL_MODEL=openai/saved\n"
	if string(raw) != want {
		t.Fatalf("file:\n%s\nwant:\n%s", raw, want)
	}
	// The session keeps what the form showed.
	if r.config.BaseURL != "http://localhost:8080/v1" || r.state.Settings.Model != "openai/current" || r.state.Settings.ThinkingEffort != "off" {
		t.Fatalf("session after Apply: endpoint %q settings %+v", r.config.BaseURL, r.state.Settings)
	}
}

// Polly refuses to start with a sandbox policy and no sandbox, so the form
// refuses to save that pair rather than leaving the next launch unable to run.
// Only an exported variable can hold the other half; a saved line is written
// over by the same Apply.
func TestSetupFormRefusesAPolicyUnderExportedNoSandbox(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(appconfig.EnvVarNoSandbox, "true")
	r, _ := newFormREPL(t)
	r.closeModal()
	r.OpenSetupForm()
	f := r.model.modal.modelForm
	f.model.SetText("gpt-5.4")
	f.sandbox = true
	formKey(r, "<Enter>")
	if r.model.modal == nil || !strings.Contains(f.err, appconfig.EnvVarNoSandbox) {
		t.Fatalf("Apply saved a launch that cannot start: %q", f.err)
	}
	if _, err := os.Stat(filepath.Join(home, appconfig.UserConfigDirName, appconfig.UserConfigFileName)); !os.IsNotExist(err) {
		t.Fatalf("refused save still wrote the file: %v", err)
	}
	// The same draft with no sandbox is savable.
	f.sandbox = false
	formKey(r, "<Enter>")
	if r.model.modal != nil {
		t.Fatalf("Apply left the form open: %q", f.err)
	}
}

// The model can change under a field the user never touched, so Apply checks
// the effort against the model it is about to save it for.
func TestSetupFormChecksAnUntouchedEffortAgainstTheDraftedModel(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	r, _ := newFormREPL(t)
	r.state.Settings.ThinkingEffort = "max"
	r.closeModal()
	r.OpenSetupForm()
	f := r.model.modal.modelForm
	f.provider = "openrouter"
	f.hasKey = true
	f.model.SetText("org/model")
	if f.thinking != "max" {
		t.Fatalf("the form did not inherit the saved effort: %q", f.thinking)
	}
	formKey(r, "<Enter>")
	if r.model.modal == nil || !strings.Contains(f.err, "max") {
		t.Fatalf("an effort the gateway rejects was saved: %q", f.err)
	}
	// An effort the gateway does accept saves.
	f.thinking = "high"
	formKey(r, "<Enter>")
	if r.model.modal != nil {
		t.Fatalf("Apply left the form open: %q", f.err)
	}
}

// A theme name that no longer loads must not leave the screen on a preview
// the session never chose.
func TestSetupFormThemeThatCannotLoad(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	r, _ := newFormREPL(t)
	r.closeModal()
	r.OpenSetupForm()
	f := r.model.modal.modelForm
	f.theme, f.initialTheme = appconfig.ThemeNameDefault, appconfig.ThemeNameDefault
	f.themeNames = []string{appconfig.ThemeNameDefault, "not-a-theme"}
	r.cycleFormTheme(f, 1)
	if f.theme != "not-a-theme" || f.err == "" {
		t.Fatalf("a preview that cannot load said nothing: theme %q err %q", f.theme, f.err)
	}
	r.saveSetupTheme(f)
	if f.theme != appconfig.ThemeNameDefault {
		t.Fatalf("the session kept a theme it could not load: %q", f.theme)
	}
	if got := strings.Join(transcriptTexts(r.model), "\n"); strings.Contains(got, "active theme: not-a-theme") {
		t.Fatalf("a failed theme was announced as active: %q", got)
	}
}

// Apply always writes the effort line, and a saved line outranks an exported
// former spelling, so that variable shadows nothing and the notice leaves it
// out. The stale line it may have left in the file goes too.
func TestSetupFormOutranksTheFormerEffortSpelling(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(appconfig.EnvVarThinking, "high")
	path := filepath.Join(home, appconfig.UserConfigDirName, appconfig.UserConfigFileName)
	if err := appconfig.WriteUserConfig(path, map[string]string{appconfig.EnvVarThinking: "low"}); err != nil {
		t.Fatal(err)
	}
	r, _ := newFormREPL(t)
	r.closeModal()
	r.OpenSetupForm()
	f := r.model.modal.modelForm
	f.model.SetText("gpt-5.4")
	f.thinking = "off"
	formKey(r, "<Enter>")
	got := strings.Join(transcriptTexts(r.model), "\n")
	if !strings.Contains(got, "defaults saved") {
		t.Fatalf("the save left no notice to check: %q", got)
	}
	if strings.Contains(got, appconfig.EnvVarThinking) {
		t.Fatalf("outranked former spelling reported as shadowing: %q", got)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), appconfig.EnvVarEffort+"=off") || strings.Contains(string(raw), appconfig.EnvVarThinking) {
		t.Fatalf("saved file:\n%s", raw)
	}
}

func TestSetupAndCompatibilityCommandsOpenSetupForm(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	r, _ := newFormREPL(t)
	for _, tc := range []struct {
		cmd   string
		focus int
	}{
		{"/setup", formFieldProvider},
		{"/model", formFieldProvider},
		{"/keys", formFieldKey},
	} {
		r.closeModal()
		if handled, quit := r.runCommand(tc.cmd); !handled || quit || r.model.modal == nil || r.model.modal.title != "Setup" || r.model.modal.modelForm.focus != tc.focus {
			t.Fatalf("%s: modal=%#v", tc.cmd, r.model.modal)
		}
	}
}

func TestSetupFormRefusesProviderWithoutKey(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	r, mp := newFormREPL(t)
	r.closeModal()
	r.OpenSetupForm()
	f := r.model.modal.modelForm
	// openai has an environment key; anthropic has none, so Apply must ask
	// for one rather than save an unusable default.
	f.provider = "anthropic"
	f.hasKey = false
	f.model.SetText("claude-sonnet-4-6")
	formKey(r, "<Enter>")
	if r.model.modal == nil || !strings.Contains(f.err, "key") || f.focus != formFieldKey {
		t.Fatalf("Apply without a key: modal=%v err=%q focus=%d", r.model.modal != nil, f.err, f.focus)
	}
	f.key.SetText("sk-new")
	f.keyChanged = true
	formKey(r, "<Enter>")
	if r.model.modal != nil || mp.APIKeySource("anthropic") != "session" {
		t.Fatalf("Apply with a key: modal=%v err=%q", r.model.modal != nil, f.err)
	}
	// The confirmation is the saved file; the process-only scope of the key
	// is said on the form's Key row, not again in the transcript.
	if got := strings.Join(transcriptTexts(r.model), "\n"); !strings.Contains(got, "defaults saved to "+appconfig.UserConfigDisplayPath) || strings.Contains(got, "key override applied") {
		t.Fatalf("setup confirmation: %q", got)
	}
}

func screenRow(screen interface {
	Get(x, y int) (string, tcell.Style, int)
	Size() (int, int)
}, y int) string {
	width, _ := screen.Size()
	var b strings.Builder
	for x := 0; x < width; {
		cell, _, w := screen.Get(x, y)
		b.WriteString(cell)
		x += max(1, w)
	}
	return strings.TrimRight(b.String(), " ")
}

// The form takes the composer's rows under the rule, the status bar stays
// below it, and the transcript shrinks to the rows left above.
func TestModelFormDocksInTheComposersPlace(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	withDisplayTTY(t)
	r, screen := affordanceTestREPL(t)
	r.state = &engine.ConversationState{Settings: appconfig.Settings{Model: "openai/current"}}
	r.model.status.modelName = r.state.Settings.Model
	r.model.ed.SetText("draft")
	closed := r.frameLayoutFor(100, 32)
	r.OpenSetupForm()
	f := r.model.modal.modelForm
	l := r.frameLayoutFor(100, 32)
	rows := strings.Count(f.text(dockedFormMaxRows(32, l.statusRows), 100), "\n") + 1
	if l.inputRows != rows || l.transcriptHeight != closed.transcriptHeight-(rows-closed.inputRows) {
		t.Fatalf("layout with the form: %+v (form %d rows, closed %+v)", l, rows, closed)
	}
	r.render()
	if got := screenRow(screen, l.composerRow(0)); !strings.HasPrefix(got, " Setup") || strings.Contains(got, "launch defaults") || strings.Contains(got, "↑↓ move") || strings.Contains(got, "←→ change") {
		t.Fatalf("the form's first row is not under the rule: %q", got)
	}
	if got := screenRow(screen, l.composerRow(0)-1); !strings.Contains(got, "─") {
		t.Fatalf("the rule above the form is gone: %q", got)
	}
	if got := screenRow(screen, 31); !strings.Contains(got, "current") {
		t.Fatalf("the status bar is gone: %q", got)
	}
	if f.modal.bounds != image.Rect(0, l.composerRow(0), 100, l.composerRow(0)+rows) {
		t.Fatalf("form bounds %v", f.modal.bounds)
	}
	// A click on the transcript above closes the form like Escape.
	r.handleEvent(mouseEvent("<MouseLeft>", image.Pt(10, 2)))
	if r.model.modal != nil || r.model.ed.Text() != "draft" {
		t.Fatal("a click above the form should close it and keep the draft")
	}
}

func TestSetupFormShowsCatalogStatusInModelNote(t *testing.T) {
	r, _ := newFormREPL(t)
	f := r.model.modal.modelForm
	render := func() string { return plainStyledText(f.text(24, 100)) }
	for _, status := range []string{"Loading suggestions…", "catalog unavailable · metadata request failed", "Partial catalog"} {
		f.status = status
		if text := render(); strings.Count(text, status) != 1 {
			t.Fatalf("%q in setup form:\n%s", status, text)
		}
	}
	f.setCatalog(llm.ModelCatalog{Models: []llm.ModelInfo{{ID: "first"}, {ID: "second"}}})
	f.updateSuggestions()
	formKey(r, "<Right>")
	if len(f.suggestions) != 0 {
		t.Fatalf("switching providers retained old suggestions: %v", f.suggestions)
	}
	f.setCatalog(llm.ModelCatalog{Models: []llm.ModelInfo{{ID: "first"}, {ID: "second"}}})
	f.updateSuggestions()
	r.focusModelForm(f, formFieldKey)
	formKey(r, "x")
	if !f.keyChanged || len(f.suggestions) != 0 {
		t.Fatalf("editing key retained old suggestions: %v", f.suggestions)
	}
}
