package appconfig

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

func RemoteShell() bool {
	return os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_CLIENT") != "" || os.Getenv("SSH_TTY") != ""
}

func forwardAddress(port string) string { return "127.0.0.1:" + port + ":127.0.0.1:" + port }

func ForwardInstructions(callback string) string {
	u, err := url.Parse(callback)
	if err != nil || u.Port() == "" {
		return "Could not determine the forwarding port. Restart sign-in."
	}
	return "In a second laptop terminal, replace HOST with your SSH destination and keep this running until sign-in finishes.\nssh -N -o ExitOnForwardFailure=yes -L " + forwardAddress(u.Port()) + " HOST"
}

// The remote command owns the grant. Its stdout carries only a one-time
// loopback link and a success marker, never credentials or the OAuth URL.
func serveSSHLogin(ctx context.Context, flow LoginFlow, port int, id string, enable bool, in io.Reader, out io.Writer) error {
	if !RemoteShell() || port < 1024 || port > 65535 {
		return errors.New("expected an SSH connection and an unprivileged forwarding port")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { var b [1]byte; _, _ = in.Read(b[:]); cancel() }()
	l, err := flow.Browser(ctx, id, enable, port)
	if err != nil {
		return err
	}
	defer l.Close()
	if _, err := fmt.Fprintln(out, l.URL()); err != nil {
		return err
	}
	acct, err := l.Wait(ctx)
	if err != nil {
		return err
	}
	if !acct.PlanAccess {
		return errors.New("plan access is off. On the server run polly --login codex --list-accounts, then reconnect with --account ID --enable-plan")
	}
	_, err = fmt.Fprintln(out, "ok")
	return err
}

func sshArguments(target, provider, id string, enable bool, port int) ([]string, error) {
	if target == "" || strings.HasPrefix(target, "-") || strings.ContainsAny(target, "\n\r\t ") {
		return nil, errors.New("use an SSH host name or alias")
	}
	if canonical, err := LoginProvider(provider); err != nil || canonical != provider {
		return nil, errors.New("invalid sign-in provider")
	}
	n := strconv.Itoa(port)
	args := []string{"-T", "-o", "ExitOnForwardFailure=yes", "-o", "ControlPath=none", "-o", "ForwardAgent=no", "-L", forwardAddress(n), "--", target, "polly", "--login", provider, "--ssh-port", n}
	if id != "" {
		if !validAccountID(id) {
			return nil, errors.New("invalid account ID")
		}
		args = append(args, "--account", id)
	}
	if enable {
		args = append(args, "--enable-plan")
	}
	return args, nil
}

func checkTunnel(ctx context.Context, link string, port int) error {
	prefix := "http://127.0.0.1:" + strconv.Itoa(port) + "/start/"
	suffix, ok := strings.CutPrefix(link, prefix)
	if !ok || len(suffix) < 20 || len(suffix) > 64 || strings.Trim(suffix, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789") != "" {
		return errors.New("invalid SSH sign-in response")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, link, nil)
	if err != nil {
		return errors.New("invalid SSH sign-in link")
	}
	client := http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("SSH forwarding failed. Check AllowTcpForwarding and retry sign-in")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return errors.New("the forwarded port did not reach Polly")
	}
	return nil
}

// LoginSSH is a user-invoked host operation, like opening the browser.
// Select the same available port at each end of one SSH connection.
func LoginSSH(ctx context.Context, target, provider, id string, enable bool, open func(string) error) error {
	return loginSSH(ctx, target, provider, id, enable, open, exec.CommandContext)
}

func loginSSH(ctx context.Context, target, provider, id string, enable bool, open func(string) error, command func(context.Context, string, ...string) *exec.Cmd) error {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("choose forwarding port: %w", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	args, err := sshArguments(target, provider, id, enable, port)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 11*time.Minute)
	defer cancel()
	cmd := command(ctx, "ssh", args...)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer in.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	defer stdout.Close()
	cleanup, err := sandbox.WrapFiniteCmdManaged(nil, cmd)
	if err != nil {
		return err
	}
	err = cmd.Start()
	cleanup()
	if err != nil {
		return fmt.Errorf("start SSH: %w", err)
	}
	scan := bufio.NewScanner(io.LimitReader(stdout, 4096))
	if !scan.Scan() {
		cancel()
		cmd.Wait()
		return errors.New("SSH sign-in did not start. Check the host, remote Polly installation and forwarding port")
	}
	link := scan.Text()
	if err := checkTunnel(ctx, link, port); err != nil {
		cancel()
		cmd.Wait()
		return err
	}
	if open == nil || open(link) != nil {
		fmt.Fprintln(os.Stderr, "Open", link)
	} else {
		fmt.Fprintln(os.Stderr, "Opening ChatGPT in your browser…")
	}
	ok := scan.Scan() && scan.Text() == "ok"
	if !ok {
		cancel()
	}
	if err := cmd.Wait(); err != nil || !ok {
		return errors.New("SSH sign-in was interrupted or declined. Reconnect and check the remote account list")
	}
	fmt.Fprintln(os.Stderr, "Signed in on "+target)
	return nil
}
