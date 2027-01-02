package siphon

import (
	"context"
	"testing"

	"github.com/jlrickert/siphon/archive"
	"github.com/jlrickert/siphon/engine"
	"github.com/stretchr/testify/require"
)

// refusing is a session whose server refuses what it was made with.
type refusing struct {
	engine.Session
	found  []engine.Obstacle
	broken []engine.BrokenView
}

func (r refusing) CheckLoad(context.Context, engine.Session, engine.Spec) ([]engine.Obstacle, error) {
	return r.found, nil
}

func (r refusing) BrokenViews(context.Context, []engine.Object) ([]engine.BrokenView, error) {
	return r.broken, nil
}

func TestObstacles(t *testing.T) {
	t.Parallel()
	blocks := engine.Obstacle{Notice: engine.Notice{Code: "log", Text: "change a setting"}, Blocks: true}
	said := engine.Obstacle{Notice: engine.Notice{Code: "word", Text: "p will not load"}}
	session := refusing{found: []engine.Obstacle{said, blocks}}

	d := &destination{session: session}
	_, err := d.obstacles(t.Context(), nil, engine.Spec{}, false)
	require.ErrorIs(t, err, ErrWouldRefuse)
	require.ErrorContains(t, err, "change a setting")

	// A database still to be made is asked about through its server, and who
	// carries on after errors is only told.
	d = &destination{server: session}
	notices, err := d.obstacles(t.Context(), nil, engine.Spec{}, true)
	require.NoError(t, err)
	require.Equal(t, []engine.Notice{said.Notice, blocks.Notice}, notices)

	d = &destination{session: refusing{found: []engine.Obstacle{said}}}
	notices, err = d.obstacles(t.Context(), nil, engine.Spec{}, false)
	require.NoError(t, err)
	require.Equal(t, []engine.Notice{said.Notice}, notices)

	// An engine that cannot tell, and a file that is not there yet.
	for _, d := range []*destination{{session: struct{ engine.Session }{}}, {}} {
		notices, err = d.obstacles(t.Context(), nil, engine.Spec{}, false)
		require.NoError(t, err)
		require.Empty(t, notices)
	}
}

func TestLeaveBroken(t *testing.T) {
	t.Parallel()
	a, b := engine.Object{Name: "a"}, engine.Object{Name: "b"}
	spec := engine.Spec{Views: []engine.Object{a, b}}
	notices, err := leaveBroken(t.Context(), refusing{broken: []engine.BrokenView{{Object: a, Why: "its owner is gone"}}}, &spec)
	require.NoError(t, err)
	require.Equal(t, []engine.Object{b}, spec.Views)
	require.Len(t, notices, 1)
	require.Equal(t, "a", notices[0].Subject)
	require.Contains(t, notices[0].Text, "a (its owner is gone)")
}

func TestUnitSpec(t *testing.T) {
	t.Parallel()
	on := engine.Object{Name: "orders"}
	spec := unitSpec([]archive.Unit{
		{Covers: engine.Coverage{Kind: engine.CoverTable, Table: on}},
		{Covers: engine.Coverage{Kind: engine.CoverTriggers, Table: on}},
		{Covers: engine.Coverage{Kind: engine.CoverRoutines}},
	})
	require.Equal(t, engine.Spec{Triggers: []engine.Trigger{{Table: on}}, Routines: []engine.Routine{{}}}, spec)
}
