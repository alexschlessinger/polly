package codex

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
)

// Keep remote tokens out of the filesystem. Only encrypted bytes go in
// the volatile keyring, since a sandboxed process may share the user's UID.
// The random wrapping key lives in the sandbox-masked application directory.
type volatileStore interface {
	load(string) ([]byte, error)
	replace(string, []byte) error
}

func (s *storeFile) sealKey() (cipher.AEAD, error) {
	block, err := aes.NewCipher(s.WrappingKey)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (s *storeFile) loadSecrets(store volatileStore) error {
	data, err := store.load(s.Host)
	if err != nil {
		return fmt.Errorf("codex: read volatile login: %w", err)
	}
	key, err := s.sealKey()
	if err != nil {
		return err
	}
	var saved map[string]tokens
	if len(data) > 0 {
		raw, err := key.Open(nil, nil, data, []byte(s.Host))
		if err != nil || json.Unmarshal(raw, &saved) != nil {
			return errors.New("codex: cannot verify volatile credentials")
		}
	}
	for i := range s.Registrations {
		r := &s.Registrations[i]
		r.tokens = saved[r.ID]
	}
	return nil
}

func (s *storeFile) saveSecrets(store volatileStore) error {
	if s.WrappingKey == nil {
		s.WrappingKey = make([]byte, 32)
		rand.Read(s.WrappingKey)
	}
	key, err := s.sealKey()
	if err != nil {
		return err
	}
	saved := make(map[string]tokens)
	for i := range s.Registrations {
		r := &s.Registrations[i]
		if r.AccessToken != "" {
			saved[r.ID] = r.tokens
		}
		r.tokens = tokens{}
	}
	var payload []byte
	if len(saved) > 0 {
		raw, err := json.Marshal(saved)
		if err != nil {
			return err
		}
		payload = key.Seal(nil, nil, raw, []byte(s.Host))
	}
	if err := store.replace(s.Host, payload); err != nil {
		return fmt.Errorf("codex: cannot keep session in the volatile user keyring: %w", err)
	}
	return nil
}
