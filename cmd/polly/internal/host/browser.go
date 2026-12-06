package host

import (
	"os/exec"
	"runtime"
)

// OpenExternal hands a URL or a local file to the desktop's default
// handler, detached from the TUI. The reap goroutine keeps the exited
// launcher from lingering as a zombie. It is a desktop convenience, not a
// tool: nothing the model runs goes through here.
func OpenExternal(target string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", target)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", target)
	default:
		cmd = exec.Command("xdg-open", target)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// OpenURL opens a page in the user's browser.
func OpenURL(url string) error { return OpenExternal(url) }

// BrowserOpener is the opener the text sign-ins use; tests swap it.
var BrowserOpener = OpenURL
