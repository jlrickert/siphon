package scope

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/jlrickert/cli-toolkit/sandbox"
	"github.com/jlrickert/siphon/engine"
	"github.com/stretchr/testify/require"
)

type recorder struct{ closed []string }

type link struct {
	engine.Link
	name string
	r    *recorder
}

func (l link) Dial(context.Context) (net.Conn, error) { return nil, errors.New("no") }
func (l link) Close() error                           { l.r.closed = append(l.r.closed, l.name); return nil }

type connector struct{ r *recorder }

func (c connector) Connect(_ context.Context, t engine.Target, _ engine.Need) (engine.Link, error) {
	if t.Name == "broken" {
		return nil, errors.New("refused")
	}
	return link{name: "link " + t.Name, r: c.r}, nil
}

type session struct {
	engine.Session
	name string
	r    *recorder
}

func (s session) Close() error {
	s.r.closed = append(s.r.closed, s.name)
	if s.name == "session b" {
		return errors.New("b would not close")
	}
	return nil
}

type fakeEngine struct {
	engine.Engine
	r *recorder
}

func (e fakeEngine) Open(_ context.Context, l engine.Link, database string) (engine.Session, error) {
	return session{name: "session " + database, r: e.r}, nil
}

func TestScope_ClosesInReverseOrder(t *testing.T) {
	t.Parallel()
	r := &recorder{}
	s := &Scope{}
	ctx := context.Background()

	la, err := s.Link(ctx, connector{r}, engine.Target{Name: "a"}, engine.Need{})
	require.NoError(t, err)
	_, err = s.Session(ctx, fakeEngine{r: r}, la, "a")
	require.NoError(t, err)
	lb, err := s.Link(ctx, connector{r}, engine.Target{Name: "b"}, engine.Need{})
	require.NoError(t, err)
	_, err = s.Session(ctx, fakeEngine{r: r}, lb, "b")
	require.NoError(t, err)
	_, err = s.Link(ctx, connector{r}, engine.Target{Name: "broken"}, engine.Need{})
	require.ErrorContains(t, err, "refused")

	// Everything is closed even when something fails to.
	require.ErrorContains(t, s.Close(), "b would not close")
	require.Equal(t, []string{"session b", "link b", "session a", "link a"}, r.closed)
	require.NoError(t, s.Close(), "closing again does nothing")

	_, err = s.Link(ctx, connector{r}, engine.Target{Name: "c"}, engine.Need{})
	require.ErrorIs(t, err, ErrClosed)
	closedLate := false
	require.ErrorIs(t, s.Add(func() error { closedLate = true; return nil }), ErrClosed)
	require.True(t, closedLate, "what is added to a closed scope is closed at once")
}

func TestMakePrivateDir(t *testing.T) {
	t.Parallel()
	rt := sandbox.NewSandbox(t, nil).Runtime()
	dir, err := MakePrivateDir(rt)
	require.NoError(t, err)
	info, err := rt.Stat(dir, false)
	require.NoError(t, err)
	require.Equal(t, "drwx------", info.Mode().String())
	again, err := MakePrivateDir(rt)
	require.NoError(t, err)
	require.NotEqual(t, dir, again)
}
