package archive

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"filippo.io/age"
)

var (
	// ErrNeedsKey: a backup is encrypted, and no key was given to open it.
	ErrNeedsKey = errors.New("the backup is encrypted, and needs a private key")
	// ErrWrongKey: none of the keys given opens a backup.
	ErrWrongKey = errors.New("none of the private keys given opens the backup")
	// ErrKey: something is no age key, or the keys cannot be used together.
	ErrKey = errors.New("not a usable age key")
)

const (
	// privatePrefix is what private keys of either kind start with.
	privatePrefix = "AGE-SECRET-KEY-"
	publicPrefix  = "age1"
)

// ParseRecipient reads an age public key: age1pq1... or the older age1...
// No error quotes what it was given, which may be a private key.
func ParseRecipient(key string) (age.Recipient, error) {
	key = strings.TrimSpace(key)
	switch {
	case strings.HasPrefix(strings.ToUpper(key), privatePrefix):
		return nil, fmt.Errorf("%w: it is a private key: give the public key that belongs to it, which starts with %s", ErrKey, publicPrefix)
	case !strings.HasPrefix(key, publicPrefix):
		return nil, fmt.Errorf("%w: a public key starts with %s", ErrKey, publicPrefix)
	case strings.ContainsAny(key, " \t\r\n"):
		return nil, fmt.Errorf("%w: give one public key", ErrKey)
	}
	all, err := age.ParseRecipients(strings.NewReader(key)) //nolint:staticcheck // the older kind is accepted
	if err != nil {
		return nil, fmt.Errorf("%w: the public key is damaged", ErrKey)
	}
	return all[0], nil
}

// ParseIdentities reads the private keys in text, one on a line, as age-keygen
// writes them: empty lines and comments (#) are skipped. No error quotes any of
// it.
func ParseIdentities(text string) ([]age.Identity, error) {
	if strings.HasPrefix(text, "age-encryption.org/") || strings.Contains(text, "BEGIN AGE ENCRYPTED FILE") {
		return nil, fmt.Errorf("%w: the private key is itself encrypted: decrypt it first", ErrKey)
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSpace(line)
	}
	ids, err := age.ParseIdentities(strings.NewReader(strings.Join(lines, "\n")))
	if err != nil {
		return nil, fmt.Errorf("%w: no age private key (%s...) could be read", ErrKey, privatePrefix)
	}
	return ids, nil
}

// PublicKey is the public half of a private key ParseIdentities read.
func PublicKey(id age.Identity) (string, error) {
	switch id := id.(type) {
	case *age.HybridIdentity:
		return id.Recipient().String(), nil
	case *age.X25519Identity:
		return id.Recipient().String(), nil
	}
	return "", fmt.Errorf("%w: %T has no public key", ErrKey, id)
}

// CheckRecipients refuses keys that one backup cannot be encrypted for
// together: age does not mix post-quantum keys with the older kind.
func CheckRecipients(recipients ...age.Recipient) error {
	if len(recipients) == 0 {
		return nil
	}
	older := 0
	for _, r := range recipients {
		if r == nil {
			return fmt.Errorf("%w: a key is missing", ErrKey)
		}
		if _, ok := r.(*age.X25519Recipient); ok {
			older++
		}
	}
	if older > 0 && older < len(recipients) {
		return fmt.Errorf("%w: post-quantum keys (age1pq1...) and the older kind (age1...) cannot open the same backup: choose keys of one kind", ErrKey)
	}
	if _, err := age.Encrypt(io.Discard, recipients...); err != nil {
		return fmt.Errorf("%w: %w", ErrKey, err)
	}
	return nil
}

// decrypt is the content of r, which is encrypted.
func decrypt(r io.Reader, identities []age.Identity) (io.Reader, error) {
	if len(identities) == 0 {
		return nil, ErrNeedsKey
	}
	plain, err := age.Decrypt(r, identities...)
	if _, no := errors.AsType[*age.NoIdentityMatchError](err); no {
		return nil, ErrWrongKey
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCorrupt, err)
	}
	return plain, nil
}
