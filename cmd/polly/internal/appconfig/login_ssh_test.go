package appconfig

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Stand in for the SSH process. Its loopback server exercises the same
// handshake and disconnect signal without a real host or browser.
func TestLoginSSHHelper(t *testing.T) {
	if os.Getenv("POLLY_TEST_SSH") != "yes" {
		return
	}
	port, err := strconv.Atoi(os.Getenv("POLLY_TEST_SSH_PORT"))
	if err != nil {
		t.Fatal(err)
	}
	address := "127.0.0.1:" + strconv.Itoa(port)
	listener, err := net.Listen("tcp4", address)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	l := newFakeBrowserLogin("http://" + address + "/auth/callback")
	l.url = "http://" + address + "/start/abcdefghijklmnopqrstuvwxyz"
	flow, _ := fakeLoginFlow(l)
	s := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/start/abcdefghijklmnopqrstuvwxyz" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		if r.Method == http.MethodGet {
			l.finish(testAccount)
		}
	})}
	go s.Serve(listener)
	defer s.Close()
	if err := serveSSHLogin(t.Context(), flow, port, "", false, os.Stdin, os.Stdout); err != nil {
		t.Fatal(err)
	}
}

func TestLoginSSHFromLaptop(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	command := func(ctx context.Context, name string, args ...string) *exec.Cmd {
		i := slices.Index(args, "--ssh-port")
		if name != "ssh" || i < 0 || !slices.Contains(args, forwardAddress(args[i+1])) || !slices.Contains(args, "ExitOnForwardFailure=yes") || !slices.Contains(args, "devbox") {
			t.Fatalf("launch %s %q", name, args)
		}
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLoginSSHHelper$")
		cmd.Env = append(os.Environ(), "POLLY_TEST_SSH=yes", "SSH_CONNECTION=example", "POLLY_TEST_SSH_PORT="+args[i+1])
		return cmd
	}
	opened := false
	err := loginSSH(ctx, "devbox", "codex", "", false, func(link string) error {
		opened = true
		resp, err := http.Get(link)
		if err != nil {
			t.Error(err)
			return err
		}
		return resp.Body.Close()
	}, command)
	if err != nil || !opened {
		t.Fatalf("opened %t err %v", opened, err)
	}
}

func TestSSHDisconnectAndRefusedForward(t *testing.T) {
	t.Setenv("SSH_CONNECTION", "example")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	b := newFakeBrowserLogin("http://127.0.0.1:3456/auth/callback")
	flow, _ := fakeLoginFlow(b)
	if err := serveSSHLogin(ctx, flow, 3456, "", false, strings.NewReader(""), io.Discard); !errors.Is(err, context.Canceled) || !b.isClosed() {
		t.Fatalf("dropped connection: %v", err)
	}
	for _, dest := range []string{"-oProxyCommand=bad", "devbox\nother", ""} {
		if _, err := sshArguments(dest, "codex", "", false, 3456); err == nil {
			t.Error("unsafe destination", dest)
		}
	}
	if _, err := sshArguments("devbox", "codex", "bad;id", false, 3456); err == nil {
		t.Error("unsafe account")
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	for _, link := range []string{"https://example.org", "http://127.0.0.1:1/start/abcdefghijklmnopqrstuvwxyz", fmt.Sprintf("http://127.0.0.1:%d/start/abcdefghijklmnopqrstuvwxyz", port)} {
		if err := checkTunnel(ctx, link, port); err == nil {
			t.Fatal("accepted inactive tunnel")
		}
	}
}
