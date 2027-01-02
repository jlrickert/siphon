package conformance_test

import (
	"os"
	"testing"

	"github.com/jlrickert/cli-toolkit/sandbox"
	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/connect"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/conformance"
	"github.com/jlrickert/siphon/internal/fakeengine"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	fakeengine.RunToolIfAsked()
	os.Exit(m.Run())
}

const password = "conformance-secret"

func TestConformance_FakeServer(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	rt := sb.Runtime()
	server, err := fakeengine.StartServer(fakeengine.ServerOptions{Password: password})
	require.NoError(t, err)
	t.Cleanup(func() { _ = server.Close() })

	e := fakeengine.New(fakeengine.Options{})
	client, err := siphon.New(siphon.Options{
		Runtime: rt, Engines: []engine.Engine{e}, Connector: connect.Direct(rt), LookPath: fakeengine.LookPath, Identities: conformance.Identities,
	})
	require.NoError(t, err)
	target := func(name string) engine.Target {
		return engine.Target{
			Name: name, Kind: fakeengine.Kind, Address: server.Address(), User: "app", Database: name,
			Credential: engine.Password{Value: password},
		}
	}
	conformance.Run(t, conformance.Harness{
		Client: client, Engine: e, DumpNeedle: `"op":"create-table","table":{"name":"orders"`,
		Seeded: func(t *testing.T) engine.Target {
			name := conformance.Name(t, "src")
			server.Put(name, fakeengine.Shop())
			return target(name)
		},
		Empty: func(t *testing.T) engine.Target {
			name := conformance.Name(t, "dst")
			server.Put(name, fakeengine.NewDB())
			return target(name)
		},
		Missing: func(t *testing.T) engine.Target { return target(conformance.Name(t, "new")) },
	})
}

func TestConformance_FakeFiles(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	rt := sb.Runtime()
	e := fakeengine.New(fakeengine.Options{Files: true, NoDefiners: true, NoSnapshot: true})
	client, err := siphon.New(siphon.Options{
		Runtime: rt, Engines: []engine.Engine{e}, Connector: connect.Direct(rt), LookPath: fakeengine.LookPath, Identities: conformance.Identities,
	})
	require.NoError(t, err)
	file := func(t *testing.T, name string, db *fakeengine.DB) engine.Target {
		path := "/data/" + conformance.Name(t, name) + ".fake"
		if db != nil {
			host, err := rt.HostPath(path)
			require.NoError(t, err)
			require.NoError(t, fakeengine.WriteFile(host, db))
		}
		return engine.Target{Name: name, Kind: fakeengine.FileKind, Address: engine.Address{Path: path}}
	}
	conformance.Run(t, conformance.Harness{
		Client: client, Engine: e, DumpNeedle: `"op":"create-table","table":{"name":"orders"`,
		Seeded:  func(t *testing.T) engine.Target { return file(t, "src", fakeengine.Shop()) },
		Empty:   func(t *testing.T) engine.Target { return file(t, "dst", fakeengine.NewDB()) },
		Missing: func(t *testing.T) engine.Target { return file(t, "new", nil) },
	})
}
