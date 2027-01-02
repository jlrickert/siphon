package siphon

import (
	"io"
	"testing"

	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/stretchr/testify/require"

	"github.com/jlrickert/siphon/archive"
	"github.com/jlrickert/siphon/engine"
)

func TestReadUnit_Bounded(t *testing.T) {
	t.Parallel()
	rt, err := toolkit.NewRuntime()
	require.NoError(t, err)
	dir := t.TempDir() + "/b"
	require.NoError(t, archive.Create(rt, dir))
	w, err := archive.CreateUnit(rt, dir, 1, archive.Unit{Phase: "pre", Covers: engine.Coverage{Kind: engine.CoverAll}}, archive.Zstd)
	require.NoError(t, err)
	_, err = io.WriteString(w, "SELECT 1;")
	require.NoError(t, err)
	require.NoError(t, w.Close())
	m := &archive.Manifest{Compression: archive.Zstd, Units: []archive.Unit{w.Entry()}}
	sql, err := readUnit(rt, dir, m, m.Units[0], nil, 9)
	require.NoError(t, err)
	require.Equal(t, "SELECT 1;", string(sql))
	_, err = readUnit(rt, dir, m, m.Units[0], nil, 8)
	require.ErrorIs(t, err, ErrRestoreWhole)
}
