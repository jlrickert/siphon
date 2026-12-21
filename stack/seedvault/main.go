// Command seedvault fills the development stack's vault with the stack's
// throwaway passwords, under the passphrase "siphon", for the *-vault
// connections of .siphon/config.yaml. Run it with `mise run seed:vault`,
// which runs it in the stack's tools container.
//
// It keeps each password the way siphon secret set --for does, through
// ops.SecretSet, so every entry is bound to its connection's address as
// siphon itself binds it. Sources are used without asking (allow);
// destinations are asked about every time (ask).
//
// It is the stack's own tool and not part of siphon: siphon reads
// passwords and passphrases only from a terminal, which a seed has none of.
// It writes only a vault in the stack's state volume, never another.
package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/ops"
	"github.com/jlrickert/siphon/secret"
)

// passphrase opens the stack's vault. It is as throwaway as the passwords.
const passphrase = "siphon"

// stackPassword is the password of every user of the stack.
const stackPassword = "siphonpass"

// envState is the stack's state volume, set in its tools container.
const envState = "SIPHON_STACK_STATE"

// entry is one password the seed keeps.
type entry struct {
	// Name is the vault entry, which the connection names with secret:.
	Name string
	// For is the connection whose address the entry is bound to.
	For string
	// Policy is when the agent asks a person.
	Policy secret.Policy
}

// entries are the stack's passwords: reading a source needs no yes,
// writing a destination does.
var entries = []entry{
	{Name: "src", For: "src-vault", Policy: secret.PolicyAllow},
	{Name: "pg-src", For: "pg-src-vault", Policy: secret.PolicyAllow},
	{Name: "remote", For: "remote-vault", Policy: secret.PolicyAllow},
	{Name: "remote-pg", For: "remote-pg-vault", Policy: secret.PolicyAllow},
	{Name: "dst", For: "dst-vault", Policy: secret.PolicyAsk},
	{Name: "pg-dst", For: "pg-dst-vault", Policy: secret.PolicyAsk},
}

func main() {
	rt, err := toolkit.NewRuntime()
	if err == nil {
		err = seed(context.Background(), rt, ops.Options{Runtime: rt})
	}
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "seedvault:", err)
		os.Exit(1)
	}
}

// seed keeps entries in the vault that opts' ops reads (SIPHON_VAULT),
// which must be in the stack's state volume (SIPHON_STACK_STATE). A vault
// under the passphrase keeps its other entries, so an agent running on it
// stays unlocked; one that does not open with it is replaced.
func seed(ctx context.Context, rt *toolkit.Runtime, opts ops.Options) error {
	o, err := ops.New(opts)
	if err != nil {
		return err
	}
	path, err := stackVault(rt)
	if err != nil {
		return err
	}
	if o.VaultPath() != path {
		return fmt.Errorf("ops reads the vault %s, not %s", o.VaultPath(), path)
	}
	out := rt.Stream().Out
	data, err := rt.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	default:
		v, err := secret.Open(data, []byte(passphrase))
		if err != nil {
			_, _ = fmt.Fprintf(out, "Replacing %s (%v): an agent on it locks, and is unlocked with %q.\n", path, err, passphrase)
			if err := rt.Remove(path, false); err != nil {
				return err
			}
		} else {
			v.Close()
		}
	}
	for _, e := range entries {
		inv := ops.Invocation{
			CommandLine: "stack/seedvault",
			AskSecret: func(prompt string) ([]byte, error) {
				if strings.HasPrefix(prompt, "Password of ") {
					return []byte(stackPassword), nil
				}
				return []byte(passphrase), nil
			},
		}
		result, err := o.SecretSet(ctx, inv, ops.SecretSetRequest{Name: e.Name, For: e.For, Policy: e.Policy.String()})
		if err != nil {
			return err
		}
		if !result.Used {
			return fmt.Errorf("%s does not name the entry %s (secret: %s)", e.For, e.Name, e.Name)
		}
		_, _ = fmt.Fprintf(out, "%-10s %-5s for %s: %s\n", result.Name, result.Policy, e.For, result.Bound)
	}
	_, err = fmt.Fprintf(out, "Wrote %s. Unlock an agent on it with the passphrase %q.\n", path, passphrase)
	return err
}

// stackVault is the vault the seed may write: SIPHON_VAULT, and only when
// it is inside the stack's state volume, so the seed never writes a vault
// of anyone's own.
func stackVault(rt *toolkit.Runtime) (string, error) {
	state := rt.Get(envState)
	if state == "" {
		return "", fmt.Errorf("%s is not set: run it in the stack's tools container (mise run seed:vault)", envState)
	}
	path := rt.Get(ops.EnvVault)
	if path == "" {
		return "", fmt.Errorf("%s is not set: the stack's tools container sets it", ops.EnvVault)
	}
	rel, err := filepath.Rel(filepath.Clean(state), filepath.Clean(path))
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return "", fmt.Errorf("%s is %s, which is not in the stack's state (%s)", ops.EnvVault, path, state)
	}
	return path, nil
}
