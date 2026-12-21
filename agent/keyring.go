package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"sync"

	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/secret"
)

// errIsLocked is what the keyring says when it is used while locked.
var errIsLocked = fail(CodeLocked, "the agent is locked")

// Keyring holds the vault open while the agent is unlocked: the key, and the
// entries decrypted, in this process's memory only. It starts locked.
//
// It reads the vault's file again whenever it is used and the file has
// changed (siphon secret set writes it under the same passphrase), with the
// key it holds. A file under another passphrase, or no file, locks it.
type Keyring struct {
	rt   *toolkit.Runtime
	path string

	// unlockMu runs one unlock at a time, so guesses at the passphrase take
	// as long as the key derivation each.
	unlockMu sync.Mutex

	mu    sync.Mutex
	vault *secret.Vault // nil while locked
	raw   []byte        // the file vault was read from
	// unlocked is closed when the keyring is unlocked, and replaced when it
	// is locked again.
	unlocked chan struct{}
	// lost is closed when the keyring is locked: everything handed out
	// while it was unlocked watches it.
	lost chan struct{}
}

// NewKeyring returns a locked keyring of the vault at path, as rt reads it.
func NewKeyring(rt *toolkit.Runtime, path string) *Keyring {
	return &Keyring{rt: rt, path: path, unlocked: make(chan struct{}), lost: make(chan struct{})}
}

// Path is the vault's path.
func (k *Keyring) Path() string { return k.path }

// Unlock opens the vault with passphrase. On a keyring that is unlocked it
// checks the passphrase and reads the vault again; what was handed out
// stays.
func (k *Keyring) Unlock(passphrase []byte) error {
	return k.unlock(func(data []byte) (*secret.Vault, error) { return secret.Open(data, passphrase) })
}

// UnlockKey opens the vault with a key from [secret.Vault.Key], as Unlock.
func (k *Keyring) UnlockKey(key []byte) error {
	return k.unlock(func(data []byte) (*secret.Vault, error) { return secret.OpenKey(data, key) })
}

func (k *Keyring) unlock(open func([]byte) (*secret.Vault, error)) error {
	k.unlockMu.Lock()
	defer k.unlockMu.Unlock()
	data, err := k.rt.ReadFile(k.path)
	if errors.Is(err, fs.ErrNotExist) {
		return fail(CodeNoVault, "there is no vault at %s: siphon secret set makes one", k.path)
	}
	if err != nil {
		return fail(CodeInternal, "reading the vault: %v", err)
	}
	v, err := open(data)
	if errors.Is(err, secret.ErrWrongPassphrase) {
		return fail(CodeWrongPassphrase, "the passphrase is wrong")
	}
	if err != nil {
		return fail(CodeInternal, "%s: %v", k.path, err)
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.vault != nil {
		k.vault.Close()
	} else {
		k.lost = make(chan struct{})
		close(k.unlocked)
	}
	k.vault, k.raw = v, data
	return nil
}

// Lock forgets the key and every password, and reports whether the keyring
// was unlocked. Everything watching [Keyring.Entry]'s channel learns of it.
func (k *Keyring) Lock() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.lockLocked()
}

func (k *Keyring) lockLocked() bool {
	if k.vault == nil {
		return false
	}
	k.vault.Close()
	k.vault, k.raw = nil, nil
	k.unlocked = make(chan struct{})
	close(k.lost)
	return true
}

// Locked reports whether the keyring is locked.
func (k *Keyring) Locked() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.vault == nil
}

// Unlocked returns a channel that is closed once the keyring is unlocked:
// at once when it is.
func (k *Keyring) Unlocked() <-chan struct{} {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.unlocked
}

// WaitUnlocked waits for the keyring to be unlocked, or ctx to end.
func (k *Keyring) WaitUnlocked(ctx context.Context) error {
	select {
	case <-k.Unlocked():
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// Entry returns the entry called name, from the vault read again if its
// file changed, and a channel that is closed when the keyring is locked:
// whatever is done with the password must end then. The password is a copy
// the caller owns and clears.
func (k *Keyring) Entry(name string) (secret.Entry, <-chan struct{}, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if err := k.reloadLocked(); err != nil {
		return secret.Entry{}, nil, err
	}
	e, ok := k.vault.Get(name)
	if !ok {
		return secret.Entry{}, nil, fail(CodeNoEntry, "the vault has no entry %s: siphon secret set %s --for CONNECTION adds it", name, name)
	}
	return e, k.lost, nil
}

// Infos describes the entries, without their passwords, from the vault read
// again if its file changed.
func (k *Keyring) Infos() ([]secret.Info, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if err := k.reloadLocked(); err != nil {
		return nil, err
	}
	return k.vault.Infos(), nil
}

// reloadLocked reads the vault's file again when it changed, with the key
// the keyring holds. A vault written under another passphrase, or one that
// is gone, locks the keyring. One that cannot be read now (half written)
// leaves the vault as it was.
func (k *Keyring) reloadLocked() error {
	if k.vault == nil {
		return errIsLocked
	}
	data, err := k.rt.ReadFile(k.path)
	if errors.Is(err, fs.ErrNotExist) {
		k.lockLocked()
		return fail(CodeNoVault, "the vault at %s is gone, so the agent locked itself", k.path)
	}
	if err != nil {
		return fail(CodeInternal, "reading the vault again: %v", err)
	}
	if bytes.Equal(data, k.raw) {
		return nil
	}
	key := k.vault.Key()
	defer clear(key)
	v, err := secret.OpenKey(data, key)
	if errors.Is(err, secret.ErrWrongPassphrase) {
		k.lockLocked()
		return fail(CodeLocked, "the vault was written under another passphrase, so the agent locked itself: unlock it again")
	}
	if err != nil {
		return fail(CodeInternal, "%s: %v", k.path, fmt.Errorf("reading the vault again: %w", err))
	}
	k.vault.Close()
	k.vault, k.raw = v, data
	return nil
}
