package sessiontree

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/sessions"
)

func TestBuildNestsAgentsUnderTheirParent(t *testing.T) {
	now := time.Now()
	infos := []*sessions.Metadata{
		{Name: "omega", Parent: "gone", LastUsed: now.Add(-3 * time.Minute)},
		{Name: "epsilon", Parent: "gamma", LastUsed: now.Add(-2 * time.Minute)},
		{Name: "gamma", LastUsed: now},
		{Name: "delta", Parent: "gamma", Description: "count files", LastUsed: now.Add(-time.Minute)},
		{Name: "alpha", LastUsed: now.Add(time.Minute)},
	}
	var got []string
	for _, node := range Build(infos) {
		info := infos[node.Index]
		got = append(got, Name(info, node.Depth)+"/"+strings.Repeat("+", node.Depth)+"/"+strings.Repeat("c", node.Children))
	}
	want := []string{"alpha//", "gamma//cc", "↳ count files/+/", "↳ epsilon/+/", "omega//"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("tree = %q, want %q", got, want)
	}
}

func TestBuildListsParentCyclesFlat(t *testing.T) {
	infos := []*sessions.Metadata{
		{Name: "a", Parent: "b"},
		{Name: "b", Parent: "a"},
	}
	nodes := Build(infos)
	if len(nodes) != 2 {
		t.Fatalf("nodes = %#v, want both sessions listed", nodes)
	}
}

func TestOrderGroupsPutsOpenWorkspacesFirst(t *testing.T) {
	// saved-a, saved-b, open-2 (with two agents), open-1
	nodes := []Node{{Index: 0}, {Index: 1}, {Index: 2, Children: 2}, {Index: 3, Depth: 1}, {Index: 4, Depth: 1}, {Index: 5}}
	open := map[int]int{2: 1, 5: 0}
	got := OrderGroups(nodes,
		func(n Node) (int, bool) { i, ok := open[n.Index]; return i, ok },
		func(n Node) int { return 5 - n.Index },
	)
	var order []int
	for _, n := range got {
		order = append(order, n.Index)
	}
	if want := []int{5, 2, 4, 3, 0, 1}; fmt.Sprint(order) != fmt.Sprint(want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
}
