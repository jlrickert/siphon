//go:build integration

package postgres_test

import (
	"testing"
	"time"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/engine/postgres"
	"github.com/jlrickert/siphon/internal/conformance"
)

// TestConformance runs the cases every engine passes, from pg-src (the
// newest release) to pg-dst (an older one), through the direct connector.
// Each case has databases of its own.
func TestConformance(t *testing.T) {
	conformance.Run(t, conformance.Harness{
		Client: newClient(t), Engine: postgres.New(),
		DumpNeedle:  "CREATE TABLE public.orders",
		TablesAlone: true,
		Timeout:     3 * time.Minute,
		Seeded: func(t *testing.T) engine.Target {
			return newDatabase(t, srcHost, conformance.Name(t, "src"), "shop")
		},
		Empty: func(t *testing.T) engine.Target {
			return newDatabase(t, dstHost, conformance.Name(t, "dst"))
		},
		Missing: func(t *testing.T) engine.Target {
			name := conformance.Name(t, "new")
			dropDatabase(t, dstHost, name)
			t.Cleanup(func() { dropDatabase(t, dstHost, name) })
			return server(dstHost, name)
		},
	})
}
