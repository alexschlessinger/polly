//go:build unix && !darwin && !freebsd && !dragonfly && !linux

package panes

import "net"

func verifyPeerUID(*net.UnixConn) error { return nil }
