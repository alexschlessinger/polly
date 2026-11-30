package panes

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/alexschlessinger/pollytool/rex"
)

// RexAskAction is the action Rex's configuration file has to define for
// polly's questions to show in the command palette, and RexAskTitle what Rex
// lists it as. Rex asks its apps a question only for such an action, so
// docs/CLI.md gives the user the few lines to add; without them polly asks
// in its own screen.
const (
	RexAskAction = "polly_ask"
	RexAskTitle  = "Polly: Ask"
)

var rexReasonNoise = regexp.MustCompile(`^stream response "[^"]*" failed: |\s*\(status=\d+\s+code=[a-z0-9_]+\)$`)

// RexBehindError wraps a Rex refusal to bring a tab forward, stripping Rex's
// transport framing so the user sees the app's own reason.
func RexBehindError(err error) error {
	var api *rex.APIError
	if errors.As(err, &api) && api.Message != "" {
		return &BehindError{Reason: rexReasonNoise.ReplaceAllString(api.Message, ""), Cause: err}
	}
	return &BehindError{Cause: err}
}

// RexPlaced remembers where polly placed a floating layer in Rex, alongside
// polly's own pane rect then, so a tab/split resize is not mistaken for a
// user drag.
type RexPlaced struct {
	At, Home rex.Rect
}

// Rex opens panes in Rex, around Anchor: the block polly runs in.
type Rex struct {
	Anchor string
	Client *rex.Client

	mu     sync.Mutex
	placed map[string]RexPlaced
}

// NewRex constructs a Rex pane host anchored at anchor. It talks directly to
// the local Rex control API without requiring the rex CLI binary on PATH.
func NewRex(anchor string) *Rex {
	client := rex.NewClient(
		rex.WithClientInfo(rex.ClientInfo{Kind: "cli", Name: "polly"}),
		rex.WithCLIFallback(false),
	)
	return &Rex{Anchor: anchor, Client: client, placed: map[string]RexPlaced{}}
}

// Close closes the underlying Rex control connection cleanly.
func (h *Rex) CloseHost() error {
	if h == nil || h.Client == nil {
		return nil
	}
	return h.Client.Close()
}

// PutPlaced records where polly placed floating layer id.
func (h *Rex) PutPlaced(id string, p RexPlaced) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.placed == nil {
		h.placed = map[string]RexPlaced{}
	}
	h.placed[id] = p
}

// GetPlaced reports the recorded placement of floating layer id.
func (h *Rex) GetPlaced(id string) (RexPlaced, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p, ok := h.placed[id]
	return p, ok
}

// ForgetPlaced removes any recorded placement for id.
func (h *Rex) ForgetPlaced(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.placed, id)
}

func (h *Rex) cli() *rex.Client {
	if h.Client != nil {
		return h.Client
	}
	return rex.NewClient()
}

func (h *Rex) Words() Words { return Words{Name: "Rex", Tab: "tab"} }

func (h *Rex) Open(ctx context.Context, argv []string, place Place, label string) (string, error) {
	c := h.cli()
	terminal := &rex.TerminalOptions{Shell: "none", Command: argv}
	switch place {
	case PlaceTab:
		// A block ID also names the session that holds it.
		res, err := c.NewWindow(ctx, rex.NewWindowRequest{SessionID: h.Anchor, WindowLabel: label, Layout: rex.ShellLayout(label, terminal)})
		if err != nil {
			return "", err
		}
		if len(res.BlockIDs) == 0 {
			return "", errors.New("rex created no block")
		}
		return res.BlockIDs[0], h.show(ctx, c, res.BlockIDs[0])
	case PlaceIfTerminal:
		return h.openIfTerminal(ctx, c, terminal, label)
	}
	return "", fmt.Errorf("rex opens nothing at place %d", place)
}

// openIfTerminal starts the command in a block that is in no window, and
// watches what it does to its terminal. A program that takes the screen or
// reads keys as they are typed is a terminal program, and its block is placed
// beside polly with the keys. One that does neither within ProbeTime has a
// window of its own, and its block stays out of sight until it exits. No
// list of editors is consulted: the program shows what it is.
//
// A command that fails is not told from one that finished: Rex reports
// status 0 for both here.
func (h *Rex) openIfTerminal(ctx context.Context, c *rex.Client, terminal *rex.TerminalOptions, label string) (string, error) {
	// Rex keeps a terminal whose program exits within a quarter second, for
	// its error to be read. Nobody can read one that is in no window, so
	// this one always closes with its program.
	never := uint32(0)
	terminal.Exit = &rex.TerminalExitOptions{QuickExitThresholdMS: &never}
	block, err := c.NewBlock(ctx, rex.NewBlockRequest{SessionID: h.Anchor, Label: label, Options: terminal})
	if err != nil {
		return "", err
	}
	id := block.BlockID
	for deadline := time.Now().Add(ProbeTime); time.Now().Before(deadline); {
		select {
		case <-ctx.Done():
			return "", nil
		case <-time.After(ProbeEvery):
		}
		process, err := c.Process(ctx, h.Anchor, id)
		if err != nil {
			// The block closed with its program: it came and went.
			return "", nil
		}
		if process.LastExit != nil {
			return "", nil
		}
		var input struct {
			Canonical *bool `json:"canonical"`
		}
		_ = c.CallBlock(ctx, h.Anchor, id, rex.CreatorTerminal, "input_mode", nil, &input)
		modes, _ := c.Modes(ctx, h.Anchor, id)
		if modes != nil && modes.Screen == "alternate" || input.Canonical != nil && !*input.Canonical {
			if _, err := c.MoveBlock(ctx, rex.MoveBlockRequest{SessionID: h.Anchor, BlockID: id, AnchorBlockID: h.Anchor, Direction: rex.DirectionHorizontal, Side: rex.SideAfter}); err != nil {
				_, _ = c.CloseBlock(ctx, h.Anchor, id)
				return "", err
			}
			_, _ = c.FocusBlock(ctx, h.Anchor, id)
			return id, nil
		}
	}
	return "", nil
}

func (h *Rex) Close(ctx context.Context, id string) error {
	h.ForgetPlaced(id)
	_, err := h.cli().CloseBlock(ctx, id, id)
	return err
}

func (h *Rex) Focus(ctx context.Context, id string) error {
	// A block ID also names the session that holds it, so this reaches a
	// polly in another Rex session too.
	c := h.cli()
	if _, err := c.FocusBlock(ctx, id, id); err != nil {
		return err
	}
	return h.show(ctx, c, id)
}

// show has the Rex app the user is looking at show the tab that holds block.
// The app's tab selection is its own: a window made the session's active
// one, which is all new_window and focus_block do, changes nothing on
// screen. So the app that owns polly's terminal, the one displaying it, is
// asked to select the tab itself. It agrees only with Remote Control turned
// on in its settings; its refusal comes back as a *BehindError.
func (h *Rex) show(ctx context.Context, c *rex.Client, block string) error {
	if block == h.Anchor {
		// Polly's own block, focused from its own tab, as when a dialog
		// over it closes: FocusBlock already moved focus here. Coming back
		// from another tab is Front's.
		return nil
	}
	return h.selectTab(ctx, c, block, false)
}

// Front brings polly's own terminal forward from another tab, such as the
// wall's: it moves the keys there as Focus does, and has the app select
// polly's tab, which Focus leaves alone for polly's own block.
func (h *Rex) Front(ctx context.Context) error {
	c := h.cli()
	if _, err := c.FocusBlock(ctx, h.Anchor, h.Anchor); err != nil {
		return err
	}
	return h.selectTab(ctx, c, h.Anchor, true)
}

// selectTab asks the app showing polly to select the tab that holds block.
// Unless elsewhere says the user is known to be on another tab, a block in
// polly's own tab needs no selecting.
func (h *Rex) selectTab(ctx context.Context, c *rex.Client, block string, elsewhere bool) error {
	app := h.app(ctx, c)
	if app == "" {
		return nil // Nobody is looking: there is no front to bring it to.
	}
	view, err := c.InspectSession(ctx, block)
	if err != nil {
		return RexBehindError(err)
	}
	for _, window := range view.Windows {
		if !windowHolds(window, block) {
			continue
		}
		if !elsewhere && windowHolds(window, h.Anchor) {
			return nil // Same tab as polly: FocusBlock already moved focus here.
		}
		if err := c.SelectWindow(ctx, app, view.SessionID, window.WindowID); err != nil {
			return RexBehindError(err)
		}
		return nil
	}
	return nil
}

// app finds the Rex app showing polly: the one that owns polly's terminal,
// which an app takes when it displays one. "" when no app does, as in a
// session nobody has open: another app's screen is not polly's to change.
func (h *Rex) app(ctx context.Context, c *rex.Client) string {
	size, err := c.Size(ctx, h.Anchor, h.Anchor)
	if err != nil || size.Owner == "" {
		return ""
	}
	apps, _ := c.ListClients(ctx, "", "app")
	for _, app := range apps {
		if app.ClientID == size.Owner {
			return app.ClientID
		}
	}
	return ""
}

// Ask puts the question in the command palette of the connected Rex apps.
func (h *Rex) Ask(ctx context.Context, q Question) (Answer, error) {
	c, wait := h.cli(), cmp.Or(q.Wait, AskTime)
	answer := Answer{Given: true}
	var err error
	if q.Text {
		answer.Text, err = c.Input(ctx, h.Anchor, RexAskAction, rex.InputRequest{Title: q.Title, Placeholder: q.Hint, Value: q.Value, Confirm: q.Confirm, Timeout: wait})
	} else {
		items := make([]rex.PickItem, 0, min(len(q.Choices), rex.MaxPickItems))
		for _, choice := range q.Choices[:cap(items)] {
			items = append(items, rex.PickItem{ID: choice.ID, Title: choice.Title, Subtitle: choice.Subtitle, Detail: choice.Detail, Icon: choice.Icon})
		}
		var row rex.PickAnswer
		row, err = c.Pick(ctx, h.Anchor, RexAskAction, rex.PickRequest{Title: q.Title, Placeholder: q.Hint, Items: items, AllowOther: q.Typed, Timeout: wait})
		answer.ID, answer.Text = row.ID, row.Text
	}
	var prompt *rex.PromptError
	switch {
	case err == nil:
		return answer, nil
	case errors.As(err, &prompt) && prompt.Dismissed():
		return Answer{}, nil
	case errors.Is(err, rex.ErrNoAskAction):
		// The action may be added and the configuration reloaded any time, so
		// back off briefly instead of disabling permanently or stalling every
		// command with a redundant IPC round-trip.
		return Answer{}, ErrAskUnconfigured
	case errors.As(err, &prompt) && (prompt.Reason == rex.PromptBusy || prompt.Reason == rex.PromptNoClient):
		// Another question is up or no app is connected right now: retry next time.
		return Answer{}, ErrAskLater
	}
	return Answer{}, err
}

// home finds the tab polly is in, whichever tab is in front, and the part of
// it polly's own pane takes: a floating window's bounds are shares of the
// tab, and polly's windows belong over polly.
func (h *Rex) home(ctx context.Context, c *rex.Client) (rex.WindowView, rex.Rect, error) {
	view, err := c.InspectSession(ctx, h.Anchor)
	if err != nil {
		return rex.WindowView{}, rex.Rect{}, err
	}
	for _, window := range view.Windows {
		if !windowHolds(window, h.Anchor) {
			continue
		}
		for _, layer := range window.Layers {
			if rect, ok := blockRect(layer.Layout, h.Anchor); ok && layer.Kind != "floating" {
				return window, rect, nil
			}
		}
		// Polly itself floats, or is zoomed: the whole tab will do.
		return window, rex.Rect{0, 0, 1, 1}, nil
	}
	return rex.WindowView{}, rex.Rect{}, errors.New("rex has no tab holding polly")
}

// blockRect finds a terminal's place in a layout.
func blockRect(node *rex.LayoutNodeView, block string) (rex.Rect, bool) {
	if node == nil {
		return rex.Rect{}, false
	}
	if node.Split == nil {
		return node.Rect, node.BlockID == block
	}
	if rect, ok := blockRect(node.Split.Before, block); ok {
		return rect, true
	}
	return blockRect(node.Split.After, block)
}

// relayTerminal builds TerminalOptions for a pane running `polly pane`. Rex
// keeps a terminal whose program exits within its quick-exit threshold
// (250ms by default) open with an "Exited" badge so errors can be read; a
// rapidly toggled panel exits cleanly inside that window and would otherwise
// stay stuck on screen. Always close immediately when the proxy exits.
func relayTerminal(argv []string) *rex.TerminalOptions {
	always := true
	never := uint32(0)
	return &rex.TerminalOptions{
		Shell:   "none",
		Command: argv,
		Exit: &rex.TerminalExitOptions{
			OnCompletion:         &always,
			QuickExitThresholdMS: &never,
		},
	}
}

func (h *Rex) Float(ctx context.Context, argv []string, label string, spot [4]float64, focus bool) (string, error) {
	c := h.cli()
	window, rect, err := h.home(ctx, c)
	if err != nil {
		return "", err
	}
	at := Over(rect, spot)
	res, err := c.NewLayer(ctx, rex.NewLayerRequest{
		SessionID: h.Anchor,
		WindowID:  window.WindowID,
		Bounds:    at,
		Focus:     focus,
		Layout:    rex.ShellLayout(label, relayTerminal(argv)),
	})
	if err != nil {
		return "", err
	}
	if len(res.BlockIDs) == 0 {
		return "", errors.New("rex created no block")
	}
	id := res.BlockIDs[0]
	h.PutPlaced(id, RexPlaced{At: at, Home: rect})
	return id, nil
}

func (h *Rex) Arrange(ctx context.Context, moves []Move) ([]bool, error) {
	c := h.cli()
	window, rect, err := h.home(ctx, c)
	if err != nil {
		return nil, err
	}
	floating := make(map[string]rex.LayerView)
	for _, layer := range window.Layers {
		// A window polly opened holds one terminal. Docked, it is in the
		// tab's own layer among the others.
		if layer.Kind == "floating" && len(layer.Blocks) == 1 {
			floating[layer.Blocks[0].BlockID] = layer
		}
	}
	moved := make([]bool, len(moves))
	for n, move := range moves {
		layer, ok := floating[move.ID]
		if !ok {
			h.ForgetPlaced(move.ID)
			continue
		}
		if left, known := h.GetPlaced(move.ID); known && !NearSpot(layer.Bounds, left.At) && NearSpot(rect, left.Home) {
			// The user moved or resized this window while polly's own pane
			// stayed put: leave it theirs.
			h.ForgetPlaced(move.ID)
			continue
		}
		at := Over(rect, move.To)
		if _, err := c.ResizeLayer(ctx, h.Anchor, layer.LayerID, at); err == nil {
			h.PutPlaced(move.ID, RexPlaced{At: at, Home: rect})
			moved[n] = true
		}
	}
	return moved, nil
}

func (h *Rex) Dock(ctx context.Context, argv []string, label, under string, share float64) (string, error) {
	c := h.cli()
	req := rex.NewSplitRequest{
		SessionID: h.Anchor,
		AnchorID:  h.Anchor,
		Direction: rex.DirectionHorizontal,
		Side:      rex.SideAfter,
		Ratio:     1 - share,
		Layout:    rex.ShellLayout(label, relayTerminal(argv)),
	}
	if under != "" {
		req.AnchorID, req.Direction, req.Ratio = under, rex.DirectionVertical, 0
	}
	res, err := c.NewSplit(ctx, req)
	if err != nil {
		return "", err
	}
	if len(res.BlockIDs) == 0 {
		return "", errors.New("rex created no block")
	}
	if under == "" {
		// Rex 0.1.0-preview.23 creates every split at one half whatever ratio
		// it is given; the border moves once the split exists.
		_, _ = c.ResizePane(ctx, rex.ResizePaneRequest{
			SessionID:     h.Anchor,
			Direction:     rex.DirectionHorizontal,
			BeforeBlockID: h.Anchor,
			AfterBlockID:  res.BlockIDs[0],
			Ratio:         1 - share,
		})
	}
	return res.BlockIDs[0], nil
}

func (h *Rex) Docked(ctx context.Context, ids []string) ([]DockState, error) {
	view, err := h.cli().InspectSession(ctx, h.Anchor)
	if err != nil {
		return nil, err
	}
	states := make([]DockState, len(ids))
	for _, window := range view.Windows {
		for _, layer := range window.Layers {
			for _, block := range layer.Blocks {
				if n := slices.Index(ids, block.BlockID); n >= 0 {
					if layer.Kind == "floating" {
						states[n] = DockFloating
					} else {
						states[n] = DockDocked
					}
				}
			}
		}
	}
	for n, id := range ids {
		if states[n] != DockFloating {
			h.ForgetPlaced(id)
		}
	}
	return states, nil
}

func (h *Rex) Title(ctx context.Context, was, now string) error {
	c := h.cli()
	view, err := c.InspectSession(ctx, h.Anchor)
	if err != nil {
		return err
	}
	for _, window := range view.Windows {
		if !windowHolds(window, h.Anchor) {
			continue
		}
		// Rex names a window it was given no label for after the end of its ID.
		short, unnamed := strings.CutPrefix(window.Label, "Window ")
		unnamed = unnamed && strings.HasSuffix(window.WindowID, short)
		if window.Label == now || now == "" && unnamed {
			return nil
		}
		if window.Label != "" && !unnamed && window.Label != TabLabel && window.Label != was {
			return nil // Someone named this tab; it keeps that name.
		}
		_, err := c.RenameWindow(ctx, h.Anchor, window.WindowID, now)
		return err
	}
	return nil
}

func windowHolds(window rex.WindowView, block string) bool {
	for _, layer := range window.Layers {
		for _, b := range layer.Blocks {
			if b.BlockID == block {
				return true
			}
		}
	}
	return false
}

func (h *Rex) Tile(ctx context.Context, label string, argvs [][]string) ([]string, error) {
	blocks := make([]*rex.Layout, len(argvs))
	for n, argv := range argvs {
		blocks[n] = rex.ShellLayout(label, relayTerminal(argv))
	}
	// Columns of near-equal height, as close to square as the count allows.
	columns := 1
	for columns*columns < len(blocks) {
		columns++
	}
	stacks := make([]*rex.Layout, 0, columns)
	for left := columns; left > 0; left-- {
		n := (len(blocks) + left - 1) / left
		stacks = append(stacks, evenSplit(blocks[:n], rex.VerticalSplit))
		blocks = blocks[n:]
	}
	c := h.cli()
	res, err := c.NewWindow(ctx, rex.NewWindowRequest{SessionID: h.Anchor, WindowLabel: label, Layout: evenSplit(stacks, rex.HorizontalSplit)})
	if err != nil {
		return nil, err
	}
	if len(res.BlockIDs) != len(argvs) {
		return nil, fmt.Errorf("rex created %d blocks for %d panes", len(res.BlockIDs), len(argvs))
	}
	return res.BlockIDs, h.show(ctx, c, res.BlockIDs[0])
}

// evenSplit lays parts out in a row or a stack of equal shares: the first
// takes its share and the rest divide what is left.
func evenSplit(parts []*rex.Layout, split func(float64, *rex.Layout, *rex.Layout) *rex.Layout) *rex.Layout {
	if len(parts) == 1 {
		return parts[0]
	}
	return split(1/float64(len(parts)), parts[0], evenSplit(parts[1:], split))
}

func (h *Rex) Grow(ctx context.Context, beside string, stacked bool, argv []string) (string, error) {
	direction := rex.DirectionHorizontal
	if stacked {
		direction = rex.DirectionVertical
	}
	res, err := h.cli().NewSplit(ctx, rex.NewSplitRequest{
		SessionID: beside,
		AnchorID:  beside,
		Direction: direction,
		Side:      rex.SideAfter,
		Layout:    rex.ShellLayout(TabLabel, relayTerminal(argv)),
	})
	if err != nil {
		return "", err
	}
	if len(res.BlockIDs) == 0 {
		return "", errors.New("rex created no block")
	}
	return res.BlockIDs[0], nil
}
