//go:build !linux

package codex

import "errors"

type userKeyring struct{}

var errNoKeyring = errors.New("SSH sign-in requires a self-hosted Linux machine with a volatile user keyring")

func (userKeyring) load(string) ([]byte, error)  { return nil, errNoKeyring }
func (userKeyring) replace(string, []byte) error { return errNoKeyring }
