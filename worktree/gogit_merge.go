package worktree

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/epiclabs-io/diff3"
	"github.com/go-git/go-git/v5/storage/filesystem"
)

// mergeGoGit uses each task's exact captured base. Paths are independent:
// a rename is a deletion plus an addition, never a guessed correspondence.
func (m *Manager) mergeGoGit(ctx context.Context, base, ours, theirs Snapshot) (MergeResult, error) {
	db := m.goGit.storage()
	var trees [3]map[string]PathState
	names := map[string]bool{}
	for i, s := range []Snapshot{base, ours, theirs} {
		files, err := m.goGitStates(ctx, db, s)
		if err != nil {
			return MergeResult{}, err
		}
		trees[i] = files
		for name := range files {
			names[name] = true
		}
	}
	result := MergeResult{Conflicts: []Conflict{}}
	conflict := func(reason string, paths ...string) {
		c := Conflict{Type: "CONFLICT (" + reason + ")", Message: reason + " at " + strings.Join(paths, ", "), Paths: paths, Base: base, Ours: ours, Theirs: theirs}
		for _, name := range paths {
			for i, tree := range trees {
				if state := tree[name]; state.Exists {
					c.Entries = append(c.Entries, ConflictEntry{Path: name, Stage: i + 1, Mode: state.Mode, Object: state.Object})
				}
			}
		}
		result.Conflicts = append(result.Conflicts, c)
	}
	files := map[string]PathState{}
	for _, name := range slices.Sorted(maps.Keys(names)) {
		if err := ctx.Err(); err != nil {
			return MergeResult{}, err
		}
		state, reason, err := mergeGoGitFile(db, trees[0][name], trees[1][name], trees[2][name])
		if err != nil {
			return MergeResult{}, fmt.Errorf("merge %s: %w", name, err)
		}
		if reason != "" {
			conflict(reason, name)
		}
		if !state.Exists {
			continue
		}
		// A tree cannot hold both entries. Preserve our layout for the repair
		// checkout and record the exact objects from both layouts.
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			if !files[dir].Exists {
				continue
			}
			conflict("file/directory", dir, name)
			if trees[1][dir].Exists {
				state = PathState{}
			} else {
				delete(files, dir)
			}
			break
		}
		if state.Exists {
			files[name] = state
		}
	}
	if err := m.checkGoGitLimits(ctx, db, files); err != nil {
		return MergeResult{}, err
	}
	snapshot, err := m.goGitSnapshot(ctx, db, m.Root, files, Snapshot{})
	if err != nil {
		return MergeResult{}, err
	}
	result.Snapshot = snapshot
	return result, nil
}

func mergeGoGitFile(db *filesystem.Storage, base, ours, theirs PathState) (PathState, string, error) {
	switch {
	case ours == theirs || theirs == base:
		return ours, "", nil
	case ours == base:
		return theirs, "", nil
	case !ours.Exists:
		return theirs, "modify/delete", nil
	case !theirs.Exists:
		return ours, "modify/delete", nil
	}
	result := ours
	if base.Exists {
		// Only regular and executable modes are admitted, so at most one
		// distinct mode change is possible independent of the content edit.
		if ours.Mode == base.Mode {
			result.Mode = theirs.Mode
		}
		switch {
		case ours.Object == theirs.Object || theirs.Object == base.Object:
			return result, "", nil
		case ours.Object == base.Object:
			result.Object = theirs.Object
			return result, "", nil
		}
	}
	var lines [3][]string
	for i, state := range []PathState{base, ours, theirs} {
		if !state.Exists {
			continue
		}
		data, err := readBlob(db, state)
		if err != nil {
			return PathState{}, "", err
		}
		// Bound worst-case diff work. Non-text and oversized divergent edits
		// stay visible as conflicts with their original object IDs.
		if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
			return ours, "binary", nil
		}
		if len(data) > 1<<20 || bytes.Count(data, []byte("\n")) > 8192 {
			return ours, "large file", nil
		}
		lines[i] = slices.Collect(strings.Lines(string(data)))
	}
	var text strings.Builder
	reason := ""
	if !base.Exists {
		reason = "add/add"
		writeConflict(&text, lines[1], lines[2])
	} else {
		opts := diff3.MergeOptions{Algorithm: diff3.DiffAlgorithmMyers, ExcludeFalseConflicts: true}
		for _, part := range diff3.Diff3MergeWithOptions(lines[1], lines[0], lines[2], opts) {
			if c := part.Conflict; c != nil {
				reason = "content"
				writeConflict(&text, c.A, c.B)
			} else {
				for _, line := range part.Ok {
					text.WriteString(line)
				}
			}
		}
	}
	hash, err := storeBlob(db, []byte(text.String()))
	result.Object = hash
	return result, reason, err
}

func writeConflict(text *strings.Builder, ours, theirs []string) {
	marker := func(line string) {
		if text.Len() != 0 && !strings.HasSuffix(text.String(), "\n") {
			text.WriteByte('\n')
		}
		text.WriteString(line + "\n")
	}
	marker("<<<<<<< ours")
	for _, line := range ours {
		text.WriteString(line)
	}
	marker("=======")
	for _, line := range theirs {
		text.WriteString(line)
	}
	marker(">>>>>>> theirs")
}
