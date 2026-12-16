package codex

import (
	"errors"

	"golang.org/x/sys/unix"
)

type userKeyring struct{}

const userRing = unix.KEY_SPEC_USER_KEYRING

func (userKeyring) load(host string) ([]byte, error) {
	id, err := unix.KeyctlSearch(userRing, "user", "chatgpt:"+host, 0)
	if errors.Is(err, unix.ENOKEY) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	buf := make([]byte, 32767)
	n, err := unix.KeyctlBuffer(unix.KEYCTL_READ, id, buf, 0)
	if err != nil {
		return nil, err
	}
	if n > len(buf) {
		return nil, errors.New("credential set exceeds keyring capacity")
	}
	return buf[:n], nil
}

func (userKeyring) replace(host string, payload []byte) error {
	if len(payload) > 0 {
		_, err := unix.AddKey("user", "chatgpt:"+host, payload, userRing)
		return err
	}
	id, err := unix.KeyctlSearch(userRing, "user", "chatgpt:"+host, 0)
	if errors.Is(err, unix.ENOKEY) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = unix.KeyctlInt(unix.KEYCTL_UNLINK, id, userRing, 0, 0)
	return err
}
