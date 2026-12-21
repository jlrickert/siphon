//go:build !linux && !darwin

package agent

// peerOf knows nothing on this system.
func peerOf(int) Caller { return unknownCaller }

func commandLine(int) string { return "" }

func parentOf(int) int { return 0 }
