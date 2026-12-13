package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const maxPlanBytes = 1 << 20

func planStorageDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, ".pollytool", "plans")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// NewPlanPath reserves a fresh Markdown file in ~/.pollytool/plans/.
func NewPlanPath(generateName func(exists func(string) (bool, error)) (string, error)) (string, error) {
	dir, err := planStorageDir()
	if err != nil {
		return "", err
	}
	name, err := generateName(func(candidate string) (bool, error) {
		p := filepath.Join(dir, candidate+".md")
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		return false, f.Close()
	})
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, name+".md"), nil
}

func ReadPlanFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if len(data) > maxPlanBytes {
		return "", fmt.Errorf("plan exceeds %d bytes", maxPlanBytes)
	}
	if !utf8.Valid(data) {
		return "", errors.New("plan must be valid UTF-8 text")
	}
	return string(data), nil
}

func WritePlanFile(path, text string) error {
	if len(text) > maxPlanBytes {
		return fmt.Errorf("plan exceeds %d bytes", maxPlanBytes)
	}
	if !utf8.ValidString(text) || strings.ContainsRune(text, 0) {
		return errors.New("plan must be valid UTF-8 text without NUL bytes")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".plan-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		_ = tmp.Close()
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return err
	}
	if _, err := tmp.WriteString(text); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
