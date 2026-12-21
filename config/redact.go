package config

// RedactedPassword is the text a password is shown as.
const RedactedPassword = "<redacted>"

// Redacted returns a copy of c with every password replaced by RedactedPassword, to
// be shown. Nothing else in a configuration is a password: a url never
// holds one.
func (c *Config) Redacted() *Config {
	if c == nil {
		return nil
	}
	shown := *c
	if c.Connections == nil {
		return &shown
	}
	shown.Connections = make(map[string]*ConnectionConfig, len(c.Connections))
	for name, conn := range c.Connections {
		copied := conn.clone()
		if copied != nil && copied.Password != nil {
			copied.Password = ptr(RedactedPassword)
		}
		shown.Connections[name] = copied
	}
	return &shown
}
