package ops_test

import (
	"path/filepath"
	"testing"

	"filippo.io/age"
	"github.com/jlrickert/siphon/internal/fakeengine"
	"github.com/jlrickert/siphon/internal/ops"
	"github.com/stretchr/testify/require"
)

func newKey(t *testing.T) *age.HybridIdentity {
	t.Helper()
	id, err := age.GenerateHybridIdentity()
	require.NoError(t, err)
	return id
}

func (h *harness) backup(t *testing.T, req ops.BackupRequest) *ops.BackupResult {
	t.Helper()
	req.From = "dev:shop"
	r, err := h.Backup(ctx(t), req, nil)
	require.NoError(t, err)
	return r
}

// requireOpens reads a backup in every way there is.
func (h *harness) requireOpens(t *testing.T, name string, key ops.Unlock) {
	t.Helper()
	_, err := h.BackupVerify(ctx(t), ops.BackupVerifyRequest{Backup: name, Unlock: key})
	require.NoError(t, err)
	_, err = h.BackupExtract(ctx(t), ops.BackupExtractRequest{Backup: name, Output: name + ".sql", Unlock: key}, nil)
	require.NoError(t, err)
	require.Contains(t, h.Read(name+".sql"), "create-table")
	h.Server.Put("restored", fakeengine.NewDB())
	_, err = h.Restore(ctx(t), ops.RestoreRequest{From: name, To: "dst:restored", Unlock: key}, nil)
	require.NoError(t, err)
}

func (h *harness) requireRefused(t *testing.T, name string, key ops.Unlock, code ops.Code) {
	t.Helper()
	_, err := h.BackupVerify(ctx(t), ops.BackupVerifyRequest{Backup: name, Unlock: key})
	requireCode(t, err, code)
	_, err = h.BackupExtract(ctx(t), ops.BackupExtractRequest{Backup: name, Output: "x.sql", Unlock: key}, nil)
	requireCode(t, err, code)
	_, err = h.Restore(ctx(t), ops.RestoreRequest{From: name, To: "dst:new", CreateDatabase: true, Unlock: key}, nil)
	requireCode(t, err, code)
	_, err = h.Runtime.Stat("x.sql", false)
	require.Error(t, err, "nothing is written")
}

func TestBackup_Encrypted(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.Server.Put("shop", fakeengine.Shop())
	mine, laptop, other := newKey(t), newKey(t), newKey(t)
	h.Write("keys/mine.txt", "# mine\n"+mine.String()+"\n")
	h.Write("keys/other.txt", other.String())
	h.Write("keys/recipients.txt", "# laptop\n"+laptop.Recipient().String()+"\n\n")

	h.Configure("encrypt_for: [" + mine.Recipient().String() + ", keys/recipients.txt]\n")
	r := h.backup(t, ops.BackupRequest{Name: "one"})
	require.True(t, r.Encrypted)
	require.True(t, r.Backup.Encrypted)
	dry, err := h.Backup(ctx(t), ops.BackupRequest{From: "dev:shop", DryRun: true}, nil)
	require.NoError(t, err)
	require.True(t, dry.Encrypted)

	h.requireRefused(t, "one", ops.Unlock{}, ops.CodeNeedsKey)
	_, err = h.BackupVerify(ctx(t), ops.BackupVerifyRequest{Backup: "one"})
	require.ErrorContains(t, err, "--identity FILE")
	h.requireRefused(t, "one", ops.Unlock{Identity: "keys/other.txt"}, ops.CodeWrongKey)
	h.requireRefused(t, "one", ops.Unlock{Identity: "keys/none.txt"}, ops.CodeNoIdentity)
	h.requireRefused(t, "one", ops.Unlock{Identity: "keys/recipients.txt"}, ops.CodeNoIdentity)
	h.requireOpens(t, "one", ops.Unlock{Identity: "keys/mine.txt"})

	// What the request says is instead of the configuration's.
	require.True(t, h.backup(t, ops.BackupRequest{Name: "others", EncryptFor: []string{other.Recipient().String()}}).Encrypted)
	h.requireRefused(t, "others", ops.Unlock{Identity: "keys/mine.txt"}, ops.CodeWrongKey)
	h.requireOpens(t, "others", ops.Unlock{Identity: "keys/other.txt"})
	require.False(t, h.backup(t, ops.BackupRequest{Name: "plain", NoEncrypt: true}).Encrypted)
	h.requireOpens(t, "plain", ops.Unlock{})
	h.requireOpens(t, "plain", ops.Unlock{Identity: "keys/none.txt"}) // not needed, and not read

	// The list shows what it cannot read, and completion names it.
	h.Write(filepath.Join(h.Paths.DataRoot, "backups", "junk", "manifest.json"), "{")
	states := func(key ops.Unlock) map[string]string {
		list, err := h.BackupList(ctx(t), ops.BackupListRequest{Unlock: key})
		require.NoError(t, err)
		out := map[string]string{}
		for _, b := range list.Backups {
			out[b.Name] = b.State
			require.Equal(t, b.State == "", b.Problem == "")
		}
		return out
	}
	require.Equal(t, map[string]string{"one": "locked", "others": "locked", "plain": "", "junk": "damaged"}, states(ops.Unlock{}))
	require.Equal(t, map[string]string{"one": "", "others": "locked", "plain": "", "junk": "damaged"}, states(ops.Unlock{Identity: "keys/mine.txt"}))
	require.Equal(t, map[string]string{"one": "locked", "others": "locked", "plain": "", "junk": "damaged"}, states(ops.Unlock{Identity: "keys/none.txt"}))
	require.ElementsMatch(t, []string{"one", "others", "plain", "junk"}, h.BackupNames(ctx(t)))

	for name, req := range map[string]ops.BackupRequest{
		"both":               {NoEncrypt: true, EncryptFor: []string{"keys/recipients.txt"}},
		"private":            {EncryptFor: []string{mine.String()}},
		"in a file":          {EncryptFor: []string{"keys/mine.txt"}},
		"damaged":            {EncryptFor: []string{"age1nonsense"}},
		"none in it":         {EncryptFor: []string{h.Paths.UserConfig()}},
		"cannot be together": {EncryptFor: []string{mine.Recipient().String(), "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p"}},
	} {
		req.From, req.Name = "dev:shop", "refused"
		_, err := h.Backup(ctx(t), req, nil)
		requireCode(t, err, ops.CodeInvalid)
		require.NotContains(t, err.Error(), mine.String()[20:], name)
	}
	_, err = h.Backup(ctx(t), ops.BackupRequest{From: "dev:shop", EncryptFor: []string{"keys/none.txt"}}, nil)
	requireCode(t, err, ops.CodeNotFound)
}

func TestBackup_WhereThePrivateKeyIs(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.Server.Put("shop", fakeengine.Shop())
	key := newKey(t)
	h.Write("keys/mine.txt", key.String())
	h.backup(t, ops.BackupRequest{Name: "one", EncryptFor: []string{key.Recipient().String()}})
	host, err := h.Runtime.HostPath("keys/mine.txt")
	require.NoError(t, err)
	require.NoError(t, h.Runtime.Set("PATH", "/usr/bin:/bin"))

	for _, config := range []string{"identity_file: keys/mine.txt", "identity_env: BACKUP_KEY", "identity_command: [cat, " + host + "]"} {
		require.NoError(t, h.Runtime.Set("BACKUP_KEY", key.String()))
		h.Configure(config + "\n")
		h.requireOpens(t, "one", ops.Unlock{})
	}
	require.NoError(t, h.Runtime.Set("BACKUP_KEY", ""))
	for _, config := range []string{"identity_file: keys/none.txt", "identity_env: BACKUP_KEY", "identity_command: [no-such-program]", "identity_command: [false]", "identity_command: [echo, " + key.String()[:40] + "]"} {
		h.Configure(config + "\n")
		h.requireRefused(t, "one", ops.Unlock{}, ops.CodeNoIdentity)
		_, err := h.BackupVerify(ctx(t), ops.BackupVerifyRequest{Backup: "one"})
		require.NotContains(t, err.Error(), key.String()[20:40])
		require.NotContains(t, err.Error(), "--identity FILE")
	}
}

// What a transfer replaces is backed up encrypted, too.
func TestTransfer_EncryptsItsRecoveryBackup(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.Server.Put("shop", fakeengine.Shop())
	h.Server.Put("copy", fakeengine.Shop())
	key := newKey(t)
	h.Write("mine.txt", key.String())
	h.Configure("encrypt_for: [" + key.Recipient().String() + "]\nidentity_file: mine.txt\n")
	r, err := h.Transfer(ctx(t), ops.TransferRequest{From: "dev:shop", To: "dst:copy", BackupFirst: true}, nil)
	require.NoError(t, err)
	require.True(t, r.Recovery.Taken)
	v, err := h.BackupVerify(ctx(t), ops.BackupVerifyRequest{Backup: filepath.Base(r.Recovery.Dir)})
	require.NoError(t, err)
	require.True(t, v.Encrypted)
}
