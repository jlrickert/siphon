package ops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/jlrickert/siphon/archive"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/config"
)

// ErrNoSuchBackup: the backup directory has no backup of a name.
var ErrNoSuchBackup = errors.New("no such backup")

// defaultBackupName is how a backup is named when backup_name_format says
// nothing: <connection>-<database>-<date>-<time>.
const defaultBackupName = "{{.Connection}}{{if .Database}}-{{.Database}}{{end}}-{{.Date}}-{{.Time}}"

// backupNameData is what a backup_name_format can use.
type backupNameData struct {
	// Connection is the connection's name, or the engine for a target given as
	// a URL.
	Connection string
	// Database is the database, or a file's name.
	Database string
	Engine   string
	// Timestamp is when the backup is taken; Date and Time are it as
	// 2006-01-02 and 15-04-05.
	Timestamp  time.Time
	Date, Time string
}

// backupName names a backup of t taken at now, by format (defaultBackupName
// when empty). The name is one path element, whatever the connection is
// called.
func backupName(format string, t engine.Target, now time.Time) (string, error) {
	if format == "" {
		format = defaultBackupName
	}
	data := backupNameData{
		Connection: t.Name, Database: t.Database, Engine: string(t.Kind),
		Timestamp: now, Date: now.Format(time.DateOnly), Time: now.Format("15-04-05"),
	}
	if data.Connection == "" {
		data.Connection = string(t.Kind)
	}
	if t.Address.Path != "" {
		data.Database = filepath.Base(t.Address.Path)
	}
	tmpl, err := template.New("backup_name_format").Parse(format)
	if err != nil {
		return "", fmt.Errorf("backup_name_format: %w", err)
	}
	var b bytes.Buffer
	if err := tmpl.Execute(&b, data); err != nil {
		return "", fmt.Errorf("backup_name_format: %w", err)
	}
	name := strings.Trim(safeName(b.String()), "._")
	if name == "" {
		return "", errors.New("backup_name_format: the name it makes is empty")
	}
	return name, nil
}

// safeName puts one _ for each run of characters that do not belong in a
// file's name.
func safeName(name string) string {
	parts := strings.FieldsFunc(name, func(r rune) bool {
		return !strings.ContainsRune("-_.", r) && (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z')
	})
	return strings.Join(parts, "_")
}

// newBackupDir returns a directory in the backup directory for a backup of t,
// named by the configuration's format with prefix in front, that does not
// exist yet.
func (c *call) newBackupDir(prefix string, t engine.Target) (string, error) {
	format := ""
	if c.cfg.BackupNameFormat != nil {
		format = *c.cfg.BackupNameFormat
	}
	name, err := backupName(format, t, c.o.rt.Clock().Now())
	if err != nil {
		return "", err
	}
	first := filepath.Join(c.backups, prefix+name)
	dir := first
	for n := 2; ; n++ {
		if _, err := c.o.rt.Stat(dir, false); err != nil {
			return dir, nil
		}
		dir = first + "-" + strconv.Itoa(n)
	}
}

// backupDir resolves a backup reference: a path as it is, or a name in the
// backup directory, which must be there.
func (c *call) backupDir(ref string) (string, error) {
	if ref == "" {
		return "", fmt.Errorf("%w: no backup named", errInvalid)
	}
	if isPath(ref) {
		return c.o.path(ref), nil
	}
	dir := filepath.Join(c.backups, ref)
	if info, err := c.o.rt.Stat(dir, true); err != nil || !info.IsDir() {
		return "", fmt.Errorf("%w: %s in %s (a path needs a /, as ./%s)", ErrNoSuchBackup, ref, c.backups, ref)
	}
	return dir, nil
}

// isPath reports whether a backup reference is a path rather than the name of
// a backup in the backup directory.
func isPath(ref string) bool {
	return strings.Contains(ref, "/") || strings.HasPrefix(ref, "~") || ref == "." || ref == ".."
}

// ConnectionNames lists the configured connections, for completion: a
// configuration that cannot be read has none.
func (o *Ops) ConnectionNames() []string {
	return o.names(func(cfg *config.Config) []string { return slices.Sorted(maps.Keys(cfg.Connections)) })
}

// ProfileNames lists the transfer profiles, as ConnectionNames does.
func (o *Ops) ProfileNames() []string {
	return o.names(func(cfg *config.Config) []string { return slices.Sorted(maps.Keys(cfg.Transfers)) })
}

// GroupNames lists the table groups, as ConnectionNames does.
func (o *Ops) GroupNames() []string {
	return o.names(func(cfg *config.Config) []string { return slices.Sorted(maps.Keys(cfg.TableGroups)) })
}

func (o *Ops) names(of func(*config.Config) []string) []string {
	cfg, _, err := o.cfg.Load()
	if err != nil {
		return nil
	}
	return of(cfg)
}

// BackupNames lists the backups in the backup directory, for completion. No
// key is asked for: an encrypted backup is named as its directory is.
func (o *Ops) BackupNames(context.Context) []string {
	c, err := o.begin()
	if err != nil {
		return nil
	}
	entries, err := archive.List(o.rt, c.backups, nil)
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, filepath.Base(entry.Dir))
	}
	return names
}
