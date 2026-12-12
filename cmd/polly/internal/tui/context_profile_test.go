package tui

import (
	"context"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/sandboxprofile"
	"github.com/alexschlessinger/pollytool/messages"
)

func TestContextProfileConcurrentUpdates(t *testing.T) {
	home, state := sandboxTryState(t)
	profile := state.SandboxProfile
	mkdirs(t, filepath.Join(home, "reference"), filepath.Join(home, "build"), filepath.Join(home, "output"))
	variants := [][]sandboxprofile.Item{
		nil,
		{{Kind: sandboxprofile.KindRead, Path: "~/reference"}},
		{{Kind: sandboxprofile.KindWrite, Path: "~/build"}, {Kind: sandboxprofile.KindWrite, Path: "~/output"}},
	}
	wantReads, wantWrites := []string{"~/reference"}, []string{"~/build", "~/output"}
	readGrants := func() error {
		reads, writes := profile.GrantedPaths()
		if len(reads) == 0 && len(writes) == 0 ||
			slices.Equal(reads, wantReads) && len(writes) == 0 ||
			len(reads) == 0 && slices.Equal(writes, wantWrites) {
			return nil
		}
		return fmt.Errorf("incoherent profile grants: reads=%v writes=%v", reads, writes)
	}
	history := []messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "continue"}}
	readSnapshot := func() error {
		// Empty SystemPrompt and no schema keep the contract composition path
		// that reads the profile's current grants on a background UI worker.
		snapshot, err := engine.CollectContextSnapshot(context.Background(), &appconfig.Config{}, state, history)
		if err != nil {
			return err
		}
		if len(snapshot.Roles) != 4 || snapshot.Roles[3].Role != messages.MessageRoleSystem || snapshot.Roles[3].Count != 1 || snapshot.Roles[3].Tokens == 0 {
			return fmt.Errorf("snapshot lacks composed system guidance: %+v", snapshot.Roles)
		}
		return nil
	}

	stop := make(chan struct{})
	ready := make(chan struct{}, 2)
	errors := make(chan error, 2)
	var readers sync.WaitGroup
	for _, read := range []func() error{readGrants, readSnapshot} {
		readers.Go(func() {
			// Complete one read before publication starts, then keep reading
			// until every update has finished. This also exercises empty grants.
			err := read()
			ready <- struct{}{}
			if err != nil {
				errors <- err
				return
			}
			for {
				select {
				case <-stop:
					return
				default:
				}
				if err := read(); err != nil {
					errors <- err
					return
				}
			}
		})
	}
	defer func() {
		close(stop)
		readers.Wait()
		close(errors)
		for err := range errors {
			t.Error(err)
		}
	}()
	<-ready
	<-ready
	for i := 0; i < 200; i++ {
		items := variants[i%len(variants)]
		// A nil file edit keeps the test session-only while going through the
		// same updateProfileContext publication used by sandbox_prepare.
		if err := profile.Update(state.ToolRegistry, nil, func([]sandboxprofile.Item) []sandboxprofile.Item {
			return slices.Clone(items)
		}); err != nil {
			t.Fatal(err)
		}
		if err := readGrants(); err != nil {
			t.Fatal(err)
		}
		reads, writes := profile.GrantedPaths()
		switch i % len(variants) {
		case 0:
			if len(reads) != 0 || len(writes) != 0 {
				t.Fatalf("empty profile grants reads=%v writes=%v", reads, writes)
			}
		case 1:
			if !slices.Equal(reads, wantReads) || len(writes) != 0 {
				t.Fatalf("read profile grants reads=%v writes=%v", reads, writes)
			}
		case 2:
			if len(reads) != 0 || !slices.Equal(writes, wantWrites) {
				t.Fatalf("write profile grants reads=%v writes=%v", reads, writes)
			}
		}
	}
	if saved, err := sandboxprofile.Read(profile.WS.Profile); err != nil || len(saved.Items) != 0 {
		t.Fatalf("session updates changed the profile file: %+v, %v", saved, err)
	}
	if got := testSessionHistory(t, state.Session); len(got) != 0 {
		t.Fatalf("context inspection persisted history: %+v", got)
	}
}

func TestContextProfileNilGrants(t *testing.T) {
	var profile *sandboxprofile.State
	if reads, writes := profile.GrantedPaths(); len(reads) != 0 || len(writes) != 0 {
		t.Fatalf("nil profile grants reads=%v writes=%v", reads, writes)
	}
}
