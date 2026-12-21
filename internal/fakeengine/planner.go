package fakeengine

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/jlrickert/siphon/engine"
)

// The fake engine's client programs, by their canonical names. Both are
// the test binary, told which it is by ToolEnv.
const (
	DumpTool = "fake-dump"
	LoadTool = "fake-load"
	ToolEnv  = "SIPHON_FAKE_TOOL"
)

// RewriteStripDefiner removes the definer from every statement of a dump.
const RewriteStripDefiner engine.RewriteID = "strip-definer"

// The plan files the fake engine writes its passwords into.
const (
	dumpPasswordFile = "fake-dump.pass"
	loadPasswordFile = "fake-load.pass"
)

// TimeFormat is how the fake engine writes points in time.
const TimeFormat = "2006-01-02 15:04:05"

var filterSyntax = engine.FilterSyntax{
	QuoteIdent:  strconv.Quote,
	IsInteger:   func(columnType string) bool { return columnType == "int" },
	TimeLiteral: func(t time.Time) string { return "'" + t.UTC().Format(TimeFormat) + "'" },
}

// Planner is the fake engine's planner. It is pure.
type Planner struct {
	files bool
	caps  engine.Caps
}

var _ engine.Planner = (*Planner)(nil)

// connection returns the arguments that reach access, writing its password
// into files under name.
func (p *Planner) connection(access engine.ToolAccess, name string, files map[string]string) ([]string, error) {
	var args []string
	switch {
	case access.Path != "":
		args = append(args, "--file", access.Path)
	case access.Socket != "":
		args = append(args, "--socket", access.Socket)
	case access.Host != "" && access.Port != 0:
		args = append(args, "--host", access.Host, "--port", strconv.Itoa(access.Port))
	default:
		return nil, errors.New("fake: the tools were given nowhere to connect")
	}
	if !p.files {
		if access.Database == "" {
			return nil, errors.New("fake: the tools need a database")
		}
		args = append(args, "--database", access.Database)
	}
	if access.Login.User != "" {
		args = append(args, "--user", access.Login.User)
	}
	if access.Login.Preauthenticated {
		args = append(args, "--preauthenticated")
	} else if access.Login.Password != "" {
		files[name] = access.Login.Password
		args = append(args, "--password-file", engine.FileRef(name))
	}
	return args, nil
}

// call runs tool. A test binary built with the race detector sleeps a
// second before it exits, unless told not to; the tools are such a binary.
func (p *Planner) call(tool string, args []string) engine.ToolCall {
	return engine.ToolCall{Tool: tool, Args: args, Env: []string{ToolEnv + "=" + tool, "GORACE=atexit_sleep_ms=0"}}
}

func (p *Planner) dumpCall(connection []string, req DumpRequest) engine.ToolCall {
	data, err := json.Marshal(req)
	if err != nil {
		panic(err)
	}
	return p.call(DumpTool, append(append([]string(nil), connection...), "--request", string(data)))
}

// Dump plans reading spec.
func (p *Planner) Dump(spec engine.Spec, facts engine.Facts, src engine.ToolAccess) (*engine.DumpPlan, error) {
	plan := &engine.DumpPlan{Files: map[string]string{}}
	connection, err := p.connection(src, dumpPasswordFile, plan.Files)
	if err != nil {
		return nil, err
	}
	ranges := map[string][2]int64{}
	if f, ok := facts.(Facts); ok && f.Ranges != nil {
		ranges = f.Ranges
	}
	definers := RewriteStripDefiner
	if spec.KeepDefiner {
		definers = ""
	}
	add := func(step engine.Step) { plan.Steps = append(plan.Steps, step) }
	table := func(name string) engine.Coverage { return engine.Coverage{Kind: engine.CoverTable, Table: name} }

	var tables, triggers, routines, events, views []string
	for _, work := range spec.Tables {
		tables = append(tables, work.Table.String())
	}
	for _, t := range spec.Triggers {
		triggers = append(triggers, t.String())
	}
	for _, r := range spec.Routines {
		routines = append(routines, r.String())
	}
	for _, e := range spec.Events {
		events = append(events, e.String())
	}
	for _, v := range spec.Views {
		views = append(views, v.String())
	}

	switch read := spec.Read.(type) {
	case engine.Snapshot:
		if !p.caps.Snapshot {
			return nil, fmt.Errorf("fake: a snapshot: %w", engine.ErrUnsupported)
		}
		prologue := ""
		for _, work := range spec.Tables {
			if !work.Filter.IsZero() {
				return nil, errors.New("fake: rows cannot be filtered in a snapshot")
			}
			if spec.Content == engine.ContentDataReplace {
				prologue += Statement{Op: OpTruncate, Name: work.Table.String()}.Line()
			}
		}
		add(engine.Step{
			Phase: "snapshot", Covers: engine.Coverage{Kind: engine.CoverAll}, Prologue: prologue, Rewrite: definers,
			Dump: p.dumpCall(connection, DumpRequest{
				Kind: "snapshot", Tables: tables, Triggers: triggers, Routines: routines, Events: events, Views: views,
				Structure: spec.Content.Structure(), Data: spec.Content.Data(),
			}),
		})
		return plan, nil
	case nil, engine.PerTable:
		if lock, ok := read.(engine.PerTable); ok && lock.Lock {
			connection = append(connection, "--lock")
		}
	default:
		return nil, fmt.Errorf("fake: unknown read %T", spec.Read)
	}

	if spec.Content == engine.ContentDataReplace {
		for _, name := range tables {
			add(engine.Step{Phase: "clear", Covers: table(name), Prologue: Statement{Op: OpTruncate, Name: name}.Line()})
		}
	}
	if spec.Content.Structure() {
		for _, name := range tables {
			add(engine.Step{Phase: "schema", Covers: table(name), Dump: p.dumpCall(connection, DumpRequest{Kind: "schema", Table: name})})
		}
	}
	if spec.Content.Data() {
		chunkRows := int64(0)
		if read, ok := spec.Read.(engine.PerTable); ok {
			chunkRows = read.ChunkRows
		}
		for _, work := range spec.Tables {
			name := work.Table.String()
			bounds := []string{""}
			if r, ok := ranges[name]; ok && len(work.Table.PrimaryKey) == 1 && work.Filter.Limit == 0 {
				if split := engine.SplitRange(strconv.Quote(work.Table.PrimaryKey[0]), r[0], r[1], work.Table.Rows, chunkRows); split != nil {
					bounds = split
				}
			}
			for i, bound := range bounds {
				conditions, tail := work.Filter.Render(work.Table, bound, filterSyntax)
				step := engine.Step{
					Phase: "data", Covers: table(name), Parallel: p.caps.ParallelData,
					Estimate: work.Table.Bytes / int64(len(bounds)),
					Dump:     p.dumpCall(connection, DumpRequest{Kind: "data", Table: name, Conditions: conditions, Tail: tail}),
				}
				if len(bounds) > 1 {
					step.Chunk = i + 1
				}
				add(step)
			}
		}
	}
	if spec.Content.Structure() {
		byTable := map[string][]string{}
		var order []string
		for _, t := range spec.Triggers {
			if _, ok := byTable[t.Table]; !ok {
				order = append(order, t.Table)
			}
			byTable[t.Table] = append(byTable[t.Table], t.String())
		}
		for _, name := range order {
			add(engine.Step{
				Phase: "triggers", Covers: engine.Coverage{Kind: engine.CoverTriggers, Table: name}, Rewrite: definers,
				Dump: p.dumpCall(connection, DumpRequest{Kind: "triggers", Table: name, Triggers: byTable[name]}),
			})
		}
		if len(routines) > 0 {
			add(engine.Step{
				Phase: "routines", Covers: engine.Coverage{Kind: engine.CoverRoutines}, Rewrite: definers,
				Dump: p.dumpCall(connection, DumpRequest{Kind: "routines", Routines: routines}),
			})
		}
		if len(events) > 0 {
			add(engine.Step{
				Phase: "events", Covers: engine.Coverage{Kind: engine.CoverEvents}, Rewrite: definers,
				Dump: p.dumpCall(connection, DumpRequest{Kind: "events", Events: events}),
			})
		}
		if len(views) > 0 {
			add(engine.Step{
				Phase: "views", Covers: engine.Coverage{Kind: engine.CoverViews}, Rewrite: definers,
				Cleanup: Statement{Op: OpCleanup, Name: "views"}.Line(),
				Dump:    p.dumpCall(connection, DumpRequest{Kind: "views", Views: views}),
			})
		}
	}
	return plan, nil
}

// Loader plans the load into dst.
func (p *Planner) Loader(dst engine.ToolAccess) (*engine.Loader, error) {
	loader := &engine.Loader{Files: map[string]string{}}
	connection, err := p.connection(dst, loadPasswordFile, loader.Files)
	if err != nil {
		return nil, err
	}
	loader.Call = p.call(LoadTool, connection)
	return loader, nil
}

// Rewrite returns the stream rewrite id names.
func (p *Planner) Rewrite(id engine.RewriteID) (engine.Rewrite, error) {
	if id != RewriteStripDefiner {
		return nil, fmt.Errorf("fake: no rewrite %q", id)
	}
	return stripDefiner, nil
}

// ReduceError drops the statement a load quotes.
func (p *Planner) ReduceError(stderr string) string { return reduceError(stderr) }

func stripDefiner(r io.Reader, w io.Writer) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64<<10), 64<<20)
	for scanner.Scan() {
		line := scanner.Bytes()
		var s Statement
		if len(line) > 0 && json.Unmarshal(line, &s) == nil && s.Definer != "" {
			s.Definer = ""
			if _, err := io.WriteString(w, s.Line()); err != nil {
				return err
			}
			continue
		}
		if _, err := w.Write(append(line, '\n')); err != nil {
			return err
		}
	}
	return scanner.Err()
}
