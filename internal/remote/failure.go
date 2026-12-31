package remote

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"syscall"
	"unicode"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"

	"github.com/nginxui/plugin-git-backup/internal/settings"
)

// Failure is an error of the remote side in words for a person. It never
// holds a credential.
type Failure struct {
	// Field is the setting to look at, empty when no setting is at fault.
	Field string
	// Temporary failures go away on their own, so the backup is retried.
	Temporary bool
	Message   string
	// unclear failures may be the fault of the local clone.
	unclear bool
}

func (f *Failure) Error() string { return f.Message }

// localError is a problem on this machine, which explain must not blame on the
// Git server.
type localError struct{ error }

func (e localError) Unwrap() error { return e.error }

// readError is an error of Snapshot.Read.
type readError struct{ error }

func (e readError) Unwrap() error { return e.error }

func permanent(field, format string, args ...any) *Failure {
	return &Failure{Field: field, Message: fmt.Sprintf(format, args...)}
}

func temporary(format string, args ...any) *Failure {
	return &Failure{Temporary: true, Message: fmt.Sprintf(format, args...)}
}

// explain turns an error of go-git, the network or the server into a Failure.
// Bodies of HTTP errors are dropped: they are pages of the server.
func explain(err error, s settings.Settings) error {
	var failure *Failure
	if err == nil || errors.As(err, &failure) || errors.As(err, new(localError)) || errors.As(err, new(readError)) {
		return err
	}

	credential := settings.KeyToken
	if s.SSH {
		credential = settings.KeyPrivateKey
	}
	var (
		status    *githttp.Err
		unknownCA x509.UnknownAuthorityError
		hostname  x509.HostnameError
		invalid   x509.CertificateInvalidError
		verify    *tls.CertificateVerificationError
		dns       *net.DNSError
		netErr    net.Error
		proxyErr  *net.OpError
	)
	// go-git wraps some errors in a type that does not unwrap.
	var opaque *plumbing.UnexpectedError
	if errors.As(err, &opaque) {
		err = opaque.Err
	}
	text := err.Error()
	switch {
	case errors.Is(err, context.Canceled):
		return temporary("The backup was interrupted.")
	case errors.As(err, &proxyErr) && proxyErr.Op == "proxyconnect":
		return &Failure{Field: settings.KeyHTTPProxy, Temporary: true, Message: "The HTTP proxy could not be reached. Check the proxy address and network connection."}
	case errors.Is(err, context.DeadlineExceeded):
		return temporary("The Git server did not answer in time.")
	case errors.Is(err, errTooLarge):
		return permanent(settings.KeyURL, "The repository is too large (more than %d MiB). Use a repository of its own for the backup.", maxPackBytes>>20)
	case errors.Is(err, transport.ErrAuthenticationRequired):
		return permanent(credential, "The Git server rejected the user name or token (401 Unauthorized).")
	case errors.Is(err, transport.ErrAuthorizationFailed):
		return permanent(credential, "The Git server refused access (403 Forbidden). The token needs write access to the repository.")
	case errors.Is(err, transport.ErrRepositoryNotFound):
		return permanent(settings.KeyURL, "The repository does not exist, or the credentials give no access to it.")
	case strings.Contains(text, "unable to authenticate"):
		return permanent(credential, "The Git server does not accept the SSH key for the user %q.", s.User)
	case errors.As(err, &unknownCA):
		return permanent(settings.KeyCA, "The TLS certificate of the Git server is signed by an unknown authority. Enter its CA certificate.")
	case errors.As(err, &hostname), errors.As(err, &invalid), errors.As(err, &verify):
		return permanent(settings.KeyURL, "The TLS certificate of the Git server is not valid: %s", clean(text, s))
	case strings.Contains(text, "server gave HTTP response to HTTPS client"):
		return permanent(settings.KeyURL, "The Git server does not speak HTTPS on this port.")
	case errors.As(err, &status):
		code := status.StatusCode()
		if code >= 500 || code == 429 || code == 408 {
			return temporary("The Git server answered with HTTP status %d.", code)
		}
		return permanent(settings.KeyURL, "The Git server answered with HTTP status %d.", code)
	case errors.As(err, &dns):
		return temporary("The host name of the Git server cannot be resolved.")
	case errors.Is(err, syscall.ECONNREFUSED):
		return temporary("The Git server refused the connection.")
	case errors.As(err, &netErr) && netErr.Timeout():
		return temporary("The Git server did not answer in time.")
	case errors.As(err, &netErr), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF),
		strings.Contains(text, "handshake failed"):
		return temporary("The connection to the Git server failed: %s", clean(text, s))
	}
	failure = temporary("The Git server reported an error: %s", clean(text, s))
	failure.unclear = true
	return failure
}

// clean makes a foreign text safe to show: no secret, one line, not long.
func clean(text string, s settings.Settings) string {
	text = strings.Map(func(c rune) rune {
		if unicode.IsControl(c) {
			return ' '
		}
		return c
	}, s.Scrub(text))
	const limit = 300
	if runes := []rune(text); len(runes) > limit {
		text = string(runes[:limit]) + "…"
	}
	return strings.TrimSpace(text)
}

// mayBeTheClone reports whether a new clone could make err go away: the disk
// was full, the machine lost power, or the repository on the server was
// replaced and lacks what the clone takes for granted.
func mayBeTheClone(err error) bool {
	var failure *Failure
	if errors.As(err, &failure) {
		return failure.unclear
	}
	return errors.As(err, new(localError))
}
