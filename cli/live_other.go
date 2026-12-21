//go:build !windows

package cli

import "os"

// enableVT reports whether f's terminal can move the cursor and clear a
// line. Every terminal siphon runs in on Unix can.
func enableVT(*os.File) bool { return true }
