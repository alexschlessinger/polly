//go:build !unix

package panes

import "errors"

// ProxySupported is false where Unix sockets and resize signals are unavailable;
// the owner never opens a satellite pane here.
const ProxySupported = false

// RunProxy is unsupported on non-Unix platforms.
func RunProxy(string, string) error {
	return errors.New("polly pane is not supported on this platform")
}

// OwnTerminal is never asked here: no host is used without the proxy.
func OwnTerminal(string) bool { return true }
