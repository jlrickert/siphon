package transport

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jlrickert/cli-toolkit/toolkit"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

// sshOptions are what dialSSH needs besides where to connect.
type sshOptions struct {
	// Passphrase asks for the passphrase of an encrypted key file. When it
	// is nil nobody can be asked, and such a key is passed over.
	Passphrase func(file string) (string, error)
	// KeepAlive is how often the connection is checked. It defaults to 30
	// seconds.
	KeepAlive time.Duration
	// Timeout bounds reaching the host and logging in. It defaults to 20
	// seconds.
	Timeout time.Duration
}

// sshClient is a connection to an SSH host that siphon holds itself. Its
// DialContext reaches a host and port as the SSH host sees them, over a
// direct-tcpip channel: nothing listens on this machine.
//
// Ported from the reference's runner/sshclient.go.
type sshClient struct {
	client *ssh.Client
	done   chan struct{}

	mu         sync.Mutex
	diagnostic string
	closeOnce  sync.Once
}

// dialSSH connects and logs in. The host's key must be in the settings'
// known_hosts files: an unknown key is refused like a changed one, and
// nothing is ever added to those files.
//
// Key files, known_hosts and the ssh configuration are found through the
// runtime. The connection itself is a network dial, which the runtime does
// not cover.
func dialSSH(ctx context.Context, rt *toolkit.Runtime, settings SSHSettings, opts sshOptions) (*sshClient, error) {
	hostKeys, algorithms, err := hostKeyCheck(rt, settings)
	if err != nil {
		return nil, err
	}
	signers, skipped, agentConn := loadSigners(rt, settings, opts)
	if agentConn != nil {
		// The agent signs during the login and is not needed after it.
		defer func() { _ = agentConn.Close() }()
	}
	if len(signers) == 0 {
		reason := "no key in the agent or in ~/.ssh"
		if len(skipped) > 0 {
			reason = strings.Join(skipped, "; ")
		}
		return nil, fmt.Errorf("%w: nothing to log in to %s with: %s", ErrSSHLogin, settings.Alias, reason)
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	config := &ssh.ClientConfig{
		User:              settings.User,
		Auth:              []ssh.AuthMethod{ssh.PublicKeys(signers...)},
		HostKeyCallback:   hostKeys,
		HostKeyAlgorithms: algorithms,
		Timeout:           timeout,
	}

	address := settings.Address()
	dialer := net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, fmt.Errorf("reaching %s: %w", address, err)
	}
	// The handshake has no context of its own: a done context ends it by
	// closing the connection under it, and so does the timeout. A socket's
	// deadline is the kernel's, on the real clock, not the runtime's.
	_ = conn.SetDeadline(time.Now().Add(timeout))
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	sshConn, channels, requests, err := ssh.NewClientConn(conn, address, config)
	if !stop() && err == nil {
		_ = sshConn.Close()
		err = ctx.Err()
	}
	if err != nil {
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, describeSSHError(settings, err, skipped)
	}
	_ = conn.SetDeadline(time.Time{})

	c := &sshClient{client: ssh.NewClient(sshConn, channels, requests), done: make(chan struct{})}
	interval := opts.KeepAlive
	if interval <= 0 {
		interval = 30 * time.Second
	}
	go c.keepAlive(interval)
	return c, nil
}

// DialContext opens a connection to address as the SSH host reaches it. The
// name in address is resolved there, not here.
//
// An SSH channel has no deadlines, and database drivers set them, to give up
// on a server and to stop when their context ends. The connection returned
// is therefore one end of a pipe that has them, copied to and from the
// channel.
func (c *sshClient) DialContext(ctx context.Context, address string) (net.Conn, error) {
	channel, err := c.dialChannel(ctx, address)
	if err != nil {
		return nil, err
	}
	local, far := net.Pipe()
	go func() {
		_, _ = io.Copy(far, channel)
		_ = far.Close()
		_ = channel.Close()
	}()
	go func() {
		_, _ = io.Copy(channel, far)
		_ = channel.Close()
		_ = far.Close()
	}()
	return local, nil
}

// dialChannel opens the channel itself, for a caller that only copies.
func (c *sshClient) dialChannel(ctx context.Context, address string) (net.Conn, error) {
	conn, err := c.client.DialContext(ctx, "tcp", address)
	if err == nil {
		return conn, nil
	}
	var refused *ssh.OpenChannelError
	if errors.As(err, &refused) {
		message := fmt.Sprintf("the ssh host refused to open %s: %s", address, refused.Reason)
		if refused.Message != "" {
			message += " (" + refused.Message + ")"
		}
		c.mu.Lock()
		c.diagnostic = message
		c.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrRefused, message)
	}
	select {
	case <-c.done:
		return nil, fmt.Errorf("%w: opening %s: %v", ErrClosed, address, err)
	default:
	}
	return nil, fmt.Errorf("opening %s: %w", address, err)
}

// Diagnostic returns why the SSH host last refused a destination, if it did.
func (c *sshClient) Diagnostic() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.diagnostic
}

// Close ends the connection and every channel on it. It is safe to call more
// than once.
func (c *sshClient) Close() error {
	var err error
	c.closeOnce.Do(func() {
		close(c.done)
		err = c.client.Close()
	})
	return err
}

// keepAlive asks the host for a reply now and then, and gives the connection
// up when none comes: channels on a dead connection would otherwise wait for
// ever.
func (c *sshClient) keepAlive(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-ticker.C:
			if _, _, err := c.client.SendRequest("keepalive@openssh.com", true, nil); err != nil {
				c.mu.Lock()
				if c.diagnostic == "" {
					c.diagnostic = "the ssh connection was lost: " + err.Error()
				}
				c.mu.Unlock()
				_ = c.Close()
				return
			}
		}
	}
}

// hostKeyCheck returns the check of a host's key against the known_hosts
// files, and the key algorithms to ask the host for: those of the keys
// already known for it, so a host known by one kind of key is not refused
// for offering another kind first.
func hostKeyCheck(rt *toolkit.Runtime, settings SSHSettings) (ssh.HostKeyCallback, []string, error) {
	var files []string
	for _, file := range settings.KnownHostsFiles {
		if _, err := rt.Stat(file, true); err != nil {
			continue
		}
		// The knownhosts package opens files by path itself.
		path, err := rt.HostPath(file)
		if err != nil {
			return nil, nil, err
		}
		files = append(files, path)
	}
	known, err := knownhosts.New(files...)
	if err != nil {
		return nil, nil, fmt.Errorf("reading known hosts: %w", err)
	}

	check := func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		err := known(hostname, remote, key)
		var keyErr *knownhosts.KeyError
		if !errors.As(err, &keyErr) {
			return err
		}
		fingerprint := ssh.FingerprintSHA256(key)
		if len(keyErr.Want) > 0 {
			return fmt.Errorf("%w: the host key of %s has changed: it now offers %s %s, which is not the key in %s line %d",
				ErrHostKey, hostname, key.Type(), fingerprint, keyErr.Want[0].Filename, keyErr.Want[0].Line)
		}
		where := "a known_hosts file"
		if len(settings.KnownHostsFiles) > 0 {
			where = settings.KnownHostsFiles[0]
		}
		return fmt.Errorf("%w: the host key of %s is not known (%s %s); to trust it, add this line to %s: %s",
			ErrHostKey, hostname, key.Type(), fingerprint, where, knownhosts.Line([]string{knownhosts.Normalize(hostname)}, key))
	}

	// Asking about a key no host has makes the package list the ones it
	// knows for this host.
	var algorithms []string
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	probe, err := ssh.NewPublicKey(public)
	if err != nil {
		return nil, nil, err
	}
	var keyErr *knownhosts.KeyError
	if errors.As(known(settings.Address(), &net.TCPAddr{IP: net.IPv4zero}, probe), &keyErr) {
		seen := map[string]bool{}
		for _, want := range keyErr.Want {
			for _, algorithm := range keyAlgorithms(want.Key.Type()) {
				if !seen[algorithm] {
					seen[algorithm] = true
					algorithms = append(algorithms, algorithm)
				}
			}
		}
	}
	return check, algorithms, nil
}

// keyAlgorithms are the signature algorithms a host can prove a key of this
// type with.
func keyAlgorithms(keyType string) []string {
	if keyType == ssh.KeyAlgoRSA {
		return []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA}
	}
	return []string{keyType}
}

// loadSigners collects the keys to log in with, in the order ssh offers
// them: the agent's, then key files. With IdentitiesOnly only the named
// files count, though the agent may still do the signing for one of them.
// The second result says why keys that were asked for could not be used.
// The third is the connection to the agent, when there is one: its signers
// work until the caller closes it.
func loadSigners(rt *toolkit.Runtime, settings SSHSettings, opts sshOptions) ([]ssh.Signer, []string, io.Closer) {
	var signers []ssh.Signer
	var skipped []string
	have := map[string]bool{}
	add := func(signer ssh.Signer) {
		key := string(signer.PublicKey().Marshal())
		if !have[key] {
			have[key] = true
			signers = append(signers, signer)
		}
	}

	var held []ssh.Signer
	var agentConn io.Closer
	if socket := rt.Get("SSH_AUTH_SOCK"); socket != "" {
		// The agent's socket is a host path, like the tool sockets.
		if conn, err := net.Dial("unix", socket); err == nil {
			agentConn = conn
			held, _ = agent.NewClient(conn).Signers()
		}
	}
	if !settings.IdentitiesOnly {
		for _, signer := range held {
			add(signer)
		}
	}

	files := settings.IdentityFiles
	explicit := len(files) > 0
	if !explicit {
		if home, err := rt.GetHome(); err == nil && home != "" {
			for _, name := range []string{"id_ed25519", "id_ecdsa", "id_rsa"} {
				files = append(files, filepath.Join(home, ".ssh", name))
			}
		}
	}
	for _, file := range files {
		content, err := rt.ReadFile(file)
		if err != nil {
			if explicit {
				skipped = append(skipped, fmt.Sprintf("%s cannot be read", file))
			}
			continue
		}
		signer, err := ssh.ParsePrivateKey(content)
		var locked *ssh.PassphraseMissingError
		switch {
		case err == nil:
			add(signer)
		case errors.As(err, &locked):
			if fromAgent := agentSigner(held, locked.PublicKey); fromAgent != nil {
				add(fromAgent)
				continue
			}
			if opts.Passphrase == nil {
				skipped = append(skipped, fmt.Sprintf("%s needs a passphrase and nobody can be asked; add it to the ssh agent", file))
				continue
			}
			passphrase, err := opts.Passphrase(file)
			if err != nil {
				skipped = append(skipped, fmt.Sprintf("%s: %v", file, err))
				continue
			}
			signer, err = ssh.ParsePrivateKeyWithPassphrase(content, []byte(passphrase))
			if err != nil {
				skipped = append(skipped, fmt.Sprintf("%s: wrong passphrase", file))
				continue
			}
			add(signer)
		default:
			skipped = append(skipped, fmt.Sprintf("%s is not a private key siphon can read", file))
		}
	}
	return signers, skipped, agentConn
}

// agentSigner returns the agent's signer for a public key, if it holds it.
func agentSigner(held []ssh.Signer, key ssh.PublicKey) ssh.Signer {
	if key == nil {
		return nil
	}
	for _, signer := range held {
		if bytes.Equal(signer.PublicKey().Marshal(), key.Marshal()) {
			return signer
		}
	}
	return nil
}

// describeSSHError says what a failed handshake means to whoever configured
// the connection.
func describeSSHError(settings SSHSettings, err error, skipped []string) error {
	if errors.Is(err, ErrHostKey) {
		return err
	}
	text := err.Error()
	if strings.Contains(text, "unable to authenticate") {
		message := fmt.Sprintf("%s refused every key offered for user %s", settings.Address(), settings.User)
		if len(skipped) > 0 {
			message += " (not offered: " + strings.Join(skipped, "; ") + ")"
		}
		return fmt.Errorf("%w: %s", ErrSSHLogin, message)
	}
	// The package wraps the host key callback's error in its own words.
	text = strings.TrimPrefix(text, "ssh: handshake failed: ")
	return errors.New(text)
}
