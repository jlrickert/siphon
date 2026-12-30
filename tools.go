package siphon

import (
	"context"
	"strings"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/proc"
)

// toolbox finds the client programs a plan runs against one target. One that
// is missing is a notice while preparing, so a plan can be shown where the
// programs are not installed; running it then fails with err.
type toolbox struct {
	look      proc.LookFunc
	overrides map[string]string
	// paths are the executables found, by the program's canonical name;
	// empty for one that is missing.
	paths   map[string]string
	notices []engine.Notice
	err     error
}

func (c *Client) newToolbox(t engine.Target) *toolbox {
	return &toolbox{look: c.lookPath, overrides: t.Tools, paths: map[string]string{}}
}

// find returns the executable of call's program, or nothing for no program
// or a missing one, and whether it was looked for now rather than before.
func (b *toolbox) find(call engine.ToolCall) (path string, isNew bool) {
	if call.Tool == "" {
		return "", false
	}
	if path, ok := b.paths[call.Tool]; ok {
		return path, false
	}
	path, err := proc.Find(call.Tool, call.Aliases, b.overrides, b.look)
	b.paths[call.Tool] = path
	if err != nil {
		if b.err == nil {
			b.err = err
		}
		b.notices = append(b.notices, engine.Notice{Code: NoticeToolMissing, Subject: call.Tool, Text: err.Error()})
	}
	return path, true
}

// checkTool asks e what it makes of dumping a server of serverVersion with
// the program at path. A program that will not say its version is no reason
// to stop: the dump says what is wrong with it.
func (c *Client) checkTool(ctx context.Context, e engine.Engine, call engine.ToolCall, path, serverVersion string) []engine.Notice {
	// The environment is the dump's. The files it names are not there yet,
	// and a program asked for its version reads none.
	version := engine.ToolCall{Tool: call.Tool, Args: []string{"--version"}, Env: call.Env}
	out, err := proc.Output(ctx, c.rt, proc.Prepare(version, path, nil))
	if err != nil {
		return nil
	}
	return e.CheckTool(strings.TrimSpace(out), serverVersion)
}

// needTools is what a move needs of its link to t.
func needTools(e engine.Engine, t engine.Target) engine.Need {
	return engine.Need{Database: t.Database, Tools: true, ToolSocket: e.ToolSocket(t.Address.Port)}
}
