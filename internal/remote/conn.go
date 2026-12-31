// Package remote keeps a folder of a Git branch in step with a set of files,
// over HTTPS or SSH and without a git executable.
package remote

import (
	"context"
	"errors"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"golang.org/x/crypto/ssh"
	"golang.org/x/net/proxy"

	"github.com/nginxui/plugin-git-backup/internal/settings"
)

const (
	dialTimeout = 15 * time.Second
	// answerTimeout is how long a server may take to begin its answer. A push
	// waits for the hooks of the server.
	answerTimeout = 2 * time.Minute
	// stopGrace is how long a cancelled operation may take to stop.
	stopGrace = 3 * time.Second
)

func init() {
	// The user's own ~/.ssh/config must not redirect the connection.
	gitssh.DefaultSSHConfig = nil

	web := githttp.NewClient(&http.Client{
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: dialTimeout}).DialContext,
			TLSHandshakeTimeout:   dialTimeout,
			ResponseHeaderTimeout: answerTimeout,
			IdleConnTimeout:       30 * time.Second,
			MaxIdleConns:          2,
			ForceAttemptHTTP2:     true,
		},
		CheckRedirect: checkRedirect,
	})
	client.InstallProtocol("http", web)
	client.InstallProtocol("https", web)
	// Nothing else is ever dialed, whatever a URL says.
	client.InstallProtocol("git", nil)
	client.InstallProtocol("file", nil)
}

// checkRedirect follows a redirect only on the same server, such as the one a
// renamed repository answers with. go-git itself refuses to leave HTTPS.
func checkRedirect(req *http.Request, via []*http.Request) error {
	from, to := via[0].URL, req.URL
	if !strings.EqualFold(from.Hostname(), to.Hostname()) || (from.Scheme == to.Scheme && from.Port() != to.Port()) {
		return permanent(settings.KeyURL, "The Git server redirects to another server, %s. Enter the final address of the repository.", to.Host)
	}
	return nil
}

// Conn opens authenticated connections to one repository. The SSH host key is
// checked once and pinned for the connections after that.
type Conn struct {
	settings settings.Settings
	hostKey  ssh.PublicKey
}

// NewConn returns a connection for checked settings.
func NewConn(s settings.Settings) *Conn { return &Conn{settings: s} }

// auth returns the credentials to hand to go-git. For SSH it verifies the
// host key first, on a connection that never sees the credentials.
func (c *Conn) auth(ctx context.Context) (transport.AuthMethod, error) {
	s := c.settings
	if !s.SSH {
		if s.Token == "" {
			return nil, nil
		}
		return &githttp.BasicAuth{Username: s.User, Password: s.Token}, nil
	}
	if c.hostKey == nil {
		key, err := verifyHostKey(ctx, s.Address, s.HostKeys)
		if err != nil {
			return nil, err
		}
		c.hostKey = key
	}
	return &sshAuth{user: s.User, signer: s.Signer, hostKey: c.hostKey}, nil
}

// forget drops the pinned host key, so the next connection checks it anew.
func (c *Conn) forget() { c.hostKey = nil }

func (c *Conn) proxyOptions() transport.ProxyOptions {
	if c.settings.SSH || c.settings.HTTPProxy == "" {
		return transport.ProxyOptions{}
	}
	return transport.ProxyOptions{URL: c.settings.HTTPProxy}
}

// sshAuth logs in with a key on a server with one known host key.
type sshAuth struct {
	user    string
	signer  ssh.Signer
	hostKey ssh.PublicKey
}

func (a *sshAuth) Name() string   { return gitssh.PublicKeysName }
func (a *sshAuth) String() string { return a.Name() }

func (a *sshAuth) ClientConfig() (*ssh.ClientConfig, error) {
	return &ssh.ClientConfig{
		User:              a.user,
		Auth:              []ssh.AuthMethod{ssh.PublicKeys(a.signer)},
		HostKeyCallback:   ssh.FixedHostKey(a.hostKey),
		HostKeyAlgorithms: algorithms(a.hostKey.Type()),
		Timeout:           dialTimeout,
	}, nil
}

// algorithms are the signature algorithms of a host key type.
func algorithms(keyType string) []string {
	if keyType == ssh.KeyAlgoRSA {
		return []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256}
	}
	return []string{keyType}
}

// errKeySeen ends a handshake as soon as the host key is known.
var errKeySeen = errors.New("host key seen")

// verifyHostKey returns the trusted host key the server presents. A server
// has one key per type and a person may have entered any of them, so the
// types are asked for one after the other.
func verifyHostKey(ctx context.Context, address string, trusted *settings.HostKeys) (ssh.PublicKey, error) {
	types := append(trusted.KeyTypes(), ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521, ssh.KeyAlgoRSA)
	var presented []string
	var asked []string
	for _, keyType := range types {
		if slices.Contains(asked, keyType) {
			continue
		}
		asked = append(asked, keyType)

		key, err := presentedKey(ctx, address, keyType)
		if err != nil {
			return nil, err
		}
		if key == nil {
			continue
		}
		ok, err := trusted.Trusts(address, key)
		if err != nil {
			return nil, permanent(settings.KeyHostKeys, "The Git server uses a host key that is marked as revoked.")
		}
		if ok {
			return key, nil
		}
		presented = append(presented, ssh.FingerprintSHA256(key)+" ("+key.Type()+")")
	}

	switch {
	case len(presented) == 0:
		return nil, permanent(settings.KeyURL, "The SSH server offers no supported host key.")
	case trusted.Empty():
		return nil, permanent(settings.KeyHostKeys, "The host key of the Git server is not confirmed yet. It presents %s. Compare this with what the operator of the server publishes, then enter it here.", strings.Join(presented, ", "))
	default:
		return nil, permanent(settings.KeyHostKeys, "The host key of the Git server does not match, so no connection was made. It presents %s. If the server did not get a new key, someone may be intercepting the connection.", strings.Join(presented, ", "))
	}
}

// presentedKey runs a handshake up to the host key, without logging in. It
// returns nil when the server has no key of this type.
func presentedKey(ctx context.Context, address, keyType string) (ssh.PublicKey, error) {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	conn, err := proxy.Dial(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	// A handshake knows no context, closing the connection ends it.
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	var seen ssh.PublicKey
	_, _, _, err = ssh.NewClientConn(conn, address, &ssh.ClientConfig{
		User:              "git",
		HostKeyAlgorithms: algorithms(keyType),
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			seen = key
			return errKeySeen
		},
	})
	if seen != nil {
		return seen, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var negotiation *ssh.AlgorithmNegotiationError
	if errors.As(err, &negotiation) {
		return nil, nil
	}
	return nil, err
}

// bounded runs an operation of go-git that does not watch the context while it
// connects over SSH. When ctx ends first the operation gets a moment to stop,
// as it does once connected, and is then left to fail on its own.
func bounded[T any](ctx context.Context, operation func() (T, error)) (T, error) {
	type result struct {
		value T
		err   error
	}
	done := make(chan result, 1)
	go func() {
		value, err := operation()
		done <- result{value, err}
	}()
	var r result
	select {
	case r = <-done:
	case <-ctx.Done():
		select {
		case r = <-done:
		case <-time.After(stopGrace):
			return r.value, ctx.Err()
		}
	}
	if r.err != nil && ctx.Err() != nil {
		r.err = ctx.Err()
	}
	return r.value, r.err
}
