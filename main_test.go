package siphon

import (
	"os"
	"testing"

	"github.com/jlrickert/siphon/internal/fakeengine"
)

// The fake engine's tools are this test binary, run again.
func TestMain(m *testing.M) {
	fakeengine.RunToolIfAsked()
	os.Exit(m.Run())
}
