package commands

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/sandboxprofile"
	"github.com/alexschlessinger/pollytool/internal/envstorage"
	"github.com/alexschlessinger/pollytool/swarm"
)

func SandboxStorageCommand(c *ReplCommandContext, args []string) error {
	show := len(args) == 1 && args[0] == "storage"
	reset := len(args) == 2 && args[0] == "reset" && args[1] == "environment"
	clean := len(args) == 2 && args[0] == "clean" && args[1] == "caches"
	if !show && !reset && !clean {
		return c.replyLine(sandboxCommandUsage)
	}
	s, why := sandboxProfileFor(c)
	if s == nil {
		return c.replyLine(why)
	}
	state := c.State
	release := func() {}
	if !show {
		var err error
		release, err = state.ToolRegistry.BeginEnvironmentMaintenance()
		if err != nil {
			return err
		}
		if state.Swarm != nil && state.Swarm.HasActive() {
			release()
			return errors.New("environment is busy; stop members before cleanup")
		}
	}
	run := func(ctx context.Context) ([]string, error) {
		defer release()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !show && state.Swarm != nil {
			members, err := state.Swarm.State(ctx)
			if err != nil {
				return nil, err
			}
			for _, member := range members.Members {
				if member.Control != swarm.MemberControlStopped {
					return nil, errors.New("environment is busy; stop members before cleanup")
				}
			}
		}
		unlock, err := envstorage.LockContext(ctx, filepath.Join(filepath.Dir(s.WS.Profile), "profile.lock"))
		if err != nil {
			return nil, err
		}
		defer unlock()
		file, err := sandboxprofile.Read(s.WS.Profile)
		if err != nil {
			return nil, err
		}
		roots := s.WS.StorageRoots()
		if show {
			return sandboxStorageLines(ctx, roots, file)
		}
		if err := s.WithExclusiveLease(func() error { return roots.Clean(ctx, file.Storage, reset) }); err != nil {
			return nil, fmt.Errorf("cleanup stopped (ownership records retained; retry is safe): %w", err)
		}
		if reset {
			return []string{"environment reset; configuration, declarations and explicit grants preserved", "restore dependencies with the recorded bootstrap commands, then verify the build and tests again; checkout dependencies and build outputs were left in place"}, nil
		}
		return []string{"tracked disposable caches cleared; empty directories recreated"}, nil
	}
	if c.StorageWork != nil {
		if err := c.StorageWork("sandbox storage", run); err != nil {
			release()
			return err
		}
		return nil
	}
	lines, err := run(c.operationContext())
	if err != nil {
		return err
	}
	return c.replyLines(lines)
}

func sandboxStorageLines(ctx context.Context, roots envstorage.Roots, file sandboxprofile.Profile) ([]string, error) {
	lines := []string{"managed sandbox storage"}
	for _, a := range file.Storage.Allocations {
		sharing := "this checkout"
		if a.Shared {
			sharing = "shared across writable worktrees"
		}
		if a.Disabled {
			sharing += " · forgotten (no automatic grant)"
		}
		size, err := roots.Size(ctx, a)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		amount := fmt.Sprintf("%d bytes", size)
		if err != nil {
			amount = "unavailable: " + err.Error()
		}
		lines = append(lines, fmt.Sprintf("  %s · %s · %s · %s\n    %s\n    %s · recipe %s", a.Key(), a.Kind, sharing, amount, roots.Path(a), a.Purpose, a.Recipe))
	}
	if len(file.Storage.Allocations) == 0 {
		lines = append(lines, "  no tracked allocations")
	}
	for _, item := range file.Items {
		if item.Kind == sandboxprofile.KindEnv && !item.IsManaged() && sandboxprofile.UsesCache(item.Value) || item.Kind == sandboxprofile.KindWrite {
			lines = append(lines, "  legacy/unmanaged (excluded from cleanup): "+item.String())
		}
	}
	return append(lines, "project dependency directories and build outputs are unmanaged and excluded from cleanup"), nil
}
