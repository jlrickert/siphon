package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"filippo.io/age"
	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/archive"
	"github.com/jlrickert/siphon/internal/config"
	"github.com/jlrickert/siphon/internal/proc"
)

// ErrNoIdentity: the private key could not be had from where the request or the
// configuration says it is.
var ErrNoIdentity = errors.New("the private key could not be read")

// Unlock says where the private key is, for what reads a backup.
type Unlock struct {
	Identity string `json:"identity,omitempty" jsonschema:"the file with the age private key that opens an encrypted backup, instead of the configuration's"`
}

// identities are the private keys: those in the request's file, or wherever the
// configuration says. There are none when neither says anything.
func (c *call) identities(ctx context.Context) ([]age.Identity, error) {
	text, from := "", ""
	var err error
	switch cfg := c.cfg; {
	case c.identity != "":
		text, from, err = c.keyFile(c.o.path(c.identity))
	case cfg.IdentityFile != nil:
		text, from, err = c.keyFile(c.o.cfg.Path(*cfg.IdentityFile))
	case cfg.IdentityEnv != nil:
		from = *cfg.IdentityEnv
		if text = c.o.rt.Env().Get(from); text == "" {
			err = fmt.Errorf("the environment variable %s is not set", from)
		}
	case cfg.IdentityCommand != nil:
		from = cfg.IdentityCommand[0]
		var path string
		if path, err = proc.LookPath(c.o.rt)(from); err == nil {
			text, err = proc.Output(ctx, c.o.rt, proc.Command{Path: path, Args: cfg.IdentityCommand[1:]})
		}
	default:
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNoIdentity, err)
	}
	ids, err := archive.ParseIdentities(text)
	if err != nil {
		return nil, fmt.Errorf("%w from %s: %w", ErrNoIdentity, from, err)
	}
	return ids, nil
}

func (c *call) keyFile(path string) (text, from string, err error) {
	data, err := c.o.rt.ReadFile(path)
	return string(data), path, err
}

// recipients are the public keys entries give: each a key, or a file of them,
// whose path file settles.
func (c *call) recipients(entries []string, file func(string) string) ([]age.Recipient, error) {
	var out []age.Recipient
	for _, entry := range entries {
		keys, from := []string{entry}, ""
		if !config.IsPublicKey(entry) {
			if strings.HasPrefix(strings.ToUpper(entry), "AGE-SECRET-KEY") {
				return nil, fmt.Errorf("%w: encrypt_for: that is a private key: give its public key", errInvalid)
			}
			path := file(entry)
			data, err := c.o.rt.ReadFile(path)
			if err != nil {
				return nil, fmt.Errorf("encrypt_for: %w", err)
			}
			keys, from = nil, path+": "
			for line := range strings.Lines(string(data)) {
				if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
					keys = append(keys, line)
				}
			}
			if len(keys) == 0 {
				return nil, fmt.Errorf("%w: encrypt_for: %s holds no public key", errInvalid, path)
			}
		}
		for _, key := range keys {
			r, err := archive.ParseRecipient(key)
			if err != nil {
				return nil, fmt.Errorf("%w: encrypt_for: %s%w", errInvalid, from, err)
			}
			out = append(out, r)
		}
	}
	return out, nil
}

// encryptFor are the public keys a backup is encrypted for: those the request
// gives, or the configuration's.
func (c *call) encryptFor(given []string, none bool) ([]age.Recipient, error) {
	switch {
	case none && len(given) > 0:
		return nil, fmt.Errorf("%w: encrypt_for and no_encrypt contradict each other", errInvalid)
	case none:
		return nil, nil
	case len(given) > 0:
		return c.recipients(given, c.o.path)
	}
	return c.recipients(c.cfg.EncryptFor, c.o.cfg.Path)
}

// withKeyHint says how a key is given, when err is that there is none.
func withKeyHint(err error) error {
	if errors.Is(err, siphon.ErrNeedsKey) && !errors.Is(err, ErrNoIdentity) {
		return fmt.Errorf("%w (--identity FILE, or identity_file, identity_env or identity_command in the configuration)", err)
	}
	return err
}
