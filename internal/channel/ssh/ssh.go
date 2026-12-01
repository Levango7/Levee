// Package ssh implements the SSH transport for LEVEE's channel abstraction
// layer. It provides an SSHChannel that satisfies the channel.Channel interface
// using golang.org/x/crypto/ssh as the underlying transport, plus an SSHFactory
// that registers itself with the channel registry under the "ssh" type
// identifier.
//
// The implementation supports:
//   - password and private-key authentication (encrypted keys via passphrase);
//   - known_hosts verification with optional strict-host-check toggle;
//   - command execution with full stdout/stderr/exit-code capture, with
//     optional passwordless-sudo privilege escalation (Config.BecomeMethod);
//   - file upload/download via the SFTP-free `cat` pipe strategy;
//   - context-aware connect/exec with cancellation.
//
// All public types are safe for concurrent use once Connect has returned,
// mirroring the guarantees documented on the channel.Channel interface.
package ssh

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/nexus/levee/internal/channel"
)

// Compile-time assertion that SSHChannel implements channel.Channel.
var _ channel.Channel = (*SSHChannel)(nil)

// Compile-time assertion that SSHFactory implements channel.ChannelFactory.
var _ channel.ChannelFactory = (*SSHFactory)(nil)

// DefaultPort is the default TCP port used when Target.Port() returns zero.
const DefaultPort = 22

// DefaultConnectTimeout is the default ceiling on one connect operation
// (TCP dial + SSH handshake) when the caller does not supply a per-channel
// timeout via Config.ConnectTimeout.
const DefaultConnectTimeout = 30 * time.Second

// BecomeMethodSudo is the only supported Config.BecomeMethod value today.
const BecomeMethodSudo = "sudo"

// Config carries the tunable parameters for an SSH channel. The zero value is
// not usable; callers should use NewConfig or populate at least the fields
// relevant to their authentication strategy.
type Config struct {
	// Port overrides the target's port when non-zero. Leave zero to honour
	// Target.Port() (and fall back to DefaultPort when that is also zero).
	Port int

	// ConnectTimeout bounds one connect operation: the TCP dial AND the SSH
	// handshake. Zero means use DefaultConnectTimeout; a negative value
	// disables the timeout (no deadline on the connect at all).
	ConnectTimeout time.Duration

	// KnownHostsPath is the path to a known_hosts file used for host-key
	// verification. When empty while StrictHostCheck is true, Connect fails
	// with an error explaining how to provision the file (via ssh-keyscan);
	// it never silently downgrades to insecure mode.
	KnownHostsPath string

	// StrictHostCheck governs host-key verification. When true (the LEVEE
	// default) the server's host key must be present in KnownHostsPath;
	// unknown or mismatched keys abort the handshake. When false the server's
	// host key is accepted without verification (insecure, suitable for
	// tests / lab environments).
	StrictHostCheck bool

	// AuthMethod selects the authentication strategy. Valid non-empty values
	// are "key", "password", "key+password" and "password+key". When empty,
	// the implementation infers the strategy from the populated
	// CredentialRef fields (key when KeyPath is set, password otherwise).
	AuthMethod string

	// KeyPath is the fallback private-key path used only when the resolved
	// credential has no key and either key auth is explicitly requested or
	// the credential carries no other authentication material. An explicit
	// CredentialRef.KeyPath always wins.
	KeyPath string

	// BecomeMethod selects privilege escalation for Exec. The empty string
	// (the default) disables escalation: commands run as the connecting user.
	// Only BecomeMethodSudo ("sudo") is supported today; any other non-empty
	// value makes Exec fail closed with an error rather than silently running
	// unprivileged.
	//
	// IMPORTANT: sudo escalation requires passwordless (NOPASSWD) sudo rights
	// on the target for the connecting user. There is no interactive password
	// prompt or key-based askpass support in the MVP: -n is passed to sudo so
	// a password prompt fails fast instead of hanging the session.
	BecomeMethod string

	// BecomeUser is the account BecomeMethod escalates to. Empty means root
	// (sudo's default). It is ignored when BecomeMethod is empty.
	BecomeUser string

	// HostKeyCallback, when non-nil, overrides the host-key verification
	// derived from KnownHostsPath / StrictHostCheck. It is primarily
	// intended for tests that want to inject an in-memory verifier.
	HostKeyCallback ssh.HostKeyCallback
}

// --- process-wide defaults --------------------------------------------------

// defaultDefaultsMu guards the process-wide defaults below. They exist so
// that the application bootstrap can plumb the loaded configuration
// (channel.ssh.strict_host_check / channel.ssh.known_hosts /
// channel.ssh.become_method / channel.ssh.become_user /
// channel.ssh.auth_method / channel.ssh.port / channel.ssh.connect_timeout)
// into this package before the first connection, without the transport
// having to depend on the
// config package (which would create an import cycle).
var (
	defaultsMu sync.RWMutex

	// defaultStrict mirrors channel.ssh.strict_host_check. The zero state is
	// strict-by-default: LEVEE verifies host keys unless the operator opts out.
	defaultStrict = true

	// defaultKnownHosts mirrors channel.ssh.known_hosts. When empty,
	// DefaultKnownHostsPath() (~/.ssh/known_hosts) is used at NewConfig time.
	defaultKnownHosts string

	// defaultBecomeMethod mirrors channel.ssh.become_method. Empty disables
	// privilege escalation for every Exec on channels created via NewConfig.
	defaultBecomeMethod string

	// defaultBecomeUser mirrors channel.ssh.become_user. Empty means root.
	defaultBecomeUser string

	// defaultAuthMethod mirrors channel.ssh.auth_method. Empty means infer
	// from the credential (the historical behaviour); a non-empty value is
	// honoured verbatim by buildAuthMethods and fails closed when the
	// credential cannot serve it.
	defaultAuthMethod string

	// defaultPort mirrors channel.ssh.port. Zero means "unset": the target's
	// own port (then DefaultPort) wins, so the shipped default cannot
	// silently override per-target ports.
	defaultPort int

	// defaultConnectTimeout mirrors channel.ssh.connect_timeout. Zero means
	// "unset": NewConfig falls back to DefaultConnectTimeout.
	defaultConnectTimeout time.Duration

	// defaultKeyPath mirrors channel.ssh.key_path. It is a fallback, never an
	// override for a key carried by the resolved target credential.
	defaultKeyPath string

	// defaultPoolSize mirrors channel.ssh.pool_size. Zero leaves the pool's
	// historical DefaultMaxPerTarget in force.
	defaultPoolSize int
)

// SetDefaultConfig overrides the process-wide SSH defaults used by NewConfig
// (and therefore by SSHFactory.Create and SSHPool.newAndConnect). It must be
// called once during application bootstrap, before any channel is created.
//
// A strictHostCheck value of true enforces host-key verification against
// knownHostsPath; false accepts any host key (insecure, lab use only).
// When knownHostsPath is empty, DefaultKnownHostsPath() (~/.ssh/known_hosts)
// is used automatically.
//
// becomeMethod / becomeUser plumb the privilege-escalation defaults:
// becomeMethod is "" (disabled) or BecomeMethodSudo; becomeUser is the
// escalation target ("" = root). See Config.BecomeMethod for the security
// caveats (NOPASSWD required, -n fail-fast).
//
// authMethod / port / connectTimeout plumb the remaining channel.ssh knobs
// (the D-9 wiring): authMethod "" means infer from the credential, port 0
// means honour the target's own port, connectTimeout 0 means
// DefaultConnectTimeout. Passing the zero values is therefore a no-op for
// all three — which is how the shipped config defaults keep pre-existing
// deployments on the historical behaviour while an explicit value finally
// reaches the transport.
//
// This is the seam through which cfg.Channel.SSH reaches the transport: the
// bootstrap in cmd/ should forward strict_host_check, known_hosts,
// become_method, become_user, auth_method, port and connect_timeout here
// after config.Load.
func SetDefaultConfig(strictHostCheck bool, knownHostsPath, becomeMethod, becomeUser, authMethod string, port int, connectTimeout time.Duration) {
	defaultsMu.Lock()
	defer defaultsMu.Unlock()
	defaultStrict = strictHostCheck
	defaultKnownHosts = knownHostsPath
	defaultBecomeMethod = becomeMethod
	defaultBecomeUser = becomeUser
	defaultAuthMethod = authMethod
	defaultPort = port
	defaultConnectTimeout = connectTimeout
}

// SetDefaultKeyPath installs the fallback private-key path from
// channel.ssh.key_path. A key explicitly carried by a target credential takes
// precedence. It must be called before any channel is created.
func SetDefaultKeyPath(keyPath string) {
	defaultsMu.Lock()
	defer defaultsMu.Unlock()
	defaultKeyPath = keyPath
}

// SetDefaultPoolSize installs the fallback per-target SSH pool concurrency
// from channel.ssh.pool_size. Zero keeps DefaultMaxPerTarget; an explicit
// PoolConfig.MaxPerTarget takes precedence.
func SetDefaultPoolSize(poolSize int) {
	defaultsMu.Lock()
	defer defaultsMu.Unlock()
	defaultPoolSize = poolSize
}

// DefaultPoolSize returns the configured fallback pool size, or zero when
// channel.ssh.pool_size is unset.
func DefaultPoolSize() int {
	defaultsMu.RLock()
	defer defaultsMu.RUnlock()
	return defaultPoolSize
}

// sshDefaults snapshots the process-wide SSH defaults.
type sshDefaults struct {
	strict         bool
	knownHosts     string
	becomeMethod   string
	becomeUser     string
	authMethod     string
	port           int
	connectTimeout time.Duration
	keyPath        string
	poolSize       int
}

// currentDefaults returns the current process-wide defaults. Used by NewConfig
// and by tests that temporarily override them.
func currentDefaults() sshDefaults {
	defaultsMu.RLock()
	defer defaultsMu.RUnlock()
	return sshDefaults{
		strict:         defaultStrict,
		knownHosts:     defaultKnownHosts,
		becomeMethod:   defaultBecomeMethod,
		becomeUser:     defaultBecomeUser,
		authMethod:     defaultAuthMethod,
		port:           defaultPort,
		connectTimeout: defaultConnectTimeout,
		keyPath:        defaultKeyPath,
		poolSize:       defaultPoolSize,
	}
}

// DefaultKnownHostsPath returns the conventional per-user known_hosts location
// ($HOME/.ssh/known_hosts). It returns "" when the home directory cannot be
// determined; callers then surface an explicit configuration error instead of
// silently downgrading security.
func DefaultKnownHostsPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".ssh", "known_hosts")
}

// NewConfig returns a Config populated with LEVEE's defaults: 30 s connect
// timeout, strict host checking ENABLED (secure-by-default) against the
// process-wide known_hosts path set via SetDefaultConfig, falling back to
// ~/.ssh/known_hosts. Port is left zero so that Target.Port() is honoured;
// when the target port is also zero the channel falls back to DefaultPort at
// dial time.
// Callers should treat the returned value as a starting point and override
// fields as needed.
func NewConfig() *Config {
	d := currentDefaults()
	knownHosts := d.knownHosts
	if knownHosts == "" {
		knownHosts = DefaultKnownHostsPath()
	}
	// 0 means "unset": keep the channel's own default so an operator who
	// never touched connect_timeout gets the historical 30s, not a silent
	// behaviour change.
	connectTimeout := d.connectTimeout
	if connectTimeout == 0 {
		connectTimeout = DefaultConnectTimeout
	}
	return &Config{
		ConnectTimeout:  connectTimeout,
		StrictHostCheck: d.strict,
		KnownHostsPath:  knownHosts,
		BecomeMethod:    d.becomeMethod,
		BecomeUser:      d.becomeUser,
		AuthMethod:      d.authMethod,
		KeyPath:         d.keyPath,
		Port:            d.port,
	}
}

// SSHChannel is a live SSH session bound to a single channel.Target. It
// implements channel.Channel by delegating to golang.org/x/crypto/ssh.
//
// A channel owns exactly one *ssh.Client; concurrent Exec / Upload / Download
// calls open independent sessions over the same multiplexed client connection,
// mirroring OpenSSH ControlMaster multiplexing.
type SSHChannel struct {
	target channel.Target
	cfg    *Config

	mu        sync.Mutex
	client    *ssh.Client
	connected bool
	closed    bool
}

// SSHFactory builds SSHChannel instances for any channel.Target whose Type()
// returns "ssh". It carries no mutable state and is safe to share across
// goroutines.
type SSHFactory struct{}

// Create returns a new, unconnected SSHChannel for the given target. The
// caller is responsible for invoking Connect before use.
func (f *SSHFactory) Create(target channel.Target) (channel.Channel, error) {
	if target == nil {
		return nil, fmt.Errorf("ssh: target is nil")
	}
	if target.Type() != "ssh" {
		return nil, fmt.Errorf("ssh: target type %q is not %q", target.Type(), "ssh")
	}
	cfg := NewConfig()
	return &SSHChannel{target: target, cfg: cfg}, nil
}

// NewChannel returns a new SSHChannel bound to the given target with the
// provided config. It is intended for callers that need to override defaults
// (e.g. inject a HostKeyCallback for tests). The returned channel is not
// connected; the caller must invoke Connect.
func NewChannel(target channel.Target, cfg *Config) (*SSHChannel, error) {
	if target == nil {
		return nil, fmt.Errorf("ssh: target is nil")
	}
	if cfg == nil {
		cfg = NewConfig()
	}
	return &SSHChannel{target: target, cfg: cfg}, nil
}

// effectivePort returns the port to dial for this channel, honouring Config
// overrides and falling back to the target's port and then DefaultPort.
func (c *SSHChannel) effectivePort() int {
	if c.cfg.Port != 0 {
		return c.cfg.Port
	}
	if p := c.target.Port(); p != 0 {
		return p
	}
	return DefaultPort
}

// hostPort returns the "host:port" string used for dialing and pool keys.
func (c *SSHChannel) hostPort() string {
	return net.JoinHostPort(c.target.Host(), fmt.Sprintf("%d", c.effectivePort()))
}

// effectiveConnectTimeout maps the channel's timeout semantics onto the
// deadline applied to one connect operation:
//
//	0    → DefaultConnectTimeout (the channel's 30s ceiling)
//	> 0  → that value
//	< 0  → no timeout at all ("disabled")
//
// The negative case is normalised to zero because net.Dialer treats a
// NEGATIVE timeout as an already-expired deadline ("including negative, for
// historical reasons" in net/dial.go): passing it through would turn
// "disable the timeout" into "fail every connection instantly".
func effectiveConnectTimeout(d time.Duration) time.Duration {
	switch {
	case d == 0:
		return DefaultConnectTimeout
	case d < 0:
		return 0
	default:
		return d
	}
}

// Connect establishes the SSH transport session. It is idempotent: calling
// Connect on an already-connected channel is a no-op that returns nil.
//
// The connect respects ctx and the channel's ConnectTimeout (the tighter of
// the two wins); when either is cancelled before the handshake completes any
// partial state is released and the corresponding error is returned.
func (c *SSHChannel) Connect(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.connected && c.client != nil {
		return nil
	}
	if c.closed {
		return fmt.Errorf("ssh: channel is closed")
	}

	cred := c.target.Credentials()
	authMethods, err := c.buildAuthMethods(cred)
	if err != nil {
		return fmt.Errorf("ssh: build auth methods: %w", err)
	}

	hostKeyCb, err := c.buildHostKeyCallback()
	if err != nil {
		return fmt.Errorf("ssh: build host key callback: %w", err)
	}

	// ConnectTimeout bounds the whole connect operation — the TCP dial AND
	// the SSH handshake. x/crypto/ssh's ClientConfig.Timeout is ignored by
	// ssh.NewClientConn (only ssh.Dial honours it), so the deadline is
	// carried by the context; the same shape the WinRM pool uses for its
	// connectCtx.
	timeout := effectiveConnectTimeout(c.cfg.ConnectTimeout)
	connectCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		connectCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	config := &ssh.ClientConfig{
		User:            cred.Username,
		Auth:            authMethods,
		HostKeyCallback: hostKeyCb,
		Timeout:         timeout,
	}

	addr := c.hostPort()
	dialer := &net.Dialer{}
	conn, err := dialer.DialContext(connectCtx, "tcp", addr)
	if err != nil {
		if ctxErr := connectCtx.Err(); ctxErr != nil && ctx.Err() == nil {
			// Our own connect deadline fired while the caller's context is
			// still alive: name it instead of reporting a bare "i/o timeout".
			return fmt.Errorf("ssh: connect timeout %s exceeded: %w", timeout, ctxErr)
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return fmt.Errorf("ssh: dial %s: %w", addr, err)
	}
	// Ensure conn is closed if anything fails before the client is assigned.
	defer func() {
		if c.client == nil && conn != nil {
			_ = conn.Close()
		}
	}()

	// Wrap the conn so that the SSH handshake also respects the connect
	// context. ssh.NewClientConn does not take a context; we race it against
	// connectCtx.Done() and close the underlying TCP conn on cancellation to
	// unblock the handshake.
	type newConnResult struct {
		client *ssh.Client
		err    error
	}
	resultCh := make(chan newConnResult, 1)
	go func() {
		sc, chans, reqs, err := ssh.NewClientConn(conn, addr, config)
		if err != nil {
			resultCh <- newConnResult{nil, err}
			return
		}
		resultCh <- newConnResult{ssh.NewClient(sc, chans, reqs), nil}
	}()

	select {
	case res := <-resultCh:
		if res.err != nil {
			_ = conn.Close()
			return fmt.Errorf("ssh: handshake %s: %w", addr, res.err)
		}
		c.client = res.client
		c.connected = true
		return nil
	case <-connectCtx.Done():
		// Closing the underlying TCP conn forces NewClientConn to error out;
		// the goroutine will then deliver its result into the buffered channel
		// and exit. We do not wait for it to avoid blocking the caller.
		_ = conn.Close()
		if ctx.Err() == nil {
			// The caller's context is still alive: our connect timeout is
			// what ended the attempt.
			return fmt.Errorf("ssh: connect timeout %s exceeded: %w", timeout, connectCtx.Err())
		}
		return ctx.Err()
	}
}

// buildExecCommand returns the command line that Exec should run for raw,
// applying cfg's privilege-escalation (become) settings. It is a pure
// function so the wrapping rules can be unit-tested without a live channel.
//
// With BecomeMethod empty, raw is returned unchanged. With BecomeMethodSudo,
// raw is wrapped as
//
//	sudo -n -H [-u <shell-quoted BecomeUser>] -- bash -c <shell-quoted raw>
//
// so the original command runs inside bash under the escalation target.
// Both BecomeUser and raw are shell-quoted: BecomeUser originates from the
// (operator-editable) config, so leaving it unquoted would let a malicious
// config value inject arbitrary shell before the `--` separator.
// -H sets HOME for the target user and -n makes sudo fail immediately instead
// of blocking on a password prompt. Upload / Download deliberately bypass
// this wrapper: they transfer files as the connecting account via `cat`, and
// escalating file transfers is out of scope for the MVP.
func buildExecCommand(raw string, cfg *Config) (string, error) {
	switch method := strings.ToLower(strings.TrimSpace(cfg.BecomeMethod)); method {
	case "":
		return raw, nil
	case BecomeMethodSudo:
		if cfg.BecomeUser == "" {
			return fmt.Sprintf("sudo -n -H -- bash -c %s", shellQuote(raw)), nil
		}
		return fmt.Sprintf("sudo -n -H -u %s -- bash -c %s", shellQuote(cfg.BecomeUser), shellQuote(raw)), nil
	default:
		// Fail closed: an operator explicitly requested escalation; silently
		// running unprivileged would mask a misconfiguration.
		return "", fmt.Errorf("ssh: unsupported become_method %q (only %q is supported)", cfg.BecomeMethod, BecomeMethodSudo)
	}
}

// buildAuthMethods translates the CredentialRef into a slice of ssh.AuthMethod
// according to Config.AuthMethod (with sensible inference when empty).
func (c *SSHChannel) buildAuthMethods(cred channel.CredentialRef) ([]ssh.AuthMethod, error) {
	method := c.cfg.AuthMethod
	keyPath := cred.KeyPath
	if keyPath == "" {
		keyPath = c.cfg.KeyPath
	}
	if method == "" {
		if cred.KeyPath != "" || (cred.Password == "" && keyPath != "") {
			method = "key"
		} else {
			method = "password"
		}
	}

	var methods []ssh.AuthMethod
	switch strings.ToLower(method) {
	case "password", "pwd":
		if cred.Password == "" {
			return nil, fmt.Errorf("ssh: password auth requested but no password provided")
		}
		methods = append(methods, ssh.Password(cred.Password))
	case "key", "publickey":
		if keyPath == "" {
			return nil, fmt.Errorf("ssh: key auth requested but no key path provided")
		}
		cred.KeyPath = keyPath
		am, err := loadKeyAuthMethod(cred)
		if err != nil {
			return nil, err
		}
		methods = append(methods, am)
	case "key+password", "password+key":
		// Try key first, fall back to password. Useful when a host accepts
		// either but the operator wants both attempted.
		if keyPath != "" {
			cred.KeyPath = keyPath
			if am, err := loadKeyAuthMethod(cred); err == nil {
				methods = append(methods, am)
			}
		}
		if cred.Password != "" {
			methods = append(methods, ssh.Password(cred.Password))
		}
		if len(methods) == 0 {
			return nil, fmt.Errorf("ssh: no usable auth credentials for %q", method)
		}
	default:
		return nil, fmt.Errorf("ssh: unknown auth method %q", method)
	}
	return methods, nil
}

// loadKeyAuthMethod reads the private key at cred.KeyPath, optionally
// decrypting it with cred.KeyPassphrase, and returns the corresponding
// ssh.AuthMethod (public key).
func loadKeyAuthMethod(cred channel.CredentialRef) (ssh.AuthMethod, error) {
	if cred.KeyPath == "" {
		return nil, fmt.Errorf("ssh: key auth requested but no key path provided")
	}
	keyBytes, err := os.ReadFile(cred.KeyPath)
	if err != nil {
		return nil, fmt.Errorf("ssh: read key %s: %w", cred.KeyPath, err)
	}
	var signer ssh.Signer
	if cred.KeyPassphrase == "" {
		signer, err = ssh.ParsePrivateKey(keyBytes)
	} else {
		signer, err = ssh.ParsePrivateKeyWithPassphrase(keyBytes, []byte(cred.KeyPassphrase))
	}
	if err != nil {
		return nil, fmt.Errorf("ssh: parse key %s: %w", cred.KeyPath, err)
	}
	return ssh.PublicKeys(signer), nil
}

// buildHostKeyCallback returns the ssh.HostKeyCallback to use for this channel.
// Precedence: Config.HostKeyCallback > known_hosts file > insecure (insecure
// only when StrictHostCheck is false). In strict mode a missing known_hosts
// file, an unknown host key or a changed host key all abort Connect with an
// error that explains how to provision the key via ssh-keyscan; strict mode
// never silently downgrades to insecure.
func (c *SSHChannel) buildHostKeyCallback() (ssh.HostKeyCallback, error) {
	if c.cfg.HostKeyCallback != nil {
		return c.cfg.HostKeyCallback, nil
	}
	if !c.cfg.StrictHostCheck {
		// Insecure: accept any host key. Suitable for lab / test environments.
		return ssh.InsecureIgnoreHostKey(), nil // #nosec G106 -- explicit StrictHostCheck=false lab opt-in; strict mode never downgrades
	}
	path := c.cfg.KnownHostsPath
	if path == "" {
		return nil, fmt.Errorf("ssh: strict host checking is enabled but no known_hosts path is configured; set channel.ssh.known_hosts or create %s", DefaultKnownHostsPath())
	}
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("ssh: strict host checking is enabled but known_hosts file %s is not readable (%v); trust hosts by running e.g.: ssh-keyscan -H <hostname> >> %s", path, err, path)
	}
	cb, err := knownhosts.New(path)
	if err != nil {
		return nil, fmt.Errorf("ssh: load known_hosts %s: %w", path, err)
	}
	// Wrap the knownhosts callback so first-connect failures carry actionable
	// remediation instead of the bare "knownhosts: key is unknown" error.
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		lookup := hostname
		// x/crypto/ssh/knownhosts parses the address it is handed with
		// SplitHostPort, so this callback's hostname must be in host:port form
		// even for the default port. The SSH handshake normally supplies it,
		// but a bare host would otherwise fail every strict check with a
		// misleading "missing port in address" on a perfectly trusted host.
		//
		// An EMPTY hostname is the opposite case: knownhosts then falls back to
		// the peer address, so hand it the remote rather than synthesising
		// ":port" — that would look up the empty host and report a trusted key
		// as untrusted.
		if lookup == "" {
			if remote != nil {
				lookup = remote.String()
			}
		} else if _, _, err := net.SplitHostPort(lookup); err != nil {
			port := DefaultPort
			if c.target != nil && c.target.Port() != 0 {
				port = c.target.Port()
			}
			lookup = net.JoinHostPort(strings.Trim(lookup, "[]"), fmt.Sprintf("%d", port))
		}
		if err := cb(lookup, remote, key); err != nil {
			host := scanTarget(hostname, remote)
			return fmt.Errorf("ssh: host key verification failed for %s (host key not trusted by %s): if this is the expected host, add its key with: ssh-keyscan -H %s >> %s; if the key CHANGED, investigate before overriding",
				host, path, host, path)
		}
		return nil
	}, nil
}

// scanTarget returns the hostname to embed in remediation messages: the SSH
// hostname when set ([host]:port for non-standard ports), else the remote
// network address. The port suffix is stripped so the string can be pasted
// into ssh-keyscan.
func scanTarget(hostname string, remote net.Addr) string {
	candidate := hostname
	if candidate == "" && remote != nil {
		candidate = remote.String()
	}
	if candidate == "" {
		return "<hostname>"
	}
	if h, _, err := net.SplitHostPort(candidate); err == nil && h != "" {
		return h
	}
	return strings.Trim(candidate, "[]")
}

// syncBuffer guards a bytes.Buffer that the SSH library fills from its own
// goroutine while Exec reads it.
//
// x/crypto/ssh turns Session.Stdout/Stderr into copy funcs (io.Copy from the
// channel) and only joins them inside Session.Wait — which Session.Run calls.
// Exec's ctx-cancellation branch never reaches that Wait: it closes the session
// and reads the captured output while the copy goroutine may still be writing.
// bytes.Buffer is explicitly not safe for concurrent use, so that read/write
// pair is a data race (it is what `-race` reports on the cancel path).
//
// The mutex makes the access well-defined. It does not make the result
// complete: output captured after cancellation is whatever had already
// arrived, which is the best available without blocking a cancelled call.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write satisfies the io.Writer that x/crypto/ssh hands to io.Copy.
func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// String returns the bytes captured so far.
func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Exec runs cmd on the target and returns its full result. Exec blocks until
// the command terminates or ctx is cancelled. When ctx is cancelled after the
// session has started the remote process is sent SIGKILL via Close.
//
// When Config.BecomeMethod is set (sudo), cmd is wrapped for privilege
// escalation before execution; see buildExecCommand. Escalation requires
// passwordless (NOPASSWD) sudo rights for the connecting user — there is no
// interactive prompt or key-based askpass in the MVP, and sudo's -n flag
// makes a missing NOPASSWD rule fail fast instead of hanging.
func (c *SSHChannel) Exec(ctx context.Context, cmd string) (*channel.ExecResult, error) {
	if err := c.ensureConnected(); err != nil {
		return nil, err
	}

	c.mu.Lock()
	client := c.client
	c.mu.Unlock()
	if client == nil {
		return nil, fmt.Errorf("ssh: not connected")
	}

	// Single choke point for privilege escalation. Upload / Download are
	// intentionally not wrapped (see buildExecCommand).
	runCmd, err := buildExecCommand(cmd, c.cfg)
	if err != nil {
		return nil, err
	}

	session, err := client.NewSession()
	if err != nil {
		return nil, fmt.Errorf("ssh: new session: %w", err)
	}
	defer func() { _ = session.Close() }()

	// Capture stdout and stderr separately so we can populate ExecResult
	// faithfully. We use pipes rather than CombinedOutput to keep the two
	// streams distinct for audit.
	//
	// syncBuffer rather than bytes.Buffer: the library's copy goroutine can
	// still be writing when the cancellation branch below reads, and that path
	// never joins the goroutine. See syncBuffer.
	var stdout, stderr syncBuffer
	session.Stdout = &stdout
	session.Stderr = &stderr

	start := time.Now()
	// Run the command in a goroutine so we can race it against ctx.Done().
	type execResult struct {
		err error
	}
	doneCh := make(chan execResult, 1)
	go func() {
		doneCh <- execResult{session.Run(runCmd)}
	}()

	select {
	case res := <-doneCh:
		duration := time.Since(start)
		result := &channel.ExecResult{
			Stdout:   stdout.String(),
			Stderr:   stderr.String(),
			Duration: duration,
		}
		if res.err == nil {
			result.ExitCode = 0
			return result, nil
		}
		// ssh.ExitError carries the remote exit code.
		var exitErr *ssh.ExitError
		if errors.As(res.err, &exitErr) {
			result.ExitCode = exitErr.ExitStatus()
			return result, nil
		}
		// Non-exit error (e.g. channel closed): report it but still return
		// captured output for diagnostics.
		result.ExitCode = -1
		return result, fmt.Errorf("ssh: exec %q: %w", cmd, res.err)
	case <-ctx.Done():
		// Cancellation: tear down the session to signal the remote process.
		_ = session.Close()
		return &channel.ExecResult{
			ExitCode: -1,
			Stdout:   stdout.String(),
			Stderr:   stderr.String(),
			Duration: time.Since(start),
		}, ctx.Err()
	}
}

// Upload streams the content of r to remotePath on the target. The remote
// file is created (or overwritten) by piping the content through the remote
// `cat` command, which is available on every POSIX target LEVEE supports.
// Upload blocks until the transfer completes or ctx is cancelled.
//
// The implementation reads the entire content into memory before sending it
// over the channel. This is acceptable for LEVEE's use case (config files,
// small scripts); a streaming variant would require chunked writes with
// periodic ctx checks.
func (c *SSHChannel) Upload(ctx context.Context, remotePath string, content io.Reader) error {
	if err := c.ensureConnected(); err != nil {
		return err
	}

	c.mu.Lock()
	client := c.client
	c.mu.Unlock()
	if client == nil {
		return fmt.Errorf("ssh: not connected")
	}

	payload, err := io.ReadAll(content)
	if err != nil {
		return fmt.Errorf("ssh: read upload content: %w", err)
	}

	session, err := client.NewSession()
	if err != nil {
		return fmt.Errorf("ssh: new session: %w", err)
	}
	defer func() { _ = session.Close() }()

	// StdinPipe must be obtained before Start. We pipe the payload via
	// stdin rather than embedding it in the command line to avoid quoting
	// issues and command-line length limits.
	stdin, err := session.StdinPipe()
	if err != nil {
		return fmt.Errorf("ssh: stdin pipe: %w", err)
	}

	cmd := fmt.Sprintf("cat > %s", shellQuote(remotePath))
	if err := session.Start(cmd); err != nil {
		return fmt.Errorf("ssh: start cat: %w", err)
	}

	type uploadResult struct{ err error }
	doneCh := make(chan uploadResult, 1)
	go func() {
		if _, err := stdin.Write(payload); err != nil {
			_ = stdin.Close()
			doneCh <- uploadResult{err}
			return
		}
		if err := stdin.Close(); err != nil {
			doneCh <- uploadResult{err}
			return
		}
		doneCh <- uploadResult{session.Wait()}
	}()

	select {
	case res := <-doneCh:
		if res.err != nil {
			return fmt.Errorf("ssh: upload %s: %w", remotePath, res.err)
		}
		return nil
	case <-ctx.Done():
		_ = session.Close()
		return ctx.Err()
	}
}

// Download streams the content of remotePath back to the caller as an
// io.Reader. The returned reader's Close releases the underlying SSH session.
// Download blocks until the transfer starts (the remote cat command is
// launched and the first bytes are available) or ctx is cancelled; the
// actual byte stream is then read lazily by the caller.
func (c *SSHChannel) Download(ctx context.Context, remotePath string) (io.Reader, error) {
	if err := c.ensureConnected(); err != nil {
		return nil, err
	}

	c.mu.Lock()
	client := c.client
	c.mu.Unlock()
	if client == nil {
		return nil, fmt.Errorf("ssh: not connected")
	}

	session, err := client.NewSession()
	if err != nil {
		return nil, fmt.Errorf("ssh: new session: %w", err)
	}

	stdoutPipe, err := session.StdoutPipe()
	if err != nil {
		_ = session.Close()
		return nil, fmt.Errorf("ssh: stdout pipe: %w", err)
	}

	// Use `cat path` to stream the file back. Shell-quote the path.
	if err := session.Start(fmt.Sprintf("cat %s", shellQuote(remotePath))); err != nil {
		_ = session.Close()
		return nil, fmt.Errorf("ssh: start cat: %w", err)
	}

	// Wrap the pipe so that Close also closes the session, releasing the
	// transport resource held open during the transfer.
	r := &downloadReader{
		r:       stdoutPipe,
		session: session,
	}
	return r, nil
}

// downloadReader adapts an ssh session stdout pipe so that Close releases the
// session as well as the pipe.
type downloadReader struct {
	r         io.Reader
	session   *ssh.Session
	closeOnce sync.Once
}

// Read implements io.Reader by delegating to the underlying pipe.
func (d *downloadReader) Read(p []byte) (int, error) {
	return d.r.Read(p)
}

// Close releases the underlying SSH session and pipe. It is idempotent.
func (d *downloadReader) Close() error {
	var err error
	d.closeOnce.Do(func() {
		if d.session != nil {
			err = d.session.Close()
			d.session = nil
		}
	})
	return err
}

// Close tears down the SSH transport session. It is idempotent: subsequent
// calls return nil.
func (c *SSHChannel) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return nil
	}
	c.closed = true
	c.connected = false
	if c.client != nil {
		err := c.client.Close()
		c.client = nil
		if err != nil {
			return fmt.Errorf("ssh: close client: %w", err)
		}
	}
	return nil
}

// IsConnected reports whether the channel currently holds an active SSH
// session. The check is best-effort: it verifies that the underlying client is
// non-nil and that a trivial session can be opened. A true return does not
// guarantee that the next Exec will succeed.
func (c *SSHChannel) IsConnected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.connected || c.client == nil {
		return false
	}
	// Probe the connection by opening and immediately closing a session.
	// This is cheaper than a round-trip "true" command and surfaces
	// half-closed sockets faster than waiting for the next Exec.
	probe, err := c.client.NewSession()
	if err != nil {
		c.connected = false
		return false
	}
	_ = probe.Close()
	return true
}

// ensureConnected returns an error when the channel is not in a usable state.
// It is invoked at the top of Exec / Upload / Download.
func (c *SSHChannel) ensureConnected() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return fmt.Errorf("ssh: channel is closed")
	}
	if !c.connected || c.client == nil {
		return fmt.Errorf("ssh: not connected")
	}
	return nil
}

// Target returns the channel.Target this channel is bound to. It is primarily
// useful for the connection pool, which keys channels by target host:port.
func (c *SSHChannel) Target() channel.Target { return c.target }

// shellQuote returns p wrapped in single quotes with any embedded single
// quotes escaped, so that p can be safely embedded in a remote shell command
// line. This is the standard POSIX quoting idiom.
func shellQuote(p string) string {
	// Replace every ' with '\'' (close quote, escaped quote, reopen quote).
	return "'" + strings.ReplaceAll(p, "'", `'\''`) + "'"
}

// init registers the SSH factory with the process-wide channel registry so
// that callers can create SSH channels via channel.DefaultRegistry().Create(...)
// without importing this package explicitly.
func init() {
	channel.DefaultRegistry().Register("ssh", &SSHFactory{})
}
