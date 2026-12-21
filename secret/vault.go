// Package secret is siphon's vault: passwords kept under one passphrase, in
// one file, each bound to the one address it may be used for.
//
// The file is JSON: a header that names the format and the key derivation
// (argon2id, its salt and cost), and the entries, encrypted together with
// XChaCha20-Poly1305 under the derived key. The header is the cipher's
// additional data, so changing the cost or salt is tampering too.
//
// The package works on bytes and never reads or writes a file: the caller
// does, through its runtime. Passwords go in and come out as copies, and
// [Vault.Close] overwrites the key and every password it holds.
package secret

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/chacha20poly1305"
)

var (
	// ErrWrongPassphrase means the vault did not open: the passphrase (or
	// key) is wrong, or the file was changed.
	ErrWrongPassphrase = errors.New("the passphrase is wrong, or the vault was changed")
	// ErrNotAVault means the data is not a vault this version can read.
	ErrNotAVault = errors.New("not a siphon vault")
)

// Params is the cost of deriving the key from the passphrase.
type Params struct {
	// Time is the number of passes, Memory the memory used in KiB.
	Time, Memory uint32
	Threads      uint8
}

// DefaultParams are those of a new vault: about a quarter of a second and
// 64 MiB, so each guess at the passphrase costs as much.
var DefaultParams = Params{Time: 3, Memory: 64 * 1024, Threads: 4}

// The most a vault's header may ask for. A file is data: without a bound,
// one that names a cost of terabytes would take the agent down when it is
// opened.
const (
	maxTime    = 64
	maxMemory  = 4 << 20 // KiB: 4 GiB
	maxThreads = 64
)

// version is the format written in the file. Format 1 kept passwords with
// a yes-or-no "ask" and no binding; it is refused, not upgraded, because an
// entry without a binding says nothing about where it may be used.
const version = 2

type header struct {
	Version int `json:"siphon_vault"`
	KDF     kdf `json:"kdf"`
}

type kdf struct {
	Name    string `json:"name"`
	Salt    []byte `json:"salt"`
	Time    uint32 `json:"time"`
	Memory  uint32 `json:"memory"`
	Threads uint8  `json:"threads"`
}

type file struct {
	header
	Nonce []byte `json:"nonce"`
	Data  []byte `json:"data"`
}

// contents is what is encrypted. Its entries are stored, not [Entry]: an
// Entry leaves its password out of JSON, and only here is it written.
type contents struct {
	Entries map[string]stored `json:"entries"`
}

// stored has Entry's fields, so each converts to the other, and writes the
// password.
type stored struct {
	Bound    Binding `json:"bound"`
	Password []byte  `json:"password"`
	Policy   Policy  `json:"policy"`
}

// Vault is an open vault: its key and entries, in memory.
type Vault struct {
	header  header
	key     []byte
	entries map[string]Entry
}

// New makes an empty vault under passphrase.
func New(passphrase []byte, p Params) (*Vault, error) {
	if len(passphrase) == 0 {
		return nil, errors.New("a vault needs a passphrase")
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	h := header{Version: version, KDF: kdf{Name: "argon2id", Salt: salt, Time: p.Time, Memory: p.Memory, Threads: p.Threads}}
	if err := h.KDF.check(); err != nil {
		return nil, err
	}
	return &Vault{header: h, key: h.KDF.derive(passphrase), entries: map[string]Entry{}}, nil
}

// Open opens the vault in data with its passphrase.
func Open(data, passphrase []byte) (*Vault, error) {
	f, err := parse(data)
	if err != nil {
		return nil, err
	}
	return open(f, f.KDF.derive(passphrase))
}

// OpenKey opens the vault in data with a key from an earlier [Vault.Key],
// which is how a vault changed on disk is read again without the
// passphrase. A vault written under another passphrase does not open. The
// key is copied.
func OpenKey(data, key []byte) (*Vault, error) {
	f, err := parse(data)
	if err != nil {
		return nil, err
	}
	return open(f, append([]byte(nil), key...))
}

func parse(data []byte) (file, error) {
	var f file
	if err := json.Unmarshal(data, &f); err != nil || f.Version == 0 {
		return f, ErrNotAVault
	}
	if f.Version == 1 {
		return f, fmt.Errorf("%w: it is format 1, of an earlier siphon, whose entries are bound to nothing; move it aside and set each password again", ErrNotAVault)
	}
	if f.Version != version {
		return f, fmt.Errorf("%w: format %d, and this siphon reads %d", ErrNotAVault, f.Version, version)
	}
	if err := f.KDF.check(); err != nil {
		return f, err
	}
	if len(f.Nonce) != chacha20poly1305.NonceSizeX || len(f.Data) < chacha20poly1305.Overhead {
		return f, ErrNotAVault
	}
	return f, nil
}

// check refuses a key derivation siphon does not make, and one whose cost
// is out of bounds either way.
func (k kdf) check() error {
	switch {
	case k.Name != "argon2id", len(k.Salt) < 16, len(k.Salt) > 64:
	case k.Time == 0 || k.Time > maxTime:
	case k.Threads == 0 || k.Threads > maxThreads:
	case k.Memory < 8*uint32(k.Threads) || k.Memory > maxMemory:
	default:
		return nil
	}
	return fmt.Errorf("%w: its key derivation is not one siphon makes", ErrNotAVault)
}

func open(f file, key []byte) (*Vault, error) {
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, err
	}
	ad, err := json.Marshal(f.header)
	if err != nil {
		return nil, err
	}
	plain, err := aead.Open(nil, f.Nonce, f.Data, ad)
	if err != nil {
		clear(key)
		return nil, ErrWrongPassphrase
	}
	defer clear(plain)
	var c contents
	if err := json.Unmarshal(plain, &c); err != nil {
		clear(key)
		return nil, ErrNotAVault
	}
	v := &Vault{header: f.header, key: key, entries: map[string]Entry{}}
	for name, se := range c.Entries {
		e := Entry(se)
		if CheckName(name) != nil || e.Bound.Validate() != nil || !e.Policy.valid() || len(e.Password) == 0 {
			v.Close()
			for _, se := range c.Entries {
				clear(se.Password)
			}
			return nil, fmt.Errorf("%w: its entry %q is not one siphon writes", ErrNotAVault, name)
		}
		v.entries[name] = e
	}
	return v, nil
}

func (k kdf) derive(passphrase []byte) []byte {
	return argon2.IDKey(passphrase, k.Salt, k.Time, k.Memory, k.Threads, chacha20poly1305.KeySize)
}

// Seal returns the vault as it is stored, with a new nonce. The salt and
// cost stay, so a key from [Vault.Key] keeps opening it.
func (v *Vault) Seal() ([]byte, error) {
	aead, err := chacha20poly1305.NewX(v.key)
	if err != nil {
		return nil, err
	}
	ad, err := json.Marshal(v.header)
	if err != nil {
		return nil, err
	}
	c := contents{Entries: make(map[string]stored, len(v.entries))}
	for name, e := range v.entries {
		c.Entries[name] = stored(e)
	}
	plain, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	defer clear(plain)
	nonce := make([]byte, chacha20poly1305.NonceSizeX)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out, err := json.MarshalIndent(file{header: v.header, Nonce: nonce, Data: aead.Seal(nil, nonce, plain, ad)}, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

// Key returns a copy of the vault's key, for [OpenKey].
func (v *Vault) Key() []byte { return append([]byte(nil), v.key...) }

// Get returns the entry called name, with a copy of its password that the
// caller owns (and should clear when done).
func (v *Vault) Get(name string) (Entry, bool) {
	e, ok := v.entries[name]
	if !ok {
		return Entry{}, false
	}
	e.Password = append([]byte(nil), e.Password...)
	return e, true
}

// Set stores e under name, with a copy of its password. It replaces what
// was there, and clears the old password.
func (v *Vault) Set(name string, e Entry) error {
	if err := CheckName(name); err != nil {
		return err
	}
	if len(e.Password) == 0 {
		return errors.New("an entry needs a password")
	}
	if err := e.Bound.Validate(); err != nil {
		return err
	}
	if !e.Policy.valid() {
		return fmt.Errorf("%d is not a policy", e.Policy)
	}
	if old, ok := v.entries[name]; ok {
		clear(old.Password)
	}
	e.Password = append([]byte(nil), e.Password...)
	v.entries[name] = e
	return nil
}

// Remove deletes the entry called name, and reports whether there was one.
func (v *Vault) Remove(name string) bool {
	e, ok := v.entries[name]
	if ok {
		clear(e.Password)
	}
	delete(v.entries, name)
	return ok
}

// Names returns the names of the entries, sorted.
func (v *Vault) Names() []string {
	names := make([]string, 0, len(v.entries))
	for name := range v.entries {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Infos describes every entry without its password, sorted by name.
func (v *Vault) Infos() []Info {
	out := make([]Info, 0, len(v.entries))
	for _, name := range v.Names() {
		e := v.entries[name]
		out = append(out, Info{Name: name, Bound: e.Bound, Policy: e.Policy})
	}
	return out
}

// Close forgets the key and the passwords, as far as Go lets it: their
// bytes are overwritten, and the entries dropped. The vault is of no use
// afterwards.
func (v *Vault) Close() {
	clear(v.key)
	clearEntries(v.entries)
	v.entries = map[string]Entry{}
}

func clearEntries(entries map[string]Entry) {
	for _, e := range entries {
		clear(e.Password)
	}
}

// CheckName reports whether name can name an entry: something printable
// with no spaces, as a connection's name is.
func CheckName(name string) error {
	if name == "" {
		return errors.New("an entry needs a name")
	}
	if len(name) > 128 || strings.IndexFunc(name, func(r rune) bool { return unicode.IsSpace(r) || !unicode.IsPrint(r) }) >= 0 {
		return fmt.Errorf("%q cannot name an entry: use letters, digits and punctuation, without spaces", name)
	}
	return nil
}
