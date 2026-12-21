//go:build windows

package cli

import (
	"os"

	"golang.org/x/sys/windows"
)

// enableVT switches on the console's handling of escape sequences, which
// moving the cursor and clearing a line need. A console that refuses gets
// plain lines.
func enableVT(f *os.File) bool {
	h := windows.Handle(f.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(h, &mode); err != nil {
		return false
	}
	return windows.SetConsoleMode(h, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING) == nil
}
