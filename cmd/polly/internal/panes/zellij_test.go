package panes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// fakeZellij plays a Zellij session: it records the command lines it is
// given, lists panes, and names each pane or tab it is asked to make.
type fakeZellij struct {
	calls [][]string
	panes []ZellijPane
	next  int
	fail  map[string]error
}

func (f *fakeZellij) run(_ context.Context, args ...string) (string, error) {
	f.calls = append(f.calls, args)
	action := args[1]
	if err := f.fail[action]; err != nil {
		return "", err
	}
	switch action {
	case "list-panes":
		out, _ := json.Marshal(f.panes)
		return string(out), nil
	case "new-pane":
		f.next++
		return fmt.Sprintf("terminal_%d", f.next), nil
	case "new-tab":
		// A tab of its own, numbered after the pane it opens with.
		f.next++
		f.panes = append(f.panes, ZellijPane{ID: f.next, TabID: 100 + f.next, TabName: "new"})
		return fmt.Sprint(100 + f.next), nil
	}
	return "", nil
}

// ran reports the recorded command lines for one action, without "action".
func (f *fakeZellij) ran(action string) [][]string {
	var lines [][]string
	for _, call := range f.calls {
		if call[1] == action {
			lines = append(lines, call[1:])
		}
	}
	return lines
}

func testZellij() (*Zellij, *fakeZellij) {
	fake := &fakeZellij{next: 10, fail: map[string]error{}, panes: []ZellijPane{
		{ID: 0, Plugin: true, Columns: 200, Rows: 1},
		{ID: 3, X: 100, Y: 1, Columns: 100, Rows: 50, TabID: 2, TabName: "Tab #1"},
	}}
	host := NewZellij("3", "work")
	host.Run = fake.run
	return host, fake
}

func TestZellijFloatsAPinnedPaneOverPollysOwn(t *testing.T) {
	host, fake := testZellij()
	fake.panes = append(fake.panes, ZellijPane{ID: 11, Floating: true, X: 150, Y: 6, Columns: 50, Rows: 10, TabID: 2})
	argv := []string{"/bin/polly", "pane", "sock", "token"}
	id, err := host.Float(context.Background(), argv, "polly todo", [4]float64{0.5, 0.1, 0.5, 0.2}, false)
	if err != nil || id != "terminal_11" {
		t.Fatalf("Float = %q, %v", id, err)
	}
	// Over polly's own pane, in the tab's cells, pinned and without the keys.
	want := append([]string{"new-pane", "--close-on-exit", "--no-focus", "--floating", "--pinned", "true", "--name=polly todo", "--x", "150", "--y", "6", "--width", "50", "--height", "10", "--"}, argv...)
	if got := fake.ran("new-pane"); len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Fatalf("zellij was asked for %v\nwant %v", got, want)
	}
	// With focus=true, --no-focus is omitted while staying floating and pinned.
	fake.panes = append(fake.panes, ZellijPane{ID: 12, Floating: true, X: 110, Y: 11, Columns: 80, Rows: 20, TabID: 2})
	id, err = host.Float(context.Background(), argv, "polly setup", [4]float64{0.1, 0.2, 0.8, 0.4}, true)
	if err != nil || id != "terminal_12" {
		t.Fatalf("Float(focus=true) = %q, %v", id, err)
	}
	wantFocused := append([]string{"new-pane", "--close-on-exit", "--floating", "--pinned", "true", "--name=polly setup", "--x", "110", "--y", "11", "--width", "80", "--height", "20", "--"}, argv...)
	if got := fake.ran("new-pane"); len(got) != 2 || !reflect.DeepEqual(got[1], wantFocused) {
		t.Fatalf("zellij focused float = %v\nwant %v", got[1], wantFocused)
	}
	if host.Anchor != "terminal_3" || host.Block() != "zellij:work:terminal_3" {
		t.Fatalf("polly names its pane %q, and %q to others", host.Anchor, host.Block())
	}

	// A Zellij that cannot list its panes cannot be asked for anything.
	fake.fail["list-panes"] = errors.New("unrecognized subcommand 'list-panes'")
	if _, _, err := host.Home(context.Background()); err == nil {
		t.Fatal("a Zellij without a list of panes was taken for one polly can use")
	}
}

func TestZellijMovesOnlyThePanesPollyPlaced(t *testing.T) {
	host, fake := testZellij()
	ctx := context.Background()
	fake.panes = append(fake.panes, ZellijPane{ID: 11, Floating: true, X: 150, Y: 6, Columns: 50, Rows: 10, TabID: 2})
	float := &fake.panes[2]
	id, _ := host.Float(ctx, []string{"/bin/polly"}, "polly todo", [4]float64{0.5, 0.1, 0.5, 0.2}, false)
	move := []Move{{ID: id, To: [4]float64{0, 0.5, 0.5, 0.2}}}
	moves := func() int { return len(fake.ran("change-floating-pane-coordinates")) }

	// Where polly left it, the pane moves and takes its new size.
	if moved, err := host.Arrange(ctx, move); err != nil || !moved[0] || moves() != 1 {
		t.Fatalf("Arrange = %+v, %v after %d moves", moved, err, moves())
	}
	want := []string{"change-floating-pane-coordinates", "--pane-id", "terminal_11", "--x", "100", "--y", "26", "--width", "50", "--height", "10"}
	if got := fake.ran("change-floating-pane-coordinates")[0]; !reflect.DeepEqual(got, want) {
		t.Fatalf("the pane was moved with %v\nwant %v", got, want)
	}

	// The user moved it: it is theirs, and stays.
	float.X, float.Y = 20, 20
	if moved, _ := host.Arrange(ctx, move); moved[0] || moves() != 1 {
		t.Fatalf("a pane the user moved was moved back: %+v", moved)
	}

	// Polly's own pane changed: the tab was laid out again, and the pane is
	// still polly's to place.
	fake.panes[1].Columns = 80
	if moved, _ := host.Arrange(ctx, move); !moved[0] || moves() != 2 {
		t.Fatalf("a pane moved by a new layout was left there: %+v", moved)
	}

	// Embedded in the tab's layout, it is the user's again.
	float.Floating = false
	if moved, _ := host.Arrange(ctx, move); moved[0] || moves() != 2 {
		t.Fatalf("an embedded pane was moved: %+v", moved)
	}
	if docked, _ := host.Docked(ctx, []string{"terminal_11", "terminal_3", "terminal_99"}); !reflect.DeepEqual(docked, []DockState{DockDocked, DockDocked, DockUnknown}) {
		t.Fatalf("Docked = %v", docked)
	}
}

func TestZellijDocksPanesAndOpensTabs(t *testing.T) {
	host, fake := testZellij()
	ctx := context.Background()
	argv := []string{"/bin/polly", "pane", "sock", "token"}
	if id, err := host.Dock(ctx, argv, "polly view", "", 0.4); err != nil || id != "terminal_11" {
		t.Fatalf("Dock = %q, %v", id, err)
	}
	want := append([]string{"new-pane", "--close-on-exit", "--no-focus", "--direction", "right", "--name=polly view", "--"}, argv...)
	if got := fake.ran("new-pane"); !reflect.DeepEqual(got[0], want) {
		t.Fatalf("zellij split with %v\nwant %v", got[0], want)
	}

	// Another session is a tab, in front, that closes with its polly.
	if id, err := host.Open(ctx, argv, PlaceTab, "notes"); err != nil || id != "terminal_12" {
		t.Fatalf("Open = %q, %v", id, err)
	}
	if got := fake.ran("new-tab"); len(got) != 1 || !reflect.DeepEqual(got[0], append([]string{"new-tab", "--name=notes", "--close-on-exit", "--"}, argv...)) {
		t.Fatalf("zellij opened a tab with %v", got)
	}

	// The wall is one tab, with a pane added per agent.
	ids, err := host.Tile(ctx, "polly agents", [][]string{argv, argv, argv})
	if err != nil || len(ids) != 3 || ids[1] != "terminal_14" || ids[2] != "terminal_15" {
		t.Fatalf("Tile = %v, %v", ids, err)
	}
	if added := fake.ran("new-pane"); !reflect.DeepEqual(added[len(added)-1][:5], []string{"new-pane", "--close-on-exit", "--no-focus", "--tab-id", "113"}) {
		t.Fatalf("the wall's panes were added with %v", added[len(added)-1])
	}
}

func TestZellijFocusesPanesOfItsOwnSessionOnly(t *testing.T) {
	host, fake := testZellij()
	ctx := context.Background()
	if err := host.Focus(ctx, "zellij:work:terminal_3"); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fake.ran("go-to-tab-by-id"), [][]string{{"go-to-tab-by-id", "2"}}) || !reflect.DeepEqual(fake.ran("focus-pane-id"), [][]string{{"focus-pane-id", "terminal_3"}}) {
		t.Fatalf("zellij was told %v", fake.calls)
	}
	for _, other := range []string{"zellij:play:terminal_3", "tmux:/tmp/default:%3", "block:01a2", "terminal_99"} {
		if err := host.Focus(ctx, other); err == nil {
			t.Fatalf("Focus of %q did not fail", other)
		}
	}
	if len(fake.ran("focus-pane-id")) != 1 {
		t.Fatalf("zellij was asked to focus a pane that is not its own: %v", fake.calls)
	}
}

func TestZellijNamesOnlyATabNobodyNamed(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		about, name, was, now string
		want                  []string
	}{
		{"Zellij's own name gives way", "Tab #4", "", "notes", []string{"rename-tab", "--tab-id", "2", "--", "notes"}},
		{"hyphen-prefixed title is escaped", "Tab #4", "", "--bad-flag", []string{"rename-tab", "--tab-id", "2", "--", "--bad-flag"}},
		{"polly's last name gives way", "notes", "notes", "plans", []string{"rename-tab", "--tab-id", "2", "--", "plans"}},
		{"polly's placeholder gives way", "polly", "", "notes", []string{"rename-tab", "--tab-id", "2", "--", "notes"}},
		{"the user's name stays", "mine", "notes", "plans", nil},
		{"the same name is not set twice", "notes", "notes", "notes", nil},
		{"polly's name is given back", "notes", "notes", "", []string{"undo-rename-tab", "--tab-id", "2"}},
		{"a name it never gave is not given back", "mine", "notes", "", nil},
	} {
		host, fake := testZellij()
		fake.panes[1].TabName = tc.name
		if err := host.Title(ctx, tc.was, tc.now); err != nil {
			t.Fatalf("%s: %v", tc.about, err)
		}
		var got []string
		if calls := append(fake.ran("rename-tab"), fake.ran("undo-rename-tab")...); len(calls) > 0 {
			got = calls[0]
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%s: zellij was told %v, want %v", tc.about, strings.Join(got, " "), tc.want)
		}
	}
}

func TestZellijArrangeAndDockedPreserveUnrelatedPlacedPanes(t *testing.T) {
	host, _ := testZellij()
	ctx := context.Background()
	// Simulate a pane placed concurrently by Float() that is not in this
	// Arrange/Docked snapshot yet.
	host.mu.Lock()
	host.placed["terminal_99"] = zellijPlaced{at: [4]float64{10, 10, 40, 10}, home: [4]float64{100, 1, 100, 50}}
	host.mu.Unlock()

	if _, err := host.Arrange(ctx, []Move{{ID: "terminal_11", To: [4]float64{0, 0, 0.5, 0.5}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := host.Docked(ctx, []string{"terminal_11"}); err != nil {
		t.Fatal(err)
	}
	host.mu.Lock()
	_, kept := host.placed["terminal_99"]
	host.mu.Unlock()
	if !kept {
		t.Fatal("Arrange/Docked wiped an unrelated concurrently placed pane")
	}
}

func TestProbeFallsThroughStaleZellijEnvToRex(t *testing.T) {
	// Ensure `zellij` is unavailable so host.Home fails as with a stale env.
	t.Setenv("PATH", t.TempDir())

	opener, block, floatless := Probe(context.Background(), "", "", "3", "stale-session", "block:rex-1")
	if opener == nil {
		t.Fatal("Probe returned nil instead of falling through to Rex")
	}
	if rexHost, ok := opener.(*Rex); ok {
		t.Cleanup(func() { _ = rexHost.CloseHost() })
	} else {
		t.Fatalf("Probe returned %T, want *Rex", opener)
	}
	if block != "block:rex-1" || floatless || opener.Words().Name != "Rex" {
		t.Fatalf("Probe = (%q, %q, floatless=%v), want Rex at block:rex-1", opener.Words().Name, block, floatless)
	}

	// Without a Rex anchor, stale Zellij env falls back cleanly to nil.
	opener, block, floatless = Probe(context.Background(), "", "", "3", "stale-session", "")
	if opener != nil || block != "" || floatless {
		t.Fatalf("Probe without Rex = (%v, %q, %v), want nil", opener, block, floatless)
	}
}
