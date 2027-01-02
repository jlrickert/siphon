package cli

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/jlrickert/siphon/internal/ops"
)

// notices writes what a person should know about a run.
func notices(errOut io.Writer, r ops.Report) {
	for _, n := range r.Notices {
		_, _ = fmt.Fprintf(errOut, "notice: %s\n", n.Text)
	}
}

// plan writes what a dry run would do.
func plan(out io.Writer, r ops.Report) error {
	if len(r.Pending) > 0 {
		_, _ = fmt.Fprintln(out, "Before the steps:")
		for _, a := range r.Pending {
			_, _ = fmt.Fprintf(out, "  - %s\n", a.Text)
		}
	}
	_, _ = fmt.Fprintf(out, "%d steps, %d at a time:\n\n", len(r.Plan), r.Jobs)
	t := newTable(out, "STEP", "PHASE", "OBJECT", "TOOL")
	for _, s := range r.Plan {
		t.row(s.Index+1, s.Phase, s.Covers.Label(s.Chunk), s.Tool)
	}
	return t.Flush()
}

func backupListText(out, errOut io.Writer, r *ops.BackupListResult, _ error) error {
	if len(r.Backups) == 0 {
		_, err := fmt.Fprintf(out, "No backups in %s.\n", r.Dir)
		return err
	}
	t := newTable(out, "NAME", "CREATED", "ENGINE", "SOURCE", "DATABASE", "TABLES", "SIZE", "KIND")
	for _, b := range r.Backups {
		if b.State != "" {
			t.row(b.Name, "", "", "", "", "", "", b.State)
			continue
		}
		var kind []string
		if b.Snapshot {
			kind = append(kind, "snapshot")
		}
		if b.Partial {
			kind = append(kind, "partial")
		}
		if b.Encrypted {
			kind = append(kind, "encrypted")
		}
		t.row(b.Name, b.CreatedAt.Local().Format(time.DateTime), b.Engine, b.Source, b.Database, b.Tables, sizeOf(b.Size), strings.Join(kind, ","))
	}
	if err := t.Flush(); err != nil {
		return err
	}
	for _, b := range r.Backups {
		if b.State != "" {
			_, _ = fmt.Fprintf(errOut, "%s: %s\n", b.State, b.Problem)
		}
	}
	return nil
}

// sizeOf writes a size in binary units.
func sizeOf(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	size, unit := float64(n)/1024, 0
	for ; size >= 1023.95 && unit < 5; unit++ {
		size /= 1024
	}
	return fmt.Sprintf("%.1f %ciB", size, "KMGTPE"[unit])
}

// knownSize is sizeOf, or nothing for a size a server does not give.
func knownSize(n int64) string {
	if n == 0 {
		return ""
	}
	return sizeOf(n)
}
