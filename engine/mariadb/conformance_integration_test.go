//go:build integration

package mariadb_test

import (
	"testing"
	"time"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/engine/mariadb"
	"github.com/jlrickert/siphon/internal/conformance"
)

// The shared cases, from maria-src to maria-dst: each case's source is a
// database of its own holding the shop, its destination another.
//
//	stack/stack.sh run go test -race -tags integration -count=1 ./engine/mariadb/...
func TestConformance(t *testing.T) {
	t.Parallel()
	conformance.Run(t, conformance.Harness{
		Client: newClient(t), Engine: mariadb.New(),
		DumpNeedle: "CREATE TABLE `orders`",
		Timeout:    3 * time.Minute,
		Seeded: func(t *testing.T) engine.Target {
			return target(source, srcServer.database(t, "src", "shop"))
		},
		Empty: func(t *testing.T) engine.Target {
			return target(destination, dstServer.database(t, "dst"))
		},
		Missing: func(t *testing.T) engine.Target {
			name := conformance.Name(t, "new")
			dstServer.grant(t, name)
			return target(destination, name)
		},
	})
}
