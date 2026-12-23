package settings

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"path"
	"regexp"
	"strings"

	"golang.org/x/crypto/ssh"
)

// HostKeys says which SSH host keys are trusted. A person enters any mix of
// known_hosts lines, bare public keys and SHA256 fingerprints, one per line.
type HostKeys struct {
	// fingerprints and keys were entered without a host name, for the host
	// of the repository.
	fingerprints []string
	keys         []ssh.PublicKey
	lines        []hostLine
}

// hostLine is one known_hosts line.
type hostLine struct {
	patterns []string
	key      ssh.PublicKey
	revoked  bool
}

var fingerprintPattern = regexp.MustCompile(`^(?:\d+ )?(SHA256:[A-Za-z0-9+/]{43})=?(?:\s.*)?$`)

// ParseHostKeys reads the text of the settings field. Errors name the line
// and are written for the person who entered it.
func ParseHostKeys(text string) (*HostKeys, error) {
	h := &HostKeys{}
	number := 0
	for line := range strings.Lines(text) {
		number++
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if m := fingerprintPattern.FindStringSubmatch(line); m != nil {
			h.fingerprints = append(h.fingerprints, m[1])
			continue
		}
		if key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line)); err == nil && isKeyType(line) {
			h.keys = append(h.keys, key)
			continue
		}
		marker, hosts, key, _, _, err := ssh.ParseKnownHosts([]byte(line))
		if err != nil {
			return nil, fmt.Errorf("Line %d is neither a known_hosts line, a public key nor a SHA256 fingerprint.", number) //nolint:staticcheck // shown as it is
		}
		switch marker {
		case "", "revoked":
		default:
			return nil, fmt.Errorf("Line %d: @%s is not supported, enter the key of the host itself.", number, marker) //nolint:staticcheck // shown as it is
		}
		h.lines = append(h.lines, hostLine{patterns: hosts, key: key, revoked: marker == "revoked"})
	}
	return h, nil
}

// isKeyType tells a bare public key from a known_hosts line whose host is
// taken for authorized_keys options.
func isKeyType(line string) bool {
	first, _, _ := strings.Cut(line, " ")
	return strings.HasPrefix(first, "ssh-") || strings.HasPrefix(first, "ecdsa-") || strings.HasPrefix(first, "sk-")
}

// Empty reports whether nothing was entered.
func (h *HostKeys) Empty() bool {
	return len(h.fingerprints) == 0 && len(h.keys) == 0 && len(h.lines) == 0
}

// ErrRevoked is returned for a key a known_hosts line revokes.
var ErrRevoked = errors.New("the host key is marked as revoked")

// Trusts reports whether key is a trusted host key of address, a host:port.
func (h *HostKeys) Trusts(address string, key ssh.PublicKey) (bool, error) {
	trusted := false
	for _, line := range h.lines {
		if !sameKey(line.key, key) {
			continue
		}
		if line.revoked {
			return false, ErrRevoked
		}
		trusted = trusted || matchHost(line.patterns, address)
	}
	fingerprint := ssh.FingerprintSHA256(key)
	for _, want := range h.fingerprints {
		trusted = trusted || want == fingerprint
	}
	for _, want := range h.keys {
		trusted = trusted || sameKey(want, key)
	}
	return trusted, nil
}

// KeyTypes lists the types of the entered keys, to ask the server for those
// first.
func (h *HostKeys) KeyTypes() []string {
	var types []string
	for _, key := range h.keys {
		types = append(types, key.Type())
	}
	for _, line := range h.lines {
		if !line.revoked {
			types = append(types, line.key.Type())
		}
	}
	return types
}

func sameKey(a, b ssh.PublicKey) bool {
	return bytes.Equal(a.Marshal(), b.Marshal())
}

// matchHost applies the host patterns of a known_hosts line, sshd(8). A port
// other than 22 is part of the name, as [host]:port.
func matchHost(patterns []string, address string) bool {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	name := strings.ToLower(host)
	if port != "22" {
		name = "[" + name + "]:" + port
	}

	matched := false
	for _, pattern := range patterns {
		pattern, negated := strings.CutPrefix(pattern, "!")
		if !matchPattern(strings.ToLower(pattern), pattern, name) {
			continue
		}
		if negated {
			return false
		}
		matched = true
	}
	return matched
}

func matchPattern(lower, original, name string) bool {
	if hashed, ok := strings.CutPrefix(original, "|1|"); ok {
		salt64, sum64, _ := strings.Cut(hashed, "|")
		salt, err1 := base64.StdEncoding.DecodeString(salt64)
		sum, err2 := base64.StdEncoding.DecodeString(sum64)
		if err1 != nil || err2 != nil {
			return false
		}
		mac := hmac.New(sha1.New, salt)
		mac.Write([]byte(name))
		return hmac.Equal(mac.Sum(nil), sum)
	}
	if lower == name || lower == "["+name+"]:22" {
		return true
	}
	if !strings.ContainsAny(lower, "*?") {
		return false
	}
	// Only * and ? are special in known_hosts, and a name holds no slash.
	escaped := strings.NewReplacer(`\`, `\\`, `[`, `\[`, `]`, `\]`).Replace(lower)
	ok, err := path.Match(escaped, name)
	return ok && err == nil
}
