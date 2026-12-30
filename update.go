// Package updater provides the common release transaction for Unix applications.
// Adapters supply trusted keys, the exact signed bytes, staging policy and hooks.
package updater

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

type TrustedKey struct {
	Key  ed25519.PublicKey
	ID   string
	Name string
}

// Signer returns the index of the trusted key that authenticated message.
func Signer(keys []TrustedKey, message, signature []byte) (int, bool) {
	for i, k := range keys {
		if len(k.Key) == ed25519.PublicKeySize && ed25519.Verify(k.Key, message, signature) {
			return i, true
		}
	}
	return -1, false
}

func Digest(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

var ErrBusy = errors.New("an update is already running")

// Lock never unlinks the inode. Process exit releases the kernel lock.
func Lock(path string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, fmt.Errorf("lock: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return nil, fmt.Errorf("lock: %w", err)
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrBusy
		}
		return nil, fmt.Errorf("lock: %w", err)
	}
	_ = f.Truncate(0)
	_, _ = f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
	return func() { _ = f.Truncate(0); _ = f.Close() }, nil
}

// Hooks are local application code, never commands taken from a feed.
// Prepare may record a boot trial. Abort undoes preparation on a failed switch.
// Health runs with the new slot active. A failed health check restores the prior link.
// Committed runs only after acceptance. Its errors do not undo the switch.
type Hooks struct {
	Prepare   func() error
	Abort     func()
	Health    func() error
	Committed func() error
	Sync      func()
}

// Activate requires a caller-held lock and a previously verified staged target.
// A health-checked activation requires an existing rollback slot.
func Activate(link, target string, h Hooks) error {
	if link == "" || target == "" {
		return errors.New("missing link or target")
	}
	var prior string
	if h.Health != nil {
		var err error
		prior, err = os.Readlink(link)
		if err != nil {
			return fmt.Errorf("rollback target: %w", err)
		}
	}
	if h.Prepare != nil {
		if err := h.Prepare(); err != nil {
			return err
		}
	}
	replace := func(to string) error {
		tmp := link + ".new"
		_ = os.Remove(tmp)
		if err := os.Symlink(to, tmp); err != nil {
			return fmt.Errorf("flip: %w", err)
		}
		if err := os.Rename(tmp, link); err != nil {
			_ = os.Remove(tmp)
			return fmt.Errorf("flip: %w", err)
		}
		if h.Sync != nil {
			h.Sync()
		}
		return nil
	}
	if err := replace(target); err != nil {
		if h.Abort != nil {
			h.Abort()
		}
		return err
	}
	if h.Health != nil {
		if err := h.Health(); err != nil {
			if rollback := replace(prior); rollback != nil {
				return errors.Join(err, fmt.Errorf("rollback: %w", rollback))
			}
			if h.Abort != nil {
				h.Abort()
			}
			return err
		}
	}
	if h.Committed != nil {
		return h.Committed()
	}
	return nil
}
