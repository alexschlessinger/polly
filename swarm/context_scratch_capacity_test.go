package swarm

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/internal/ids"
	"github.com/alexschlessinger/pollytool/internal/scratch"
)

func TestLiveScratchCleanupAfterCapacityReduction(t *testing.T) {
	for _, migrate := range []bool{false, true} {
		t.Run(map[bool]string{false: "same_root", true: "new_root"}[migrate], func(t *testing.T) {
			t.Setenv(scratch.RootEnv, filepath.Join(t.TempDir(), "old-root"))
			r := rebuildRuntime(t, scratchRuntime(t, doneModel(), false), func(c *Config) { c.MaxWorktrees = 2 })
			suspendAutoRelease(t, r)
			ctx := context.Background()
			for _, label := range []string{"first", "second"} {
				if _, err := r.Agent(ctx, "", AgentRequest{Label: label, Task: "inspect", ReadOnly: true, Tools: []string{}}); err != nil {
					t.Fatal(err)
				}
			}
			s, err := r.State(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(s.Contexts) != 2 {
				t.Fatalf("contexts = %d, want two retained contexts", len(s.Contexts))
			}
			var first, second *ExecutionContext
			for _, c := range s.Contexts {
				if !strings.HasPrefix(filepath.Base(c.Scratch), "live-"+c.ID[:8]+"-") {
					t.Fatalf("unexpected live scratch name %s for context %s", c.Scratch, c.ID)
				}
				if first == nil {
					first = c
				} else {
					second = c
				}
			}
			if first == nil || second == nil {
				t.Fatalf("missing expected live contexts: %+v", s.Contexts)
			}
			seedReadOnlyScratchCache(t, second.Scratch)
			config := r.config
			if err := r.Close(); err != nil {
				t.Fatal(err)
			}
			config.MaxWorktrees = 1
			if migrate {
				t.Setenv(scratch.RootEnv, filepath.Join(t.TempDir(), "new-root"))
			}
			recovered, _, err := newRuntime(config)
			if err != nil {
				t.Fatal(err)
			}
			defer recovered.Close()
			suspendAutoRelease(t, recovered)
			if err := recovered.Cleanup(ctx, second.ID); err != nil {
				t.Fatalf("cleanup above reduced capacity: %v", err)
			}
			after, err := recovered.State(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if after.Contexts[second.ID] != nil || after.Contexts[first.ID] == nil {
				t.Fatalf("cleanup removed the wrong context: %+v", after.Contexts)
			}
			for _, path := range []string{second.Scratch, second.Scratch + ".owner"} {
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatalf("released scratch retained %s: %v", path, err)
				}
			}
			for _, path := range []string{first.Scratch, first.Scratch + ".owner"} {
				if _, err := os.Stat(path); err != nil {
					t.Fatalf("sibling scratch removed %s: %v", path, err)
				}
			}
		})
	}
}

func TestLiveScratchCleanupRequiresCanonicalRuntimeSlot(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	for _, tc := range []struct {
		name    string
		slot    string
		foreign bool
		rename  bool
		valid   bool
	}{
		{name: "id_prefix", slot: "live-" + id[:8], valid: true},
		{name: "longer_id_prefix", slot: "live-" + id[:16], valid: true},
		{name: "full_id", slot: "live-" + id, valid: true},
		{name: "sibling_id_prefix", slot: "live-" + ids.New()[:8]},
		{name: "uncanonical_prefix", slot: "live-" + id[:12]},
		{name: "above_capacity", slot: "live-0001", valid: true},
		{name: "five_digits", slot: "live-10000", valid: true},
		{name: "short_index", slot: "live-1"},
		{name: "excess_padding", slot: "live-00001"},
		{name: "signed_index", slot: "live-+001"},
		{name: "negative_index", slot: "live--001"},
		{name: "overflow_index", slot: "live-999999999999999999999999"},
		{name: "extra_suffix", slot: "live-0001-extra"},
		{name: "checkout_slot", slot: "slot-0001"},
		{name: "foreign_runtime", slot: "live-0001", foreign: true},
		{name: "foreign_owner_matching_name", slot: "live-0001", foreign: true, rename: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(scratch.RootEnv, filepath.Join(t.TempDir(), "scratch-root"))
			r := &Runtime{config: Config{Directory: t.TempDir(), MaxWorktrees: 1}}
			dir, err := r.runtimeDirectory()
			if err != nil {
				t.Fatal(err)
			}
			ownerDir := dir
			if tc.foreign {
				ownerDir = canonicalPath(t, t.TempDir())
			}
			owned, err := scratch.Reserve(filepath.Join(ownerDir, tc.slot))
			if err != nil {
				t.Fatal(err)
			}
			if tc.rename {
				// A matching basename alone is insufficient: the protected
				// owner record must still identify this runtime's logical slot.
				forged := scratch.DirFor(filepath.Join(dir, tc.slot))
				if err := os.Rename(owned, forged); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(owned+".owner", forged+".owner"); err != nil {
					t.Fatal(err)
				}
				owned = forged
			}
			marker := filepath.Join(owned, "keep")
			if err := os.WriteFile(marker, []byte("retained"), 0600); err != nil {
				t.Fatal(err)
			}
			err = r.removeContextFiles(context.Background(), &ExecutionContext{ID: id, Scratch: owned}, "")
			if tc.valid {
				if err != nil {
					t.Fatalf("valid canonical slot refused: %v", err)
				}
				if _, err := os.Lstat(owned); !os.IsNotExist(err) {
					t.Fatalf("release kept %s: %v", owned, err)
				}
				// An ID-prefix name is retired: its record keeps the name until
				// the context's own record is gone. A legacy index goes outright.
				_, err := os.Lstat(owned + ".owner")
				if retired := isScratchIDPrefix(strings.TrimPrefix(tc.slot, "live-")); retired != (err == nil) {
					t.Fatalf("ownership record after release: retired=%v, %v", retired, err)
				}
				return
			}
			if err == nil {
				t.Fatal("untrusted live slot accepted")
			}
			if data, err := os.ReadFile(marker); err != nil || string(data) != "retained" {
				t.Fatalf("untrusted scratch changed: %s, %v", data, err)
			}
			if _, err := os.Stat(owned + ".owner"); err != nil {
				t.Fatalf("untrusted ownership record removed: %v", err)
			}
		})
	}
}

// A release searches every private root, so the cap counts them all: live
// scratches kept in a former root still hold capacity after a relocation.
func TestLiveScratchCapCountsFormerRoots(t *testing.T) {
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	t.Setenv(scratch.RootEnv, scratch.RootUnder(temp)) // one of the private roots
	r := &Runtime{config: Config{Directory: t.TempDir(), MaxWorktrees: 1}}
	if _, err := r.liveScratch(t.TempDir(), ids.New()); err != nil {
		t.Fatal(err)
	}
	t.Setenv(scratch.RootEnv, filepath.Join(t.TempDir(), "relocated"))
	if _, err := r.liveScratch(t.TempDir(), ids.New()); err == nil || !strings.Contains(err.Error(), "capacity") {
		t.Fatalf("relocated root ignored the former root's scratch: %v", err)
	}
}

// A context whose shortest ID prefix is held gets a longer one, and only the
// context the name was cut from may release it.
func TestLiveScratchTakesALongerPrefixWhenOneIsHeld(t *testing.T) {
	t.Setenv(scratch.RootEnv, filepath.Join(t.TempDir(), "root"))
	r := &Runtime{config: Config{Directory: t.TempDir()}}
	first := ids.New()
	second := first[:8] + ids.New()[8:]
	if _, err := r.liveScratch(t.TempDir(), first); err != nil {
		t.Fatal(err)
	}
	held, err := r.liveScratch(t.TempDir(), second)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(filepath.Base(held), "live-"+second[:16]+"-") {
		t.Fatalf("second scratch = %s, want the 16-hex prefix of %s", held, second)
	}
	if err := r.removeContextFiles(context.Background(), &ExecutionContext{ID: first, Scratch: held}, ""); err == nil {
		t.Fatal("a sibling released another context's scratch")
	}
	if err := r.removeContextFiles(context.Background(), &ExecutionContext{ID: second, Scratch: held}, ""); err != nil {
		t.Fatal(err)
	}
}

// A released scratch's name stays out of reuse while a record may still name
// it: release retires the directory but keeps its ownership record, so a later
// context sharing the ID prefix takes a longer one, and re-running the old
// record's release cannot reach the newcomer's scratch. Pruning a name no
// record references frees it again.
func TestReleasedScratchNameIsNotReusedWhileReferenced(t *testing.T) {
	t.Setenv(scratch.RootEnv, filepath.Join(t.TempDir(), "root"))
	r := &Runtime{config: Config{Directory: t.TempDir()}}
	dir, err := r.runtimeDirectory()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, tc := range []struct {
		kind    string
		reserve func(root, id string) (string, error)
		release func(c *ExecutionContext) error
	}{
		{"live-", r.liveScratch, func(c *ExecutionContext) error { return r.removeContextFiles(ctx, c, "") }},
		{"ro-", r.readOnlyCheckoutScratch, func(c *ExecutionContext) error {
			return r.releaseReadOnlyScratch(dir, runtimeScratchSuffix(dir), c)
		}},
	} {
		first := &ExecutionContext{ID: ids.New()}
		if first.Scratch, err = tc.reserve(t.TempDir(), first.ID); err != nil {
			t.Fatal(err)
		}
		for range 2 { // a re-run release is a no-op
			if err := tc.release(first); err != nil {
				t.Fatalf("%s release: %v", tc.kind, err)
			}
		}
		if _, err := os.Lstat(first.Scratch); !os.IsNotExist(err) {
			t.Fatalf("%s release kept the directory: %v", tc.kind, err)
		}
		second := &ExecutionContext{ID: first.ID[:8] + ids.New()[8:]}
		if second.Scratch, err = tc.reserve(t.TempDir(), second.ID); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(filepath.Base(second.Scratch), tc.kind+second.ID[:16]+"-") {
			t.Fatalf("%s scratch = %s, want the 16-hex prefix of %s past the released %s", tc.kind, second.Scratch, second.ID, first.Scratch)
		}
		if err := tc.release(first); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(second.Scratch); err != nil {
			t.Fatalf("%s re-run release reached a sibling's scratch: %v", tc.kind, err)
		}
		// Once no record names it, startup pruning frees the name.
		r.pruneLiveScratch(map[string]bool{second.Scratch: true})
		third, err := tc.reserve(t.TempDir(), first.ID[:8]+ids.New()[8:])
		if err != nil {
			t.Fatal(err)
		}
		if filepath.Base(third) != filepath.Base(first.Scratch) {
			t.Fatalf("%s pruned name not reused: got %s, want %s", tc.kind, third, first.Scratch)
		}
	}
}
