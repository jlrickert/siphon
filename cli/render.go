package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/jlrickert/siphon/ops"
)

// finish ends a command: the result and error of op as the versioned
// envelope with --json, else the result as text. The error is returned
// either way, so the run fails and says why on standard error, and a run
// that failed never prints that it was done.
func (a *App) finish(op string, result any, err error) error {
	out := a.Console.Out()
	if a.asJSON {
		return errors.Join(writeJSON(out, ops.NewEnvelope(op, result, err)), err)
	}
	if isNil(result) {
		return err
	}
	return errors.Join(a.text(out, a.Console.Err(), result, err), err)
}

// isNil reports whether a result is missing: nil, or a nil pointer.
func isNil(result any) bool {
	if result == nil {
		return true
	}
	switch r := result.(type) {
	case *ops.PingResult:
		return r == nil
	case *ops.InspectResult:
		return r == nil
	case *ops.QueryResult:
		return r == nil
	case *ops.TransferResult:
		return r == nil
	case *ops.BackupResult:
		return r == nil
	case *ops.BackupListResult:
		return r == nil
	case *ops.BackupVerifyResult:
		return r == nil
	case *ops.BackupExtractResult:
		return r == nil
	case *ops.RestoreResult:
		return r == nil
	case *ops.ConnListResult:
		return r == nil
	case *ops.ConnChangeResult:
		return r == nil
	case *ops.ConfigShowResult:
		return r == nil
	case *ops.ConfigEditResult:
		return r == nil
	case *ops.SecretSetResult:
		return r == nil
	case *ops.SecretRemoveResult:
		return r == nil
	case *ops.SecretListResult:
		return r == nil
	case *ops.AgentStatusResult:
		return r == nil
	case *ops.AgentDoneResult:
		return r == nil
	}
	return false
}

// writeJSON prints a value as indented JSON.
func writeJSON(out io.Writer, value any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(value)
}

// text writes a result for a person: what was asked for on standard
// output, notices on standard error. failed is the call's error: a run
// that has one says only its notices.
func (a *App) text(out, errOut io.Writer, result any, failed error) error {
	switch r := result.(type) {
	case *ops.PingResult:
		return pingText(out, r)
	case *ops.InspectResult:
		return inspectText(out, r)
	case *ops.ConnListResult:
		return connListText(out, r)
	case *ops.TransferResult:
		return reportText(out, errOut, r.Report, failed, func() string {
			return fmt.Sprintf("Would copy %s into %s.", r.From, r.To)
		}, func() string {
			done := fmt.Sprintf("Copied %s into %s: %d steps, %s in %s.", r.From, r.To, len(r.Steps), sizeOf(r.Bytes), r.Elapsed)
			if r.Recovery != nil && r.Recovery.Taken {
				done += fmt.Sprintf("\nWhat %s held is backed up in %s.", r.To, r.Recovery.Dir)
			}
			return done
		}, recoveryPlan(r.Recovery))
	case *ops.BackupResult:
		return reportText(out, errOut, r.Report, failed, func() string {
			return fmt.Sprintf("Would back up %s into %s.", r.From, r.Dir)
		}, func() string {
			var size int64
			if r.Backup != nil {
				size = r.Backup.Size
			}
			return fmt.Sprintf("Backed up %s into %s: %d files, %s, in %s.", r.From, r.Dir, len(r.Steps), sizeOf(size), r.Elapsed)
		}, "")
	case *ops.RestoreResult:
		from := r.From
		if r.Backup != nil {
			from = r.Backup.Name
		}
		return reportText(out, errOut, r.Report, failed, func() string {
			return fmt.Sprintf("Would restore %s into %s.", from, r.To)
		}, func() string {
			return fmt.Sprintf("Restored %s into %s: %d steps, %s in %s.", from, r.To, len(r.Steps), sizeOf(r.Bytes), r.Elapsed)
		}, "")
	case *ops.BackupListResult:
		return backupListText(out, r)
	case *ops.BackupVerifyResult:
		_, err := fmt.Fprintf(out, "%s is whole: %d files, %s, every one as its manifest says.\n", r.Dir, r.Files, sizeOf(r.Size))
		return err
	case *ops.BackupExtractResult:
		if r.Output == "" {
			return nil
		}
		_, err := fmt.Fprintf(out, "Wrote %s of SQL to %s.\n", sizeOf(r.Bytes), r.Output)
		return err
	case *ops.ConnChangeResult:
		return nil
	case *ops.ConfigShowResult:
		return configText(out, r)
	case *ops.ConfigEditResult:
		if !r.Changed {
			_, err := fmt.Fprintf(out, "No changes to %s.\n", r.File)
			return err
		}
		_, err := fmt.Fprintf(out, "Wrote %s.\n", r.File)
		return err
	case *ops.SecretSetResult:
		return secretSetText(out, r)
	case *ops.SecretRemoveResult:
		_, err := fmt.Fprintf(out, "Removed %s from %s.\n", r.Name, r.Vault)
		return err
	case *ops.SecretListResult:
		return secretListText(out, r)
	case *ops.AgentStatusResult:
		return agentStatusText(out, r)
	case *ops.AgentDoneResult:
		return nil
	}
	return fmt.Errorf("cli: no text for %T", result)
}

func pingText(out io.Writer, r *ops.PingResult) error {
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	for _, c := range r.Connections {
		label := c.Target
		if label == "" {
			label = c.Ref
		}
		if label == "" {
			label = "(default)"
		}
		if c.OK {
			via := ""
			if c.Via != "" {
				via = "via " + c.Via
			}
			_, _ = fmt.Fprintf(w, "%s\tok\t%s %s\t%s\t%s\n", label, c.Engine, c.Version, c.Elapsed, via)
			continue
		}
		message := ""
		if c.Error != nil {
			message = ops.OneLine(c.Error.Message)
		}
		_, _ = fmt.Fprintf(w, "%s\tFAILED\t%s\n", label, message)
	}
	return w.Flush()
}

func inspectText(out io.Writer, r *ops.InspectResult) error {
	_, _ = fmt.Fprintf(out, "%s  %s %s  %s\n\n", r.Target, r.Engine, r.Version, r.Database)
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	if r.Inventory == nil {
		if len(r.Databases) == 0 {
			_, err := fmt.Fprintln(out, "No databases.")
			return err
		}
		_, _ = fmt.Fprintln(w, "DATABASE\tSIZE\tCHARSET\tCOLLATION")
		for _, db := range r.Databases {
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", db.Name, formatBytes(db.Size), db.Charset, db.Collation)
		}
		return w.Flush()
	}
	inv := r.Inventory
	_, _ = fmt.Fprintln(w, "TYPE\tNAME\tROWS\tSIZE\tDETAIL")
	for _, t := range inv.Tables {
		detail := ""
		if len(t.PrimaryKey) > 0 {
			detail = "pk " + strings.Join(t.PrimaryKey, ",")
		}
		_, _ = fmt.Fprintf(w, "table\t%s\t~%d\t%s\t%s\n", t.Object, t.Rows, formatBytes(t.Bytes), detail)
	}
	for _, v := range inv.Views {
		_, _ = fmt.Fprintf(w, "view\t%s\t\t\t\n", v)
	}
	for _, rt := range inv.Routines {
		_, _ = fmt.Fprintf(w, "%s\t%s\t\t\t\n", rt.Type, rt.Object)
	}
	for _, t := range inv.Triggers {
		_, _ = fmt.Fprintf(w, "trigger\t%s\t\t\ton %s\n", t.Object, t.Table)
	}
	for _, e := range inv.Events {
		_, _ = fmt.Fprintf(w, "event\t%s\t\t\t\n", e)
	}
	return w.Flush()
}

func connListText(out io.Writer, r *ops.ConnListResult) error {
	if len(r.Connections) == 0 {
		_, err := fmt.Fprintln(out, "No connections configured.")
		return err
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "NAME\tENGINE\tADDRESS\tDATABASE\tSSH\tPASSWORD\tMODE")
	for _, c := range r.Connections {
		mode := ""
		if c.ReadOnly {
			mode = "readonly"
		}
		address := c.Address
		if c.Problem != "" {
			address = "(" + c.Problem + ")"
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", c.Name, c.Engine, address, c.Database, c.SSH, c.Password, mode)
	}
	return w.Flush()
}

// recoveryPlan says, for a dry run, what a transfer would back up first.
func recoveryPlan(r *ops.Recovery) string {
	if r == nil {
		return ""
	}
	return fmt.Sprintf("First it would back up what the destination would lose into %s (%d steps).", r.Dir, len(r.Plan))
}

// reportText writes how a run went: for a dry run, what it would do; else
// what it did. Notices go to standard error first. A run that failed (an
// error, or a step that failed) writes nothing more: the steps before it
// were shown as they finished, and the error follows on standard error.
func reportText(out, errOut io.Writer, r ops.Report, failed error, would, done func() string, before string) error {
	for _, n := range r.Notices {
		_, _ = fmt.Fprintf(errOut, "notice: %s\n", n.Text)
	}
	if failed != nil {
		return nil
	}
	if !r.DryRun {
		if len(r.Failed()) > 0 {
			return nil
		}
		_, err := fmt.Fprintln(out, done())
		return err
	}
	_, _ = fmt.Fprintln(out, would())
	if before != "" {
		_, _ = fmt.Fprintln(out, before)
	}
	if len(r.Pending) > 0 {
		_, _ = fmt.Fprintln(out, "Before the steps:")
		for _, a := range r.Pending {
			_, _ = fmt.Fprintf(out, "  - %s\n", a.Text)
		}
	}
	_, _ = fmt.Fprintf(out, "%d steps, %d at a time:\n\n", len(r.Plan), r.Jobs)
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "STEP\tPHASE\tOBJECT\tTOOL")
	for _, s := range r.Plan {
		_, _ = fmt.Fprintf(w, "%d\t%s\t%s\t%s\n", s.Index+1, s.Phase, s.Covers.Label(s.Chunk), s.Tool)
	}
	return w.Flush()
}

func backupListText(out io.Writer, r *ops.BackupListResult) error {
	if len(r.Backups) == 0 {
		_, err := fmt.Fprintf(out, "No backups in %s.\n", r.Dir)
		return err
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "NAME\tCREATED\tENGINE\tSOURCE\tDATABASE\tTABLES\tSIZE\tKIND")
	for _, b := range r.Backups {
		var kind []string
		if b.Snapshot {
			kind = append(kind, "snapshot")
		}
		if b.Partial {
			kind = append(kind, "partial")
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n", b.Name, b.CreatedAt.Local().Format(time.DateTime),
			b.Engine, b.Source, b.Database, b.Tables, sizeOf(b.Size), strings.Join(kind, ","))
	}
	return w.Flush()
}

func configText(out io.Writer, r *ops.ConfigShowResult) error {
	if len(r.Sources) == 0 {
		_, _ = fmt.Fprintln(out, "# no configuration files found")
	}
	for _, source := range r.Sources {
		_, _ = fmt.Fprintf(out, "# from %s\n", source)
	}
	data, err := r.YAML()
	if err != nil {
		return err
	}
	_, err = out.Write(data)
	return err
}

func secretSetText(out io.Writer, r *ops.SecretSetResult) error {
	verb := "Kept"
	if r.Created {
		verb = "Made the vault " + r.Vault + ". Kept"
	}
	_, _ = fmt.Fprintf(out, "%s %s, for %s; the agent %s.\n", verb, r.Name, r.Bound.String(), policyText(r.Policy.String()))
	if !r.Used {
		_, _ = fmt.Fprintf(out, "A connection uses it with secret: %s.\n", r.Name)
	}
	return nil
}

// policyText says what a policy means.
func policyText(policy string) string {
	switch policy {
	case "once":
		return "asks the first time after each unlock"
	case "allow":
		return "hands it out without asking"
	}
	return "asks every time"
}

func secretListText(out io.Writer, r *ops.SecretListResult) error {
	if len(r.Entries) == 0 {
		_, err := fmt.Fprintf(out, "%s has no entries.\n", r.Vault)
		return err
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "ENTRY\tFOR\tPOLICY")
	for _, e := range r.Entries {
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\n", e.Name, e.Bound.String(), e.Policy.String())
	}
	return w.Flush()
}

func agentStatusText(out io.Writer, r *ops.AgentStatusResult) error {
	state := "unlocked"
	if r.Locked {
		state = "locked"
	}
	_, _ = fmt.Fprintf(out, "The agent on %s is %s. Vault: %s\n", r.Socket, state, r.Vault)
	if n := len(r.Pending); n > 0 {
		_, _ = fmt.Fprintf(out, "%d request(s) waiting.\n", n)
	}
	if n := len(r.Sessions); n > 0 {
		_, _ = fmt.Fprintf(out, "%d session(s) open.\n", n)
	}
	if len(r.Entries) == 0 {
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "ENTRY\tFOR\tPOLICY")
	for _, e := range r.Entries {
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\n", e.Name, e.Bound.String(), e.Policy.String())
	}
	return w.Flush()
}

// formatBytes renders a size in binary units; zero is empty.
func formatBytes(n int64) string {
	const unit = 1024
	if n == 0 {
		return ""
	}
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// sizeOf writes a size, 0 B included.
func sizeOf(n int64) string {
	if n == 0 {
		return "0 B"
	}
	return formatBytes(n)
}

// since writes how long ago begin was, to a tenth of a second.
func since(now, begin time.Time) string {
	return now.Sub(begin).Round(100 * time.Millisecond).String()
}

// finishText ends a command whose text is its own: the envelope with
// --json, else what write prints.
func (a *App) finishText(op string, result any, err error, write func(out io.Writer) error) error {
	if a.asJSON {
		return errors.Join(writeJSON(a.Console.Out(), ops.NewEnvelope(op, result, err)), err)
	}
	if isNil(result) {
		return err
	}
	return errors.Join(write(a.Console.Out()), err)
}
