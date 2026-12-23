package siphon_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/fakeengine"
	"github.com/stretchr/testify/require"
)

var errProtected = errors.New("protected")

// refuse is a guard that refuses table, and records what it was asked.
func refuse(table string, asked *[]string) siphon.Guard {
	return func(tables []siphon.GuardedTable) error {
		*asked = nil
		for _, t := range tables {
			*asked = append(*asked, t.String())
		}
		if slices.Contains(*asked, table) {
			return errProtected
		}
		return nil
	}
}

func TestGuard(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.server.Put("shop", fakeengine.Shop())
	ctx := context.Background()
	from := s.target("src", "shop")
	var asked []string
	guard := refuse("customers", &asked)
	others := siphon.Objects{Exclude: []string{"customers"}}

	transfer := func(sel siphon.Selection) error {
		job, err := s.client.PrepareTransfer(ctx, siphon.TransferRequest{
			From: from, To: siphon.ToDatabase{Target: s.target("dst", "copy"), CreateDatabase: true}, Selection: sel, Guard: guard,
		})
		if err == nil {
			require.NoError(t, job.Close())
		}
		return err
	}
	require.ErrorIs(t, transfer(nil), errProtected)
	require.ElementsMatch(t, fakeengine.ShopTables, asked)
	require.ErrorIs(t, transfer(siphon.Objects{Tables: []string{"c*"}}), errProtected, "a pattern is judged by what it matches")
	require.NoError(t, transfer(others))
	require.NotContains(t, asked, "customers")

	_, err := s.client.PrepareBackup(ctx, siphon.BackupRequest{From: from, Dir: "/backups/no", Guard: guard})
	require.ErrorIs(t, err, errProtected)

	// A backup taken whole is judged again when it is restored.
	s.backup(t, siphon.BackupRequest{From: from, Dir: "/backups/whole"})
	s.server.Put("empty", nil)
	restore := func(sel siphon.Selection) error {
		job, err := s.client.PrepareRestore(ctx, siphon.RestoreRequest{
			Dir: "/backups/whole", To: s.target("dst", "empty"), Selection: sel, Guard: guard,
		})
		if err == nil {
			require.NoError(t, job.Close())
		}
		return err
	}
	require.ErrorIs(t, restore(nil), errProtected)
	require.NoError(t, restore(others))
	require.NotContains(t, asked, "customers")

	// A snapshot is one unit that holds every table.
	s.backup(t, siphon.BackupRequest{From: from, Dir: "/backups/snapshot", Read: engine.Snapshot{}})
	_, err = s.client.PrepareRestore(ctx, siphon.RestoreRequest{Dir: "/backups/snapshot", To: s.target("dst", "empty"), Guard: guard})
	require.ErrorIs(t, err, errProtected)
}

func TestPatterns(t *testing.T) {
	t.Parallel()
	p, err := siphon.CompilePatterns([]string{"users", "pay_*", "/^log_/", "audit.trail"})
	require.NoError(t, err)
	for object, want := range map[engine.Object]string{
		{Name: "users"}:                    "users",
		{Schema: "crm", Name: "users"}:     "users",
		{Name: "pay_2026"}:                 "pay_*",
		{Name: "log_in"}:                   "/^log_/",
		{Schema: "audit", Name: "trail"}:   "audit.trail",
		{Schema: "audit", Name: "changes"}: "",
		{Name: "trail"}:                    "",
	} {
		got, ok := p.Match(object)
		require.Equal(t, want, got, object.String())
		require.Equal(t, want != "", ok)
	}
	_, err = siphon.CompilePatterns([]string{"/(/"})
	require.ErrorIs(t, err, siphon.ErrInvalidRequest)
}
