package siphon

import (
	"context"

	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/archive"
	"github.com/jlrickert/siphon/internal/job"
)

// unitSink is where a backup's steps go: each step's stream into a file of
// its own in the backup. It keeps each file's manifest entry by the step's
// index, so steps that finish together do not contend.
type unitSink struct {
	rt          *toolkit.Runtime
	dir         string
	compression archive.Compression
	units       []archive.Unit
}

// Output makes the step's file.
func (s *unitSink) Output(_ context.Context, u job.Unit) (job.Output, error) {
	w, err := archive.CreateUnit(s.rt, s.dir, u.Index, archive.Unit{
		Phase: u.Step.Phase, Covers: u.Step.Covers, Chunk: u.Step.Chunk,
		Parallel: u.Step.Parallel, Cleanup: u.Step.Cleanup,
	}, s.compression)
	if err != nil {
		return job.Output{}, err
	}
	return job.Output{Writer: w, Done: func(error) error {
		err := w.Close()
		s.units[u.Index] = w.Entry()
		return err
	}}, nil
}

// unitSource is where a restore's steps come from: each step's stream is
// the content of one unit of the backup, by the step's index.
type unitSource struct {
	rt       *toolkit.Runtime
	dir      string
	manifest *archive.Manifest
	units    []archive.Unit
}

// Input opens the step's unit.
func (s *unitSource) Input(_ context.Context, u job.Unit) (job.Input, error) {
	reader, err := archive.OpenUnit(s.rt, s.dir, s.manifest, s.units[u.Index])
	if err != nil {
		return job.Input{}, err
	}
	return job.Input{Reader: reader, Done: func(error) error { return reader.Close() }}, nil
}
