package config

import (
	"maps"
	"slices"
)

// MergeConfig returns overlay merged over base, neither of which it
// changes. Scalars set in overlay win, and so do the keys of backups, as a list
// and as one of the three ways to give the private one. Connections merge key by key (see
// mergeConnection); table groups and transfer profiles are replaced whole
// per key.
func MergeConfig(base, overlay *Config) *Config {
	if base == nil {
		return overlay
	}
	if overlay == nil {
		return base
	}
	merged := *base
	merged.DefaultConnection = pick(base.DefaultConnection, overlay.DefaultConnection)
	merged.BackupDir = pick(base.BackupDir, overlay.BackupDir)
	merged.BackupNameFormat = pick(base.BackupNameFormat, overlay.BackupNameFormat)
	if overlay.EncryptFor != nil {
		// Replaced whole, so that an empty list encrypts nothing.
		merged.EncryptFor = overlay.EncryptFor
	}
	if len(overlay.identityForms()) > 0 {
		merged.IdentityFile, merged.IdentityEnv, merged.IdentityCommand = overlay.IdentityFile, overlay.IdentityEnv, overlay.IdentityCommand
	}
	merged.Connections = mergeEntries(base.Connections, overlay.Connections, mergeConnection)
	merged.TableGroups = mergeEntries(base.TableGroups, overlay.TableGroups,
		func(_, ov *TableGroup) *TableGroup { return ov })
	merged.Transfers = mergeEntries(base.Transfers, overlay.Transfers,
		func(_, ov *Profile) *Profile { return ov })
	return &merged
}

// pick returns overlay when it is set, otherwise base.
func pick[T any](base, overlay *T) *T {
	if overlay != nil {
		return overlay
	}
	return base
}

// mergeEntries merges two maps of entries into a new map. A key in both is
// combined with merge; a nil entry on either side leaves the other.
func mergeEntries[V any](base, overlay map[string]*V, merge func(base, overlay *V) *V) map[string]*V {
	if len(base) == 0 && len(overlay) == 0 {
		return nil
	}
	result := make(map[string]*V, len(base)+len(overlay))
	maps.Copy(result, base)
	for k, ov := range overlay {
		bv := result[k]
		switch {
		case bv == nil:
			result[k] = ov
		case ov != nil:
			result[k] = merge(bv, ov)
		}
	}
	return result
}

// mergeConnection merges two tiers' settings of one connection.
//
// Field by field, except for the unions, which a tier that gives any part
// of replaces whole:
//
//   - The password: password, password_env or password_command. A local
//     file's password_command replaces a user file's password_env.
//   - The address as a url: an overlay's url replaces every address field
//     below it. An overlay that gives fields over a url below it is merged
//     over what that url says, so a local file can name another database of
//     a connection given as a url.
//   - Where the database is: host (with port), socket or path. An overlay's
//     socket replaces a host and port below it, and the other way round;
//     a port alone keeps the host.
func mergeConnection(base, overlay *ConnectionConfig) *ConnectionConfig {
	merged := *base

	switch {
	case overlay.URL != nil:
		merged.URL = overlay.URL
		merged.Engine, merged.Host, merged.Port, merged.Socket, merged.Path, merged.User, merged.Database = nil, nil, nil, nil, nil, nil, nil
	case len(overlay.addressFields()) > 0:
		if base.URL != nil {
			merged = expandURL(merged)
		}
		mergeLocation(&merged, overlay)
		merged.Engine = pick(merged.Engine, overlay.Engine)
		merged.User = pick(merged.User, overlay.User)
		merged.Database = pick(merged.Database, overlay.Database)
	}

	if len(overlay.passwordForms()) > 0 {
		merged.Password, merged.PasswordEnv, merged.PasswordCommand = overlay.Password, overlay.PasswordEnv, overlay.PasswordCommand
	}

	if overlay.Databases != nil {
		merged.Databases = overlay.Databases
	}
	merged.ReadOnly = pick(base.ReadOnly, overlay.ReadOnly)
	merged.SSH = mergeSSH(base.SSH, overlay.SSH)
	if len(overlay.Tools) > 0 {
		tools := maps.Clone(base.Tools)
		if tools == nil {
			tools = make(map[string]string, len(overlay.Tools))
		}
		maps.Copy(tools, overlay.Tools)
		merged.Tools = tools
	}
	return &merged
}

// mergeLocation merges where the database is: host and port, socket, or
// path, each replacing the others.
func mergeLocation(merged *ConnectionConfig, overlay *ConnectionConfig) {
	switch {
	case overlay.Socket != nil:
		merged.Host, merged.Port, merged.Path = nil, nil, nil
		merged.Socket = overlay.Socket
	case overlay.Path != nil:
		merged.Host, merged.Port, merged.Socket = nil, nil, nil
		merged.Path = overlay.Path
	case overlay.Host != nil || overlay.Port != nil:
		merged.Socket, merged.Path = nil, nil
		merged.Host = pick(merged.Host, overlay.Host)
		merged.Port = pick(merged.Port, overlay.Port)
	}
}

// expandURL returns c with its url written out as fields. A url that cannot
// be read is kept, for Validate to report.
func expandURL(c ConnectionConfig) ConnectionConfig {
	addr, err := parseURL(*c.URL, true)
	if err != nil {
		return c
	}
	c.URL = nil
	kind := addr.kind
	c.Engine = &kind
	c.Host, c.Port, c.Socket, c.Path, c.User, c.Database = nil, nil, nil, nil, nil, nil
	if addr.Host != "" {
		c.Host = ptr(addr.Host)
	}
	if addr.Port != 0 {
		c.Port = ptr(addr.Port)
	}
	if addr.Path != "" {
		c.Path = ptr(addr.Path)
	}
	if addr.user != "" {
		c.User = ptr(addr.user)
	}
	if addr.database != "" {
		c.Database = ptr(addr.database)
	}
	return c
}

func mergeSSH(base, overlay *SSHConfig) *SSHConfig {
	if base == nil {
		return overlay
	}
	if overlay == nil {
		return base
	}
	return &SSHConfig{
		Host:         pick(base.Host, overlay.Host),
		Port:         pick(base.Port, overlay.Port),
		User:         pick(base.User, overlay.User),
		IdentityFile: pick(base.IdentityFile, overlay.IdentityFile),
		ConfigFile:   pick(base.ConfigFile, overlay.ConfigFile),
	}
}

// clone returns a copy of c that shares nothing with it that merging or
// editing would change.
func (c *ConnectionConfig) clone() *ConnectionConfig {
	if c == nil {
		return nil
	}
	copied := *c
	copied.PasswordCommand = slices.Clone(c.PasswordCommand)
	copied.Databases = slices.Clone(c.Databases)
	copied.Tools = maps.Clone(c.Tools)
	if c.SSH != nil {
		ssh := *c.SSH
		copied.SSH = &ssh
	}
	return &copied
}
