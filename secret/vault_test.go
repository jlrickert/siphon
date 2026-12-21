package secret_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/secret"
	"github.com/stretchr/testify/require"
)

// cheap keeps the tests fast; the format is the same.
var cheap = secret.Params{Time: 1, Memory: 64, Threads: 1}

var passphrase = []byte("correct horse")

var (
	prodBinding = secret.Binding{Kind: engine.MariaDB, Host: "db.example", Port: 3306, User: "app",
		SSH: secret.Route{Host: "bastion", Port: 22, User: "deploy"}}
	devBinding = secret.Binding{Kind: engine.PostgreSQL, Host: "localhost", Port: 5432, User: "dev"}
)

func sealed(t *testing.T, pass []byte, entries map[string]secret.Entry) []byte {
	t.Helper()
	v, err := secret.New(pass, cheap)
	require.NoError(t, err)
	for name, e := range entries {
		require.NoError(t, v.Set(name, e))
	}
	data, err := v.Seal()
	require.NoError(t, err)
	return data
}

func TestVault_RoundTrip(t *testing.T) {
	t.Parallel()
	data := sealed(t, passphrase, map[string]secret.Entry{
		"prod": {Bound: prodBinding, Password: []byte("p4ss")},
		"dev":  {Bound: devBinding, Password: []byte("devpass"), Policy: secret.PolicyAllow},
	})
	for _, plain := range []string{"p4ss", "prod", "db.example", "bastion", "allow"} {
		require.NotContains(t, string(data), plain)
	}
	require.Contains(t, string(data), `"siphon_vault": 2`)

	v, err := secret.Open(data, passphrase)
	require.NoError(t, err)
	require.Equal(t, []string{"dev", "prod"}, v.Names())
	e, ok := v.Get("prod")
	require.True(t, ok)
	require.Equal(t, secret.Entry{Bound: prodBinding, Password: []byte("p4ss"), Policy: secret.PolicyAsk}, e)
	require.Equal(t, []secret.Info{
		{Name: "dev", Bound: devBinding, Policy: secret.PolicyAllow},
		{Name: "prod", Bound: prodBinding, Policy: secret.PolicyAsk},
	}, v.Infos())

	// A changed vault opens with the key of the old one, and its nonce is
	// new every time.
	require.True(t, v.Remove("dev"))
	require.False(t, v.Remove("dev"))
	again, err := v.Seal()
	require.NoError(t, err)
	require.NotEqual(t, data, again)
	reopened, err := secret.OpenKey(again, v.Key())
	require.NoError(t, err)
	require.Equal(t, []string{"prod"}, reopened.Names())
}

// Passwords go in and come out as copies: what the caller does with its
// slice changes nothing in the vault.
func TestVault_PasswordsAreCopied(t *testing.T) {
	t.Parallel()
	v, err := secret.New(passphrase, cheap)
	require.NoError(t, err)
	in := []byte("p4ss")
	require.NoError(t, v.Set("prod", secret.Entry{Bound: prodBinding, Password: in}))
	clear(in)
	out, _ := v.Get("prod")
	require.Equal(t, []byte("p4ss"), out.Password)
	clear(out.Password)
	again, _ := v.Get("prod")
	require.Equal(t, []byte("p4ss"), again.Password)
}

func TestVault_CloseClearsKeyAndPasswords(t *testing.T) {
	t.Parallel()
	v, err := secret.New(passphrase, cheap)
	require.NoError(t, err)
	require.NoError(t, v.Set("prod", secret.Entry{Bound: prodBinding, Password: []byte("p4ss")}))
	v.Close()
	require.Empty(t, v.Names())
	require.Equal(t, make([]byte, 32), v.Key())
}

func TestVault_WrongPassphrase(t *testing.T) {
	t.Parallel()
	data := sealed(t, passphrase, map[string]secret.Entry{"prod": {Bound: prodBinding, Password: []byte("p4ss")}})
	_, err := secret.Open(data, []byte("battery staple"))
	require.ErrorIs(t, err, secret.ErrWrongPassphrase)

	other, err := secret.New([]byte("battery staple"), cheap)
	require.NoError(t, err)
	_, err = secret.OpenKey(data, other.Key())
	require.ErrorIs(t, err, secret.ErrWrongPassphrase)
}

func TestVault_Tampering(t *testing.T) {
	t.Parallel()
	data := sealed(t, passphrase, map[string]secret.Entry{"prod": {Bound: prodBinding, Password: []byte("p4ss")}})

	change := func(edit func(map[string]any)) []byte {
		var f map[string]any
		require.NoError(t, json.Unmarshal(data, &f))
		edit(f)
		out, err := json.Marshal(f)
		require.NoError(t, err)
		return out
	}
	for name, tampered := range map[string][]byte{
		"ciphertext": change(func(f map[string]any) {
			b, err := base64.StdEncoding.DecodeString(f["data"].(string))
			require.NoError(t, err)
			b[3] ^= 1
			f["data"] = b
		}),
		"cost": change(func(f map[string]any) { f["kdf"].(map[string]any)["time"] = 2 }),
		"salt": change(func(f map[string]any) { f["kdf"].(map[string]any)["salt"] = "AAAAAAAAAAAAAAAAAAAAAAAAAAAA" }),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := secret.Open(tampered, passphrase)
			require.ErrorIs(t, err, secret.ErrWrongPassphrase)
		})
	}

	for _, junk := range [][]byte{nil, []byte("{}"), []byte("password: x"), bytes.Repeat([]byte("a"), 10)} {
		_, err := secret.Open(junk, passphrase)
		require.ErrorIs(t, err, secret.ErrNotAVault)
	}
	_, err := secret.Open([]byte(`{"siphon_vault":3}`), []byte("x"))
	require.ErrorContains(t, err, "format 3")
}

// A vault of format 1 has entries bound to nothing: it is refused, and the
// error says what to do.
func TestVault_RefusesFormat1(t *testing.T) {
	t.Parallel()
	_, err := secret.Open([]byte(`{"siphon_vault":1,"kdf":{"name":"argon2id","salt":"AAAAAAAAAAAAAAAAAAAAAA==","time":1,"memory":64,"threads":1},"nonce":"","data":""}`), passphrase)
	require.ErrorIs(t, err, secret.ErrNotAVault)
	require.ErrorContains(t, err, "format 1")
	require.ErrorContains(t, err, "set each password again")
}

// The cost a file asks for is bounded, so a file cannot make opening it
// take all the memory there is.
func TestVault_BoundsTheCost(t *testing.T) {
	t.Parallel()
	for name, kdf := range map[string]string{
		"memory":       `{"name":"argon2id","salt":"AAAAAAAAAAAAAAAAAAAAAA==","time":1,"memory":4294967295,"threads":1}`,
		"time":         `{"name":"argon2id","salt":"AAAAAAAAAAAAAAAAAAAAAA==","time":100000,"memory":64,"threads":1}`,
		"threads":      `{"name":"argon2id","salt":"AAAAAAAAAAAAAAAAAAAAAA==","time":1,"memory":8192,"threads":255}`,
		"no time":      `{"name":"argon2id","salt":"AAAAAAAAAAAAAAAAAAAAAA==","time":0,"memory":64,"threads":1}`,
		"short salt":   `{"name":"argon2id","salt":"AAAA","time":1,"memory":64,"threads":1}`,
		"another kdf":  `{"name":"scrypt","salt":"AAAAAAAAAAAAAAAAAAAAAA==","time":1,"memory":64,"threads":1}`,
		"tiny memory":  `{"name":"argon2id","salt":"AAAAAAAAAAAAAAAAAAAAAA==","time":1,"memory":4,"threads":1}`,
		"zero threads": `{"name":"argon2id","salt":"AAAAAAAAAAAAAAAAAAAAAA==","time":1,"memory":64,"threads":0}`,
	} {
		t.Run(name, func(t *testing.T) {
			data := fmt.Sprintf(`{"siphon_vault":2,"kdf":%s,"nonce":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA","data":"AAAAAAAAAAAAAAAAAAAAAA=="}`, kdf)
			_, err := secret.Open([]byte(data), passphrase)
			require.ErrorIs(t, err, secret.ErrNotAVault)
		})
	}
	_, err := secret.New(passphrase, secret.Params{Time: 1, Memory: 1 << 30, Threads: 1})
	require.ErrorIs(t, err, secret.ErrNotAVault)
}

func TestVault_Rules(t *testing.T) {
	t.Parallel()
	_, err := secret.New(nil, cheap)
	require.Error(t, err)

	v, err := secret.New([]byte("x"), cheap)
	require.NoError(t, err)
	p := []byte("p")
	require.Error(t, v.Set("", secret.Entry{Bound: prodBinding, Password: p}))
	require.Error(t, v.Set("has space", secret.Entry{Bound: prodBinding, Password: p}))
	require.Error(t, v.Set("prod", secret.Entry{Bound: prodBinding}))
	require.Error(t, v.Set("prod", secret.Entry{Password: p}), "an entry is bound")
	require.Error(t, v.Set("prod", secret.Entry{Bound: prodBinding, Password: p, Policy: 9}))
	require.NoError(t, v.Set("prod:shop", secret.Entry{Bound: prodBinding, Password: p}))
}

func TestPolicy(t *testing.T) {
	t.Parallel()
	var zero secret.Policy
	require.Equal(t, secret.PolicyAsk, zero, "the zero value asks every time")
	for _, p := range []secret.Policy{secret.PolicyAsk, secret.PolicyOnce, secret.PolicyAllow} {
		text, err := p.MarshalText()
		require.NoError(t, err)
		var back secret.Policy
		require.NoError(t, back.UnmarshalText(text))
		require.Equal(t, p, back)
	}
	require.Equal(t, "once", secret.PolicyOnce.String())
	_, err := secret.ParsePolicy("sometimes")
	require.ErrorContains(t, err, "use ask, once or allow")
}

func TestEntry_NeverPrintsItsPassword(t *testing.T) {
	t.Parallel()
	e := secret.Entry{Bound: prodBinding, Password: []byte("hunter2")}
	for _, text := range []string{fmt.Sprint(e), fmt.Sprintf("%+v", e), fmt.Sprintf("%#v", e), fmt.Sprintf("%v", []secret.Entry{e})} {
		require.NotContains(t, text, "hunter2")
		require.NotContains(t, text, "104") // 'h', as a byte slice would print
	}
}

func TestEntry_LeavesItsPasswordOutOfJSON(t *testing.T) {
	t.Parallel()
	e := secret.Entry{Bound: prodBinding, Password: []byte("hunter2"), Policy: secret.PolicyOnce}
	for _, v := range []any{e, &e, []secret.Entry{e}, map[string]secret.Entry{"prod": e}} {
		out, err := json.Marshal(v)
		require.NoError(t, err)
		require.NotContains(t, string(out), "hunter2")
		require.NotContains(t, string(out), "aHVudGVyMg") // base64 of it
		require.NotContains(t, string(out), "password")
	}

	// The sealed vault still holds it, and opens with it.
	data := sealed(t, passphrase, map[string]secret.Entry{"prod": e})
	v, err := secret.Open(data, passphrase)
	require.NoError(t, err)
	defer v.Close()
	got, ok := v.Get("prod")
	require.True(t, ok)
	require.Equal(t, []byte("hunter2"), got.Password)
}
