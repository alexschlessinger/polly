package tui

import (
	"context"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/commands"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/swarm"
)

func TestSwarmCommandDisabled(t *testing.T) {
	registry := commands.NewDefaultReplCommandRegistry()
	if _, ok := registry.Get("/swarm"); ok {
		t.Fatal("disabled swarm command is registered")
	}
	for _, line := range []string{"/swarm", "/swarm tasks", "/swarm cleanup all", "/swarm forget", "/swarm resume worker 1"} {
		if handled, _, _ := registry.Dispatch(line, nil); handled {
			t.Fatalf("disabled command dispatched: %s", line)
		}
	}
	if _, _, ok := registry.Complete("/swarm", nil); ok {
		t.Fatal("disabled command appears in completion")
	}
	if strings.Contains(strings.Join(registry.HelpLines(), "\n"), "/swarm") {
		t.Fatal("disabled command appears in help")
	}
	if _, ok := registry.Get("/workflow"); !ok {
		t.Fatal("/workflow is not registered")
	}
}

func TestSwarmCleanupAndForgetUseBackgroundHook(t *testing.T) {
	registry := commands.NewReplCommandRegistry()
	commands.RegisterSwarmCommands(registry) // Exercise the retained, currently disabled command.
	for _, command := range []string{"/swarm cleanup all", "/swarm cleanup copy", "/swarm discard copy", "/swarm forget"} {
		t.Run(command, func(t *testing.T) {
			queued := false
			ctx := &commands.ReplCommandContext{
				State: &engine.ConversationState{Swarm: &swarm.Runtime{}},
				Managed: &testManagedCommandUI{
					onStartSwarmMaintenance: func(label, success string, run func(context.Context) error) error {
						queued = label != "" && success != "" && run != nil
						return nil // Uninitialized runtime must never be called synchronously.
					},
				},
			}
			handled, _, err := registry.Dispatch(command, ctx)
			if err != nil || !handled || !queued {
				t.Fatalf("command was not queued: handled=%v queued=%v err=%v", handled, queued, err)
			}
		})
	}
}

func TestSwarmMaintenanceLeavesUIResponsiveAndReportsToOrigin(t *testing.T) {
	m, other := newReplModel(), newReplModel()
	tab := &replTab{model: m}
	r := &managedREPL{model: m, tabs: []*replTab{tab, {model: other}}, work: newREPLWork(), uiTasks: make(chan func(), 4)}
	defer r.work.close()
	entered, release := make(chan struct{}), make(chan struct{})
	m.mu.Lock()
	err := r.StartSwarmMaintenance("swarm cleanup", "cleanup finished", func(ctx context.Context) error {
		close(entered)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("maintenance did not start")
	}
	if !m.mu.TryLock() {
		t.Fatal("maintenance held the UI lock")
	}
	m.mu.Unlock()
	r.model = other // Completion must not follow the active tab.
	close(release)
	select {
	case apply := <-r.uiTasks:
		apply()
	case <-time.After(10 * time.Second):
		t.Fatal("maintenance did not report completion")
	}
	if !strings.Contains(strings.Join(transcriptTexts(m), "\n"), "cleanup finished") || strings.Contains(strings.Join(transcriptTexts(other), "\n"), "cleanup finished") {
		t.Fatal("completion went to the wrong workspace")
	}
}

func TestSwarmMaintenanceCancelsOnShutdown(t *testing.T) {
	r := &managedREPL{model: newReplModel(), work: newREPLWork(), uiTasks: make(chan func(), 1)}
	defer r.work.close()
	entered := make(chan struct{})
	if err := r.StartSwarmMaintenance("swarm cleanup", "done", func(ctx context.Context) error {
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("maintenance did not start")
	}
	closed := make(chan error, 1)
	go func() { closed <- r.work.close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown did not cancel maintenance")
	}
}
