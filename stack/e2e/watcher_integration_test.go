//go:build integration

package e2e_test

import (
	"bytes"
	"context"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// watcher looks for a password in every process's arguments and environment,
// and in the files under /tmp, over and over until it is stopped.
type watcher struct {
	secret []byte
	stop   chan struct{}
	done   chan struct{}

	mu sync.Mutex
	// leaks are the places anyone could read it. private are the files only
	// their owner can: a client tool that logs in itself reads it from one.
	leaks, private map[string]bool
	tools          map[string]bool
	scans          int
}

// clientTools are the programs siphon runs that take a password.
var clientTools = map[string]bool{"mariadb": true, "mariadb-dump": true, "psql": true, "pg_dump": true}

func watch(secret string) *watcher {
	w := &watcher{
		secret: []byte(secret), stop: make(chan struct{}), done: make(chan struct{}),
		leaks: map[string]bool{}, private: map[string]bool{}, tools: map[string]bool{},
	}
	go func() {
		defer close(w.done)
		files := time.NewTicker(50 * time.Millisecond)
		defer files.Stop()
		for {
			w.scanProcesses()
			select {
			case <-w.stop:
				return
			case <-files.C:
				w.scanFiles()
			case <-time.After(time.Millisecond):
			}
		}
	}()
	return w
}

func (w *watcher) saw(where map[string]bool, what string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	where[what] = true
}

// scanProcesses reads the arguments and environment of every process the
// container has. One that ends while it is read is skipped.
func (w *watcher) scanProcesses() {
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		args, err := os.ReadFile("/proc/" + e.Name() + "/cmdline")
		if err != nil || len(args) == 0 {
			continue
		}
		name, _, _ := bytes.Cut(args, []byte{0})
		program := filepath.Base(string(name))
		if bytes.Contains(args, w.secret) {
			w.saw(w.leaks, "the arguments of "+program)
		}
		if env, err := os.ReadFile("/proc/" + e.Name() + "/environ"); err == nil && bytes.Contains(env, w.secret) {
			w.saw(w.leaks, "the environment of "+program)
		}
		if clientTools[program] {
			w.saw(w.tools, program)
		}
	}
	w.mu.Lock()
	w.scans++
	w.mu.Unlock()
}

// scanFiles reads the files under /tmp, less the work directories of go itself.
func (w *watcher) scanFiles() {
	_ = filepath.WalkDir("/tmp", func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return nil
		case d.IsDir() && strings.HasPrefix(d.Name(), "go-build"):
			return filepath.SkipDir
		case !d.Type().IsRegular() || !holds(path, w.secret):
			return nil
		}
		where := w.leaks
		file, ferr := d.Info()
		dir, derr := os.Stat(filepath.Dir(path))
		// One that is gone by now was siphon's: it removes its own at once.
		if ferr != nil || derr != nil || file.Mode().Perm() == 0o600 && dir.Mode().Perm() == 0o700 {
			where = w.private
		}
		w.saw(where, "the file "+path)
		return nil
	})
}

// holds reads a file in pieces, each overlapping the last by the length of
// secret, so a large file is never read whole.
func holds(path string, secret []byte) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, 1<<16)
	keep := 0
	for {
		n, err := f.Read(buf[keep:])
		if bytes.Contains(buf[:keep+n], secret) {
			return true
		}
		if err != nil {
			return false
		}
		total := keep + n
		keep = min(total, len(secret)-1)
		copy(buf, buf[total-keep:total])
	}
}

// finish stops the watcher and says what it saw. Nothing may be left behind.
func (w *watcher) finish(t *testing.T) (private []string) {
	t.Helper()
	close(w.stop)
	<-w.done
	private = slices.Sorted(maps.Keys(w.private))
	clear(w.private)
	w.scanFiles()
	require.Empty(t, w.private, "files that hold the password were left behind")
	require.Empty(t, w.leaks, "the password was found in these")
	require.NotEmpty(t, w.tools, "no client tool was seen running, so none was checked")
	t.Logf("read every process %d times; client tools seen: %v", w.scans, slices.Sorted(maps.Keys(w.tools)))
	return private
}

// The watcher finds what it looks for. Without this, the tests that use it
// could pass by seeing nothing.
func TestWatcherFindsALeak(t *testing.T) {
	canary := madeUpPassword(t)
	w := watch(canary)
	defer func() { close(w.stop); <-w.done }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inArgs := exec.CommandContext(ctx, "sh", "-c", "sleep 30; true", "sh", canary)
	inEnv := exec.CommandContext(ctx, "sleep", "30")
	inEnv.Env = []string{"CANARY=" + canary}
	for _, cmd := range []*exec.Cmd{inArgs, inEnv} {
		require.NoError(t, cmd.Start())
		defer func() { cancel(); _ = cmd.Wait() }()
	}
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	// Past the first piece that is read, and across two of them.
	data := append(bytes.Repeat([]byte{'x'}, 1<<16-len(canary)/2), canary...)
	open, private := filepath.Join(dir, "open"), filepath.Join(dir, "private")
	require.NoError(t, os.WriteFile(open, data, 0o644))
	require.NoError(t, os.WriteFile(private, data, 0o600))

	require.Eventually(t, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.leaks["the arguments of sh"] && w.leaks["the environment of sleep"] &&
			w.leaks["the file "+open] && w.private["the file "+private] && !w.leaks["the file "+private]
	}, 10*time.Second, 10*time.Millisecond)
}
