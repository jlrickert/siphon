package transport

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// maxSocketPath is the longest unix socket path every supported platform
// accepts (macOS allows 104 bytes including the terminator).
const maxSocketPath = 103

// defaultToolSocket is the file name of a tool socket when the engine does
// not care what it is called.
const defaultToolSocket = "tool.sock"

// newSocketDir makes a new directory only the current user can enter, under
// root, or under /tmp when root is empty.
//
// A socket has to be at a real, short host path that ssh and the client
// tools can open, which the runtime's filesystem cannot promise, so the
// directory is created with the os package directly. This is one of the
// sanctioned exceptions to the runtime rule.
func newSocketDir(root string) (string, error) {
	if root == "" {
		root = socketBaseDir()
	}
	dir, err := os.MkdirTemp(root, "siphon-")
	if err != nil {
		return "", fmt.Errorf("creating a socket directory: %w", err)
	}
	// MkdirTemp makes it 0700 already; say so in case a umask or a platform
	// thinks otherwise.
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("creating a socket directory: %w", err)
	}
	return dir, nil
}

// socketPath is name in dir, refused when it is not a plain file name or the
// path is too long for a socket. extra is room ssh needs beyond the name
// (it binds to a temporary name first).
func socketPath(dir, name string, extra int) (string, error) {
	if err := validSocketName(name); err != nil {
		return "", err
	}
	path := filepath.Join(dir, name)
	if len(path)+extra > maxSocketPath {
		return "", fmt.Errorf("socket path %q is too long (%d bytes, limit %d)", path, len(path)+extra, maxSocketPath)
	}
	return path, nil
}

func validSocketName(name string) error {
	if name == "" || name == "." || name == ".." || name != filepath.Base(name) ||
		strings.ContainsAny(name, "/\\\x00") {
		return fmt.Errorf("invalid socket name %q", name)
	}
	return nil
}

// socketBaseDir prefers /tmp because the default temporary directory on
// macOS is long enough to push a socket path past the platform limit.
func socketBaseDir() string {
	if info, err := os.Stat("/tmp"); err == nil && info.IsDir() {
		return "/tmp"
	}
	return os.TempDir()
}
