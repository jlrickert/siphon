package transport

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/engine"
	"github.com/kevinburke/ssh_config"
)

// SSHSettings is everything siphon's own SSH client needs to reach a host,
// with the ssh configuration already applied.
type SSHSettings struct {
	// Alias is the host as the route names it. Host keys are looked up
	// under HostName and Port, as ssh does.
	Alias    string
	HostName string
	Port     int
	User     string
	// IdentityFiles are private keys to offer, in order. When there are
	// none the usual ones in ~/.ssh are tried.
	IdentityFiles []string
	// IdentitiesOnly leaves the agent's other keys out.
	IdentitiesOnly bool
	// KnownHostsFiles hold the host keys that are trusted.
	KnownHostsFiles []string
}

// Address is the host and port to dial.
func (s SSHSettings) Address() string {
	return net.JoinHostPort(s.HostName, strconv.Itoa(s.Port))
}

// unsupported are the configuration keys that change how ssh reaches or
// trusts a host in ways siphon's client does not follow.
var unsupported = []string{
	"ProxyJump", "ProxyCommand", "ProxyUseFdpass",
	"CertificateFile", "HostKeyAlias", "KnownHostsCommand", "VerifyHostKeyDNS",
	"IdentityAgent", "PKCS11Provider", "SecurityKeyProvider",
	"HostbasedAuthentication", "CanonicalizeHostname",
	"HostKeyAlgorithms", "KexAlgorithms", "Ciphers", "MACs", "PubkeyAcceptedAlgorithms",
	"BindAddress", "BindInterface", "AddressFamily",
}

// noneMeansUnset are the keys whose value "none" says the key is not set.
var noneMeansUnset = map[string]bool{"ProxyJump": true, "ProxyCommand": true, "IdentityAgent": true}

// ResolveSSH works out how siphon's own client reaches an SSH host: the
// route's own values first, then the host's entry in the route's config
// file, or in ~/.ssh/config when it names none. It reads HostName, Port,
// User, IdentityFile, IdentitiesOnly, UserKnownHostsFile and
// StrictHostKeyChecking (yes or ask); a host that sets anything else that
// changes how it is reached or trusted gets ErrNeedsSSHProgram, never a
// connection made some other way than ssh would make it.
//
// Files named by an Include are read by the parser itself, and a Match block
// is only noticed in the file read here.
//
// Ported from the reference's runner/sshconfig.go.
func ResolveSSH(rt *toolkit.Runtime, route engine.SSHRoute) (SSHSettings, error) {
	settings := SSHSettings{Alias: route.Host, HostName: route.Host, Port: route.Port, User: route.User}
	if err := validateRoute(route); err != nil {
		return settings, err
	}
	home, _ := rt.GetHome()

	cfg, err := readSSHConfig(rt, route.ConfigFile, home)
	if err != nil {
		return settings, err
	}
	get := func(key string) string {
		if cfg == nil {
			return ""
		}
		value, _ := cfg.Get(route.Host, key)
		return value
	}
	for _, key := range unsupported {
		value := get(key)
		if value == "" || (noneMeansUnset[key] && strings.EqualFold(value, "none")) {
			continue
		}
		return settings, fmt.Errorf("%w: %s sets %s", ErrNeedsSSHProgram, route.Host, key)
	}
	switch strings.ToLower(get("StrictHostKeyChecking")) {
	case "", "yes", "ask":
		// Both mean an unknown key is not accepted silently.
	default:
		return settings, fmt.Errorf("%w: %s sets StrictHostKeyChecking %s", ErrNeedsSSHProgram, route.Host, get("StrictHostKeyChecking"))
	}
	if methods := strings.ToLower(get("PreferredAuthentications")); methods != "" && !strings.Contains(methods, "publickey") {
		return settings, fmt.Errorf("%w: %s does not use public keys", ErrNeedsSSHProgram, route.Host)
	}

	if name := get("HostName"); name != "" {
		if strings.Contains(name, "%") {
			return settings, fmt.Errorf("%w: %s has a HostName with tokens", ErrNeedsSSHProgram, route.Host)
		}
		settings.HostName = name
	}
	if settings.Port == 0 {
		if port := get("Port"); port != "" {
			if settings.Port, err = strconv.Atoi(port); err != nil || settings.Port <= 0 || settings.Port > 65535 {
				return settings, fmt.Errorf("ssh config: port %q of %s is not a port", port, route.Host)
			}
		}
	}
	if settings.Port == 0 {
		settings.Port = 22
	}
	if settings.User == "" {
		settings.User = get("User")
		if strings.Contains(settings.User, "%") {
			return settings, fmt.Errorf("%w: %s has a User with tokens", ErrNeedsSSHProgram, route.Host)
		}
	}
	if settings.User == "" {
		if settings.User, err = rt.GetUser(); err != nil || settings.User == "" {
			return settings, fmt.Errorf("ssh: no user given for %s, and the current user is unknown", route.Host)
		}
	}

	expand := func(path string) (string, error) {
		if strings.Contains(path, "%") || strings.Contains(path, "${") {
			return "", fmt.Errorf("%w: %s names a file with tokens (%s)", ErrNeedsSSHProgram, route.Host, path)
		}
		if path == "~" || strings.HasPrefix(path, "~/") {
			path = filepath.Join(home, path[1:])
		}
		return path, nil
	}
	switch {
	case route.IdentityFile != "":
		// As with ssh -i, which the program carrier pairs with
		// IdentitiesOnly.
		settings.IdentityFiles = []string{route.IdentityFile}
		settings.IdentitiesOnly = true
	case cfg != nil:
		files, _ := cfg.GetAll(route.Host, "IdentityFile")
		for _, file := range files {
			if strings.EqualFold(file, "none") {
				continue
			}
			path, err := expand(file)
			if err != nil {
				return settings, err
			}
			settings.IdentityFiles = append(settings.IdentityFiles, path)
		}
		settings.IdentitiesOnly = strings.EqualFold(get("IdentitiesOnly"), "yes")
	}

	if files := strings.Fields(get("UserKnownHostsFile")); len(files) > 0 {
		for _, file := range files {
			if strings.EqualFold(file, "none") {
				continue
			}
			path, err := expand(file)
			if err != nil {
				return settings, err
			}
			settings.KnownHostsFiles = append(settings.KnownHostsFiles, path)
		}
	} else {
		settings.KnownHostsFiles = []string{filepath.Join(home, ".ssh", "known_hosts"), "/etc/ssh/ssh_known_hosts"}
	}
	return settings, nil
}

// readSSHConfig parses the named config file, or the user's own when none is
// named. A missing file of the user's is no configuration at all.
func readSSHConfig(rt *toolkit.Runtime, file, home string) (*ssh_config.Config, error) {
	named := file != ""
	if !named {
		if home == "" {
			return nil, nil
		}
		file = filepath.Join(home, ".ssh", "config")
	}
	content, err := rt.ReadFile(file)
	if err != nil {
		if !named && errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("ssh config: %w", err)
	}
	cfg, err := ssh_config.DecodeBytes(content)
	if err != nil {
		return nil, fmt.Errorf("%w: %s cannot be read here: %v", ErrNeedsSSHProgram, file, err)
	}
	for _, host := range cfg.Hosts {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(host.String())), "match") {
			return nil, fmt.Errorf("%w: %s has a Match block", ErrNeedsSSHProgram, file)
		}
	}
	return cfg, nil
}
