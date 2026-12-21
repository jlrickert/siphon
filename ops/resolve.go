package ops

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/jlrickert/siphon/config"
	"github.com/jlrickert/siphon/engine"
)

// resolve turns a reference into a target, its port filled in from the
// engine's Caps, so that what is bound in the vault and what is asked of
// the agent are the same address.
func (c *call) resolve(ref, ssh, passwordEnv string) (engine.Target, error) {
	if c.inv.NamesOnly {
		switch {
		case config.IsURL(ref):
			return engine.Target{}, fmt.Errorf("%w: %s is a URL; name a connection of the configuration", ErrNotAConnection, redact(ref))
		case ssh != "" || passwordEnv != "":
			return engine.Target{}, fmt.Errorf("%w: an SSH host or a password variable is the configuration's to give", ErrNotAConnection)
		}
	}
	t, err := c.resolver.Resolve(ref, config.RefOptions{SSH: ssh, PasswordEnv: passwordEnv})
	if err != nil {
		return t, err
	}
	return c.o.normalise(t), nil
}

// normalise fills in what a target leaves to its engine: the port of a
// server on the network.
func (o *Ops) normalise(t engine.Target) engine.Target {
	e, ok := o.byKind[t.Kind]
	if !ok {
		return t
	}
	if t.Address.Host != "" && t.Address.Port == 0 {
		t.Address.Port = e.Caps().DefaultPort
	}
	return t
}

// redact keeps what is before the host of a URL from an error: there is no
// password in one, but a user's name need not be repeated either.
func redact(ref string) string {
	if scheme, rest, ok := strings.Cut(ref, "://"); ok {
		if _, host, ok := strings.Cut(rest, "@"); ok {
			return scheme + "://" + host
		}
	}
	return ref
}

// databaseName names a target's database for a person and a backup's
// name: the database, or the file's name.
func databaseName(t engine.Target) string {
	if t.Database != "" {
		return t.Database
	}
	if t.Address.Path != "" {
		return filepath.Base(t.Address.Path)
	}
	return ""
}

// DefaultBackupName is how a backup is named when backup_name_format says
// nothing: <connection>-<database>-<date>-<time>.
const DefaultBackupName = "{{.Connection}}{{if .Database}}-{{.Database}}{{end}}-{{.Date}}-{{.Time}}"

// BackupNameData is what a backup_name_format can use.
type BackupNameData struct {
	// Connection is the connection's name, or the engine for a target
	// given as a URL.
	Connection string
	// Database is the database, or a file's name.
	Database string
	Engine   string
	// Timestamp is when the backup is taken; Date and Time are it as
	// 2006-01-02 and 15-04-05.
	Timestamp  time.Time
	Date, Time string
}

// BackupName names a backup of t taken at now, by format (DefaultBackupName
// when empty). The name is one path element, whatever the connection is
// called.
func BackupName(format string, t engine.Target, now time.Time) (string, error) {
	if format == "" {
		format = DefaultBackupName
	}
	connection := t.Name
	if connection == "" {
		connection = string(t.Kind)
	}
	data := BackupNameData{
		Connection: connection, Database: databaseName(t), Engine: string(t.Kind),
		Timestamp: now, Date: now.Format("2006-01-02"), Time: now.Format("15-04-05"),
	}
	tmpl, err := template.New("backup_name_format").Option("missingkey=error").Parse(format)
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

// safeName replaces what does not belong in a file's name.
func safeName(name string) string {
	var b strings.Builder
	under := false
	for _, r := range name {
		ok := r == '-' || r == '_' || r == '.' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		switch {
		case ok:
			b.WriteRune(r)
			under = false
		case !under:
			b.WriteByte('_')
			under = true
		}
	}
	return b.String()
}

// newBackupDir returns a directory in the backup directory for a backup of
// t, named by the configuration's format with prefix in front, that does
// not exist yet.
func (c *call) newBackupDir(prefix string, t engine.Target) (string, error) {
	format := ""
	if c.cfg.BackupNameFormat != nil {
		format = *c.cfg.BackupNameFormat
	}
	name, err := BackupName(format, t, c.o.rt.Clock().Now())
	if err != nil {
		return "", err
	}
	name = prefix + name
	dir := filepath.Join(c.root, name)
	for n := 2; ; n++ {
		if _, err := c.o.rt.Stat(dir, false); err != nil {
			return dir, nil
		}
		dir = filepath.Join(c.root, name+"-"+strconv.Itoa(n))
	}
}

// backupDir resolves a backup reference: a path as it is (a leading ~
// expanded), or a name in the backup directory, which must be there.
func (c *call) backupDir(ref string) (string, error) {
	if ref == "" {
		return "", fmt.Errorf("%w: no backup named", errInvalid)
	}
	home, _ := c.o.rt.GetHome()
	if config.IsBackupPath(ref) {
		return config.ExpandPath(ref, home), nil
	}
	dir := filepath.Join(c.root, ref)
	if info, err := c.o.rt.Stat(dir, true); err != nil || !info.IsDir() {
		return "", fmt.Errorf("%w: %s in %s (a path needs a /, as ./%s)", config.ErrNoSuchBackup, ref, c.root, ref)
	}
	return dir, nil
}

// ParseTime reads a point in time: an age before now (90m, 36h, 7d, 2w),
// a date, or a timestamp. A date or a timestamp without a zone is taken as
// UTC. The empty string is the zero time.
func ParseTime(value string, now time.Time) (time.Time, error) {
	if value == "" {
		return time.Time{}, nil
	}
	if n := len(value); n > 1 {
		if count, err := strconv.Atoi(value[:n-1]); err == nil && count >= 0 {
			unit := map[byte]time.Duration{'m': time.Minute, 'h': time.Hour, 'd': 24 * time.Hour, 'w': 7 * 24 * time.Hour}[value[n-1]]
			if unit > 0 {
				return now.Add(-time.Duration(count) * unit), nil
			}
		}
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02"} {
		if t, err := time.Parse(layout, value); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("%w: cannot read %q as a time: use a date (2026-12-01), a timestamp, or an age (7d, 36h)", errInvalid, value)
}
