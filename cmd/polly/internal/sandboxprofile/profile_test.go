package sandboxprofile

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

func profileTestHome(t *testing.T) (home, ws string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sandbox profile test")
	}
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("ZDOTDIR", "")
	t.Setenv("GIT_CONFIG_GLOBAL", "")
	t.Setenv("PATH", filepath.Join(home, ".cargo", "bin")+string(os.PathListSeparator)+"/usr/bin")
	ws = filepath.Join(home, "src", "api")
	mkdirs(t, filepath.Join(ws, ".git"), filepath.Join(home, ".cargo", "bin"))
	writeFile(t, filepath.Join(ws, ".git", "config"), "[core]\n\tbare = false\n[remote \"origin\"]\n\turl = git@example.com:acme/api.git\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n")
	t.Chdir(ws)
	return home, ws
}

func mkdirs(t *testing.T, dirs ...string) {
	t.Helper()
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceIsSharedByEveryCheckoutOfARepository(t *testing.T) {
	home, ws := profileTestHome(t)
	main, err := ResolveWorkspace(ws)
	if err != nil {
		t.Fatal(err)
	}
	if main.Origin != "git@example.com:acme/api.git" {
		t.Fatalf("origin = %q, want the origin remote's url", main.Origin)
	}
	if want := filepath.Join(home, ".pollytool", "workspaces", main.Key, "sandbox.json"); main.Profile != want {
		t.Fatalf("profile = %q, want %q", main.Profile, want)
	}
	if want := filepath.Join(home, "Library", "Caches", "pollytool", "ws", main.Key); runtime.GOOS == "darwin" && main.Cache != want {
		t.Fatalf("cache = %q, want %q", main.Cache, want)
	}

	sub := filepath.Join(ws, "pkg", "inner")
	linked := filepath.Join(home, "src", "api-linked")
	gitDir := filepath.Join(ws, ".git", "worktrees", "api-linked")
	mkdirs(t, sub, linked, gitDir)
	writeFile(t, filepath.Join(linked, ".git"), "gitdir: "+gitDir+"\n")
	writeFile(t, filepath.Join(gitDir, "commondir"), "../..\n")
	for name, dir := range map[string]string{"subdirectory": sub, "linked worktree": linked} {
		got, err := ResolveWorkspace(dir)
		if err != nil {
			t.Fatal(err)
		}
		if got.Key != main.Key || got.Profile != main.Profile || got.Dir != dir {
			t.Fatalf("%s: workspace %+v, want the key of %+v with its own directory", name, got, main)
		}
	}

	other := filepath.Join(home, "notes")
	mkdirs(t, other)
	got, err := ResolveWorkspace(other)
	if err != nil {
		t.Fatal(err)
	}
	if got.Key == main.Key || got.CommonDir != "" || got.Origin != "" {
		t.Fatalf("directory outside Git = %+v, want its own key and no repository", got)
	}
}

func TestReadRefusesUnsafeFiles(t *testing.T) {
	home, _ := profileTestHome(t)
	dir := filepath.Join(home, ".pollytool", "workspaces", "k")
	path := filepath.Join(dir, "sandbox.json")
	if profile, err := Read(path); err != nil || len(profile.Items) != 0 {
		t.Fatalf("missing profile = %+v, %v; want an empty one", profile, err)
	}
	valid := `{"version":1,"workspace":"/w","items":[{"kind":"read","path":"~/src/protos"}]}`
	writeFile(t, path, valid)
	if profile, err := Read(path); err != nil || len(profile.Items) != 1 || profile.Items[0].Path != "~/src/protos" {
		t.Fatalf("valid profile = %+v, %v", profile, err)
	}

	for name, tc := range map[string]struct {
		content string
		mode    os.FileMode
		want    string
	}{
		"writable by others": {valid, 0o666, "writable by other users"},
		"unknown field":      {`{"version":1,"items":[],"extra":true}`, 0o600, "unknown field"},
		"later version":      {`{"version":3,"items":[]}`, 0o600, "version 3"},
		"v1 managed binding": {`{"version":1,"items":[{"kind":"env","name":"CACHE","value":"@cache/build","automatic":true}]}`, 0o600, "managed bindings"},
		"automatic read":     {`{"version":2,"items":[{"kind":"read","path":"~/file","automatic":true}]}`, 0o600, "only environment bindings"},
		"trailing data":      {valid + `{}`, 0o600, "data after"},
		"too large":          {strings.Repeat(" ", MaxSize+1), 0o600, "larger than"},
	} {
		writeFile(t, path, tc.content)
		if err := os.Chmod(path, tc.mode); err != nil {
			t.Fatal(err)
		}
		if _, err := Read(path); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error = %v, want %q", name, err, tc.want)
		}
	}

	writeFile(t, filepath.Join(home, "elsewhere.json"), valid)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, "elsewhere.json"), path); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(path); err == nil {
		t.Error("a symlinked profile was read")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(path); err == nil || !strings.Contains(err.Error(), "writable by other users") {
		t.Errorf("profile directory writable by others: error = %v", err)
	}
}

func TestWriteRoundTrips(t *testing.T) {
	home, _ := profileTestHome(t)
	path := filepath.Join(home, ".pollytool", "workspaces", "k", "sandbox.json")
	profile := Profile{Workspace: "/w", Items: []Item{
		{Kind: KindRead, Path: "~/src/protos"},
		{Kind: KindPassEnv, Name: "NPM_TOKEN", Members: true, Credential: true, Origin: "git@example.com:acme/api.git"},
	}}
	if err := Write(path, profile); err != nil {
		t.Fatal(err)
	}
	got, err := Read(path)
	if err != nil || got.Version != Version || !slices.Equal(got.Items, profile.Items) {
		t.Fatalf("read back %+v, %v; want %+v", got, err, profile)
	}
	for file, want := range map[string]os.FileMode{path: 0o600, filepath.Dir(path): 0o700} {
		if info, err := os.Stat(file); err != nil || info.Mode().Perm() != want {
			t.Fatalf("%s mode = %v, %v; want %v", file, info.Mode().Perm(), err, want)
		}
	}
	if err := Write(path, Profile{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("an empty profile left the file behind: %v", err)
	}
}

func TestJudgeRules(t *testing.T) {
	home, ws := profileTestHome(t)
	workspace, err := ResolveWorkspace(ws)
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(home, "src", "other")
	mkdirs(t, filepath.Join(other, ".git"), filepath.Join(other, "build"), filepath.Join(home, "src", "protos"),
		filepath.Join(home, ".foo", "cache"), filepath.Join(home, ".cargo", "registry"), filepath.Join(home, ".pollytool"))
	writeFile(t, filepath.Join(home, ".npmrc"), "")
	judge := NewJudge(workspace)
	cache, err := PollyCacheDir()
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		item       Item
		problem    string
		credential bool
	}{
		{item: Item{Kind: KindRead, Path: "~/src/protos"}},
		{item: Item{Kind: KindRead, Path: "~/.npmrc"}, credential: true},
		{item: Item{Kind: KindRead, Path: "~"}, problem: "home directory"},
		{item: Item{Kind: KindRead, Path: "/"}, problem: "filesystem root"},
		{item: Item{Kind: KindRead, Path: "src/protos"}, problem: "not an absolute path"},
		{item: Item{Kind: KindRead, Path: filepath.Join(ws, "pkg")}, problem: "already readable"},
		{item: Item{Kind: KindRead, Path: "~/.pollytool"}, problem: "polly's own state"},
		{item: Item{Kind: KindRead, Path: filepath.Join(cache, "attachments")}, problem: "polly's own state"},
		{item: Item{Kind: KindRead, Path: filepath.Join(workspace.Cache, "go")}},
		{item: Item{Kind: KindWrite, Path: "~/.foo/cache"}},
		{item: Item{Kind: KindWrite, Path: filepath.Join(ws, "out")}, problem: "--sandbox preset"},
		{item: Item{Kind: KindWrite, Path: "~/.cargo/registry"}, problem: "host runs code from"},
		{item: Item{Kind: KindWrite, Path: "~/.zshrc"}, problem: "host runs code from"},
		{item: Item{Kind: KindWrite, Path: "~/Library/LaunchAgents"}, problem: "host runs code from"},
		{item: Item{Kind: KindWrite, Path: "~/.ssh"}, problem: "credential path"},
		{item: Item{Kind: KindWrite, Path: "~/.npmrc"}, problem: "credential path"},
		{item: Item{Kind: KindWrite, Path: "~/src"}, problem: "workspace's Git metadata"},
		{item: Item{Kind: KindWrite, Path: filepath.Join(other, "build")}, problem: "inside the Git repository"},
		{item: Item{Kind: KindWrite, Path: "~/.pollytool"}, problem: "polly's own state"},
		{item: Item{Kind: KindEnv, Name: "GOCACHE", Value: "@cache/go-build"}},
		{item: Item{Kind: KindEnv, Name: "CARGO_TARGET_DIR", Value: "@workspace/target"}},
		{item: Item{Kind: KindEnv, Name: "OUT", Value: "@workspace"}},
		{item: Item{Kind: KindEnv, Name: "OUT", Value: "@workspace/../x"}, problem: "leaves @workspace"},
		{item: Item{Kind: KindEnv, Name: "OUT", Value: "/tmp/x"}, problem: "must start with"},
		{item: Item{Kind: KindEnv, Name: "OUT", Value: "@cache/a\nb"}, problem: "one line"},
		{item: Item{Kind: KindEnv, Name: "PATH", Value: "@cache"}, problem: "shell's own environment"},
		{item: Item{Kind: KindEnv, Name: "TMPDIR", Value: "@cache"}, problem: "temp directory"},
		{item: Item{Kind: KindEnv, Name: "LD_PRELOAD", Value: "@cache/x.so"}, problem: "loads code"},
		{item: Item{Kind: KindEnv, Name: "GIT_DIR", Value: "@workspace"}, problem: "Git, SSH or GPG"},
		{item: Item{Kind: KindEnv, Name: "NPM_TOKEN", Value: "@cache"}, problem: "credential-shaped"},
		{item: Item{Kind: KindEnv, Name: "POLLYTOOL_MODEL", Value: "@cache"}, problem: "polly's own configuration"},
		{item: Item{Kind: KindEnv, Name: "2BAD", Value: "@cache"}, problem: "not a variable name"},
		{item: Item{Kind: KindPassEnv, Name: "NPM_TOKEN"}, credential: true},
		{item: Item{Kind: KindPassEnv, Name: "SSH_AUTH_SOCK"}, problem: "socket", credential: true},
		{item: Item{Kind: KindPassEnv, Name: "POLLYTOOL_OPENAIKEY"}, problem: "polly's own configuration", credential: true},
		{item: Item{Kind: KindPassEnv, Name: "GOPATH"}, problem: "does not strip it", credential: true},
		{item: Item{Kind: "socket", Path: "/tmp/s"}, problem: "unknown item kind"},
	} {
		credential, err := judge.Check(tc.item)
		switch {
		case tc.problem == "" && err != nil:
			t.Errorf("%s: refused: %v", tc.item, err)
		case tc.problem != "" && (err == nil || !strings.Contains(err.Error(), tc.problem)):
			t.Errorf("%s: error = %v, want %q", tc.item, err, tc.problem)
		case credential != tc.credential:
			t.Errorf("%s: credential = %v, want %v", tc.item, credential, tc.credential)
		}
	}

	// A new write grant is also refused when it holds another repository;
	// the look runs only when the item is added.
	holder := filepath.Join(home, "work")
	mkdirs(t, filepath.Join(holder, "team", "repo", ".git"))
	if err := judge.CheckWrite(holder); err != nil {
		t.Fatalf("CheckWrite(%s) = %v, want the load-time rules to pass it", holder, err)
	}
	if err := judge.CheckNewWrite(holder); err == nil || !strings.Contains(err.Error(), "holds the Git repository") {
		t.Fatalf("CheckNewWrite(%s) = %v, want the repository inside refused", holder, err)
	}
}

func TestJudgeProfileBuildsTheLayer(t *testing.T) {
	home, ws := profileTestHome(t)
	workspace, err := ResolveWorkspace(ws)
	if err != nil {
		t.Fatal(err)
	}
	protos, cacheDir, hidden := filepath.Join(home, "src", "protos"), filepath.Join(home, ".foo", "cache"), filepath.Join(home, "hidden")
	mkdirs(t, protos, cacheDir, hidden)
	writeFile(t, filepath.Join(home, ".npmrc"), "")
	origin := workspace.Origin
	profile := Profile{Items: []Item{
		{Kind: KindRead, Path: "~/src/protos"},
		{Kind: KindWrite, Path: "~/.foo/cache"},
		{Kind: KindEnv, Name: "GOCACHE", Value: "@cache/go-build"},
		{Kind: KindEnv, Name: "CARGO_TARGET_DIR", Value: "@workspace/target"},
		{Kind: KindPassEnv, Name: "NPM_TOKEN", Credential: true, Origin: origin},
		{Kind: KindPassEnv, Name: "GH_TOKEN", Members: true, Credential: true, Origin: origin},
		{Kind: KindRead, Path: "~/.npmrc", Credential: true, Origin: "git@example.com:other/api.git"},
		{Kind: KindRead, Path: "~/hidden"},
		{Kind: KindEnv, Name: "PATH", Value: "@cache"},
		{Kind: KindRead, Path: "~/.npmrc", Origin: origin},
		{Kind: KindPassEnv, Name: "AWS_SECRET_ACCESS_KEY", Origin: origin},
		{Kind: KindRead, Path: "~/src/removed"},
	}}
	states, layer := JudgeProfile(workspace, profile.Items, sandbox.Config{DenyPaths: []string{hidden}})
	for i, want := range []string{"", "", "", "", "", "", "origin", "denied path", "shell's own environment", "not allowed as one", "not allowed as one", "does not exist"} {
		if got := states[i].Problem; want == "" && got != "" || want != "" && !strings.Contains(got, want) {
			t.Errorf("item %d (%s) problem = %q, want %q", i+1, profile.Items[i], got, want)
		}
	}
	if !states[4].Credential || !states[6].Credential || states[0].Credential {
		t.Errorf("credential flags = %+v, want the passenv and ~/.npmrc items", states)
	}

	cfg, members := layer.Config, layer.Members
	if !slices.Equal(cfg.ReadPaths, []string{protos}) || !slices.Equal(members.ReadPaths, []string{protos}) {
		t.Errorf("reads = %v, members %v; want only the applied read", cfg.ReadPaths, members.ReadPaths)
	}
	if want := []string{cacheDir, workspace.Cache}; !slices.Equal(cfg.WritablePaths, want) || !slices.Equal(members.WritablePaths, want) {
		t.Errorf("writes = %v, members %v; want %v", cfg.WritablePaths, members.WritablePaths, want)
	}
	if info, err := os.Stat(workspace.Cache); err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Errorf("workspace cache directory = %v, %v; want it created 0700", info, err)
	}
	wantEnv := map[string]string{"GOCACHE": filepath.Join(workspace.Cache, "go-build"), "CARGO_TARGET_DIR": filepath.Join(ws, "target")}
	for name, value := range wantEnv {
		if cfg.Env[name] != value || members.Env[name] != value {
			t.Errorf("env %s = %q, members %q; want %q", name, cfg.Env[name], members.Env[name], value)
		}
	}
	if !slices.Equal(cfg.PassEnv, []string{"NPM_TOKEN", "GH_TOKEN"}) || !slices.Equal(members.PassEnv, []string{"GH_TOKEN"}) {
		t.Errorf("passEnv = %v, members %v; want both, and only the one marked for members", cfg.PassEnv, members.PassEnv)
	}

	// A base that denies every write leaves the write and the cache redirect
	// out, and keeps the rest.
	states, layer = JudgeProfile(workspace, profile.Items, sandbox.Config{DenyWrite: true})
	if states[1].Problem != ProblemWritesDenied || states[2].Problem != ProblemWritesDenied || states[3].Problem != "" {
		t.Errorf("under denyWrite: %+v, want the write and the @cache env out", states[:4])
	}
	if len(layer.Config.WritablePaths) != 0 {
		t.Errorf("under denyWrite: writes %v, want none", layer.Config.WritablePaths)
	}
}

func TestStateConcurrentReadsAndUpdateProfileContext(t *testing.T) {
	home, ws := profileTestHome(t)
	cacheDir := filepath.Join(home, ".cache", "tool")
	mkdirs(t, cacheDir)
	workspace, err := ResolveWorkspace(ws)
	if err != nil {
		t.Fatal(err)
	}
	state := &State{WS: workspace}
	state.Apply(sandbox.Config{WritablePaths: []string{ws}}, nil)
	reg := tools.NewToolRegistry(nil)
	defer reg.Close()

	item := Item{Kind: KindWrite, Path: "~/.cache/tool"}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range 80 {
			err := state.UpdateProfileContext(context.Background(), reg, func(p *Profile) error {
				if i%2 == 0 {
					p.Items = []Item{item}
				} else {
					p.Items = nil
				}
				return nil
			}, nil, false)
			if err != nil {
				t.Errorf("UpdateProfileContext: %v", err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for range 120 {
			_ = state.Summary()
			_ = state.Listed()
			_ = state.SessionOnly(0)
			_ = state.StateOf(item)
			_ = state.Notices()
			_, _ = state.GrantedPaths()
		}
	}()
	wg.Wait()
}
