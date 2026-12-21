package ops

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/secret"
)

// SecretSetRequest keeps a connection's password in the vault, bound to
// the connection's address. The password is read from the terminal only.
type SecretSetRequest struct {
	Name string `json:"name" yaml:"-" flag:"-" jsonschema:"the vault entry's name, which a connection names with secret: NAME"`
	// For is the connection whose address the entry is bound to.
	For string `json:"for" yaml:"-" jsonschema:"the connection whose address the password is for: the agent logs in there and nowhere else"`
	// Policy says when the agent asks a person: ask (every time, the
	// default), once (once per unlock) or allow (never).
	Policy string `json:"policy,omitempty" yaml:"-" jsonschema:"when the agent asks a person first: ask (every time, the default), once (the first time after each unlock) or allow (never; any program of yours may use it)"`
}

// SecretSetResult says what was kept.
type SecretSetResult struct {
	Name   string         `json:"name"`
	Vault  string         `json:"vault"`
	Bound  secret.Binding `json:"bound"`
	Policy secret.Policy  `json:"policy"`
	// Created: the vault was made for it.
	Created bool `json:"created,omitempty"`
	// Used: the connection names this entry (secret: NAME). When it does
	// not, the entry is bound to its address but it does not use it.
	Used bool `json:"used"`
}

// Policies are the names a secret's policy takes.
func Policies() []string { return []string{"ask", "once", "allow"} }

// SecretSet keeps a password in the vault under a name, bound to the
// address of the connection it is for: its engine, server, user and SSH
// host. The passphrase and the password are asked for through
// Invocation.AskSecret, and nowhere else; a vault that does not exist is
// made, under a passphrase asked twice.
func (o *Ops) SecretSet(_ context.Context, inv Invocation, req SecretSetRequest) (*SecretSetResult, error) {
	result, err := o.secretSet(inv, req)
	return result, wrap(OpSecretSet, err)
}

func (o *Ops) secretSet(inv Invocation, req SecretSetRequest) (*SecretSetResult, error) {
	if err := secret.CheckName(req.Name); err != nil {
		return nil, fmt.Errorf("%w: %w", errInvalid, err)
	}
	if req.For == "" {
		return nil, fmt.Errorf("%w: for names the connection the password is for", errInvalid)
	}
	policy := secret.PolicyAsk
	if req.Policy != "" {
		var err error
		if policy, err = secret.ParsePolicy(req.Policy); err != nil {
			return nil, fmt.Errorf("%w: %w", errInvalid, err)
		}
	}
	c, err := o.begin(inv)
	if err != nil {
		return nil, err
	}
	t, err := c.resolveForBinding(req.For)
	if err != nil {
		return nil, fmt.Errorf("for: %w", err)
	}
	bound, err := secret.BindingFor(t)
	if err != nil {
		return nil, fmt.Errorf("for: %w", err)
	}
	v, created, err := o.openVault(inv, true)
	if err != nil {
		return nil, err
	}
	defer v.Close()
	password, err := ask(inv, fmt.Sprintf("Password of %s, for %s: ", req.Name, bound))
	if err != nil {
		return nil, err
	}
	defer clear(password)
	if len(password) == 0 {
		return nil, fmt.Errorf("%w: no password given", errInvalid)
	}
	if err := v.Set(req.Name, secret.Entry{Bound: bound, Password: password, Policy: policy}); err != nil {
		return nil, err
	}
	if err := o.saveVault(v); err != nil {
		return nil, err
	}
	s, uses := t.Credential.(engine.Secret)
	return &SecretSetResult{
		Name: req.Name, Vault: o.VaultPath(), Bound: bound, Policy: policy, Created: created,
		Used: uses && s.Entry == req.Name,
	}, nil
}

// resolveForBinding resolves the connection a vault entry is for. It does
// not need the connection's own password: a password_env that is not set
// is no reason to refuse.
func (c *call) resolveForBinding(ref string) (engine.Target, error) {
	described := *c.resolver
	getenv := c.resolver.Getenv
	described.Getenv = func(name string) string {
		if getenv != nil {
			if v := getenv(name); v != "" {
				return v
			}
		}
		return "unset"
	}
	saved := c.resolver
	c.resolver = &described
	defer func() { c.resolver = saved }()
	return c.resolve(ref, "", "")
}

// SecretRemoveRequest removes an entry from the vault.
type SecretRemoveRequest struct {
	Name string `json:"name" yaml:"-" flag:"-" jsonschema:"the vault entry's name"`
}

// SecretRemoveResult says what was removed.
type SecretRemoveResult struct {
	Name  string `json:"name"`
	Vault string `json:"vault"`
}

// SecretRemove removes an entry from the vault, asking for its passphrase.
func (o *Ops) SecretRemove(_ context.Context, inv Invocation, req SecretRemoveRequest) (*SecretRemoveResult, error) {
	result, err := o.secretRemove(inv, req)
	return result, wrap(OpSecretRemove, err)
}

func (o *Ops) secretRemove(inv Invocation, req SecretRemoveRequest) (*SecretRemoveResult, error) {
	v, _, err := o.openVault(inv, false)
	if err != nil {
		return nil, err
	}
	defer v.Close()
	if !v.Remove(req.Name) {
		return nil, fmt.Errorf("%w: %s", ErrNoSuchEntry, req.Name)
	}
	if err := o.saveVault(v); err != nil {
		return nil, err
	}
	return &SecretRemoveResult{Name: req.Name, Vault: o.VaultPath()}, nil
}

// SecretListRequest lists the vault's entries.
type SecretListRequest struct{}

// SecretListResult is the vault's entries, without their passwords.
type SecretListResult struct {
	Vault   string        `json:"vault"`
	Entries []secret.Info `json:"entries"`
}

// SecretList lists the vault's entries, asking for its passphrase.
func (o *Ops) SecretList(_ context.Context, inv Invocation, _ SecretListRequest) (*SecretListResult, error) {
	result, err := o.secretList(inv)
	return result, wrap(OpSecretList, err)
}

func (o *Ops) secretList(inv Invocation) (*SecretListResult, error) {
	v, _, err := o.openVault(inv, false)
	if err != nil {
		return nil, err
	}
	defer v.Close()
	infos := v.Infos()
	if infos == nil {
		infos = []secret.Info{}
	}
	return &SecretListResult{Vault: o.VaultPath(), Entries: infos}, nil
}

// ask reads a secret through the invocation, and refuses when it cannot.
func ask(inv Invocation, prompt string) ([]byte, error) {
	if inv.AskSecret == nil {
		return nil, ErrNoTerminal
	}
	return inv.AskSecret(prompt)
}

// openVault reads the vault and asks for its passphrase. With create, a
// vault that does not exist is made under a new passphrase asked twice.
func (o *Ops) openVault(inv Invocation, create bool) (*secret.Vault, bool, error) {
	path := o.VaultPath()
	data, err := o.rt.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		if !create {
			return nil, false, fmt.Errorf("%w at %s: siphon secret set makes one", ErrNoVault, path)
		}
		passphrase, err := ask(inv, fmt.Sprintf("A new vault at %s. Its passphrase: ", path))
		if err != nil {
			return nil, false, err
		}
		defer clear(passphrase)
		if len(passphrase) == 0 {
			return nil, false, fmt.Errorf("%w: a vault needs a passphrase", errInvalid)
		}
		again, err := ask(inv, "The passphrase again: ")
		if err != nil {
			return nil, false, err
		}
		defer clear(again)
		if string(again) != string(passphrase) {
			return nil, false, fmt.Errorf("%w: the passphrases differ", errInvalid)
		}
		v, err := secret.New(passphrase, o.params)
		return v, true, err
	}
	if err != nil {
		return nil, false, err
	}
	passphrase, err := ask(inv, "Passphrase of the vault: ")
	if err != nil {
		return nil, false, err
	}
	defer clear(passphrase)
	v, err := secret.Open(data, passphrase)
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", path, err)
	}
	return v, false, nil
}

// saveVault writes the vault whole, readable by its user alone. The agent
// reads it again when it sees it changed.
func (o *Ops) saveVault(v *secret.Vault) error {
	data, err := v.Seal()
	if err != nil {
		return err
	}
	path := o.VaultPath()
	if err := o.rt.Mkdir(filepath.Dir(path), 0o700, true); err != nil {
		return err
	}
	return o.rt.AtomicWriteFile(path, data, 0o600)
}
