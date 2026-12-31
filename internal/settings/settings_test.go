package settings

import (
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/nginxui/plugin-sdk-go/protocol"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/nginxui/plugin-git-backup/internal/gittest"
)

func expectField(t *testing.T, err error, field string) {
	t.Helper()
	var invalid *protocol.Error
	if !errors.As(err, &invalid) || invalid.Code != protocol.CodeInvalidConfig {
		t.Fatalf("error = %v, want an invalid config error", err)
	}
	if got := invalid.Data.(protocol.InvalidConfigData).Field; got != field {
		t.Fatalf("field = %q, want %q (%s)", got, field, invalid.Message)
	}
}

func TestParseDefaults(t *testing.T) {
	s, err := Parse(map[string]any{})
	if err != nil || s.Configured() {
		t.Fatalf("a fresh install = %+v, %v", s, err)
	}

	s, err = Parse(map[string]any{"repository_url": " https://git.example.com/ops/conf.git ", "token": "t0ken"})
	if err != nil {
		t.Fatal(err)
	}
	if s.URL != "https://git.example.com/ops/conf.git" || s.SSH || s.User != "git" || s.Branch != "main" || s.Folder != "nginx" ||
		s.HTTPProxy != "" || !s.OnChange || s.Schedule != DefaultSchedule || s.AuthorName != DefaultAuthorName || s.AuthorEmail != DefaultAuthorEmail {
		t.Fatalf("settings = %+v", s)
	}
}

func TestParseURL(t *testing.T) {
	key, _ := gittest.NewKey(t, "")
	for url, want := range map[string]struct{ user, address string }{
		"git@git.example.com:ops/conf.git":              {"git", "git.example.com:22"},
		"git.example.com:ops/conf.git":                  {"git", "git.example.com:22"},
		"ssh://deploy@git.example.com:2222/ops/conf":    {"deploy", "git.example.com:2222"},
		"ssh://[2001:db8::1]/ops/conf.git":              {"git", "[2001:db8::1]:22"},
		"gitea@[2001:db8::1]:ops/conf.git":              {"gitea", "[2001:db8::1]:22"},
		"org-1234@github.example.com:ops/conf.repo.git": {"org-1234", "github.example.com:22"},
	} {
		s, err := Parse(map[string]any{"repository_url": url, "ssh_private_key": key})
		if err != nil || !s.SSH || s.User != want.user || s.Address != want.address {
			t.Errorf("%s = user %q, address %q, %v", url, s.User, s.Address, err)
		}
	}

	for _, url := range []string{
		"https://user:s3cret@git.example.com/a.git", "https://user@git.example.com/a.git", "ssh://git:s3cret@git.example.com/a.git",
		"https://git.example.com", "https://git.example.com/a.git?x=1", "https:///a.git", "file:///etc", "git://git.example.com/a.git",
		"/srv/git/a.git", `C:\repo`, "C:/repo", "../a.git", "https://git.example.com/a b.git", "https://git.example.com/%zz:s3cret",
	} {
		_, err := Parse(map[string]any{"repository_url": url, "ssh_private_key": key})
		expectField(t, err, KeyURL)
		if strings.Contains(err.Error(), "s3cret") {
			t.Errorf("the message for %s repeats the password", url)
		}
	}
}

func TestParseRejectsBadValues(t *testing.T) {
	https := "https://git.example.com/a.git"
	for _, c := range []struct {
		field string
		value any
	}{
		{KeyBranch, "a..b"}, {KeyBranch, "-x"}, {KeyBranch, "a b"}, {KeyBranch, "a/.b"}, {KeyBranch, "x.lock"}, {KeyBranch, "a:b"}, {KeyBranch, "+a^"},
		{KeyFolder, `a\b`}, {KeyFolder, "a/.git/b"}, {KeyFolder, "{node}"},
		{KeyUsername, "a:b"},
		{KeyCA, "not a certificate"},
		{KeyHTTPProxy, "not-a-url"},
		{KeyHTTPProxy, "socks5://proxy.example.com:1080"},
		{KeyHTTPProxy, "http://proxy.example.com/path"},
		{KeySchedule, "hourly"}, {KeySchedule, "@every 5s"}, {KeySchedule, "@every soon"}, {KeySchedule, "* * * *"}, {KeySchedule, "* * * * $"},
		{KeyAuthorName, "a <b>"}, {KeyAuthorEmail, "a b"},
		{KeyOnChange, "maybe"}, {KeyToken, 5}, {KeyToken, strings.Repeat("x", 70000)},
	} {
		_, err := Parse(map[string]any{KeyURL: https, c.field: c.value})
		t.Run(fmt.Sprintf("%s=%.20v", c.field, c.value), func(t *testing.T) { expectField(t, err, c.field) })
	}
}

func TestHTTPProxy(t *testing.T) {
	for input, want := range map[string]string{
		"http://proxy.example.com:8080":  "http://proxy.example.com:8080",
		"https://proxy.example.com:443/": "https://proxy.example.com:443",
	} {
		s, err := Parse(map[string]any{KeyURL: "https://git.example.com/a.git", KeyHTTPProxy: input})
		if err != nil || s.HTTPProxy != want {
			t.Errorf("proxy %q = %q, %v; want %q", input, s.HTTPProxy, err, want)
		}
	}
	for _, input := range []string{
		"http://user@proxy.example.com:8080",
		"http://user:secret@proxy.example.com:8080",
		"https://user:secret%20value@proxy.example.com:443",
		"http://:secret@proxy.example.com:8080",
		"http://@proxy.example.com:8080",
	} {
		for _, repository := range []string{"", "https://git.example.com/a.git"} {
			_, err := Parse(map[string]any{KeyURL: repository, KeyHTTPProxy: input})
			expectField(t, err, KeyHTTPProxy)
			if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), input) {
				t.Errorf("error repeats proxy credentials: %v", err)
			}
		}
	}
}

func TestFolder(t *testing.T) {
	old := Hostname
	defer func() { Hostname = old }()
	Hostname = func() (string, error) { return "web 1/../x", nil }
	for in, want := range map[string]string{
		"": "", "/": "", ".": "", "nginx/": "nginx", "/a//b/": "a/b", "a/../../b": "b", "nodes/{hostname}": "nodes/web-1-..-x",
	} {
		if got, err := resolveFolder(in); err != nil || got != want {
			t.Errorf("folder %q = %q, %v, want %q", in, got, err, want)
		}
	}
	Hostname = func() (string, error) { return "", errors.New("none") }
	_, err := resolveFolder("{hostname}")
	expectField(t, err, KeyFolder)
}

func TestPrivateKey(t *testing.T) {
	url := "git@git.example.com:a.git"
	plain, public := gittest.NewKey(t, "")
	locked, lockedPublic := gittest.NewKey(t, "open sesame")
	flat := strings.NewReplacer("\n", "").Replace(plain)

	for name, c := range map[string]struct {
		key, passphrase string
		public          ssh.PublicKey
	}{
		"as a file":           {plain, "", public},
		"with CRLF":           {strings.ReplaceAll(plain, "\n", "\r\n"), "", public},
		"without line breaks": {flat, "", public},
		"with spaces":         {strings.ReplaceAll(plain, "\n", " "), "unused", public},
		"encrypted":           {strings.ReplaceAll(locked, "\n", ""), "open sesame", lockedPublic},
	} {
		s, err := Parse(map[string]any{KeyURL: url, KeyPrivateKey: c.key, KeyPassphrase: c.passphrase})
		if err != nil {
			t.Errorf("%s: %v", name, err)
		} else if !sameKey(s.Signer.PublicKey(), c.public) {
			t.Errorf("%s: another key came out", name)
		}
	}

	certificate := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("x")}))
	for _, c := range []struct{ key, passphrase, field string }{
		{"", "", KeyPrivateKey},
		{certificate, "", KeyPrivateKey},
		{string(ssh.MarshalAuthorizedKey(public)), "", KeyPrivateKey},
		{"-----BEGIN OPENSSH PRIVATE KEY-----AAAA-----END OPENSSH PRIVATE KEY-----", "", KeyPrivateKey},
		{locked, "", KeyPassphrase},
		{locked, "wrong", KeyPassphrase},
	} {
		_, err := Parse(map[string]any{KeyURL: url, KeyPrivateKey: c.key, KeyPassphrase: c.passphrase})
		expectField(t, err, c.field)
	}
}

func TestScrub(t *testing.T) {
	s, err := Parse(map[string]any{
		KeyURL:       "https://git.example.com/a.git",
		KeyToken:     "a+b/secret",
		KeyHTTPProxy: "http://proxy.example.com:8080",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Scrub("x a+b/secret y a%2Bb%2Fsecret z http://proxy.example.com:8080"); got != "x *** y *** z ***" {
		t.Fatalf("scrubbed = %q", got)
	}
}

func TestHostKeys(t *testing.T) {
	_, key := gittest.NewKey(t, "")
	_, other := gittest.NewKey(t, "")
	public := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
	fingerprint := ssh.FingerprintSHA256(key)

	for _, c := range []struct {
		text, address string
		want          bool
	}{
		{"git.example.com " + public, "git.example.com:22", true},
		{"git.example.com,192.0.2.1 " + public + " comment", "192.0.2.1:22", true},
		{"GIT.example.com " + public, "git.EXAMPLE.com:22", true},
		{"git.example.com " + public, "git.example.com:2222", false},
		{"[git.example.com]:2222 " + public, "git.example.com:2222", true},
		{"[git.example.com]:2222 " + public, "git.example.com:22", false},
		{"*.example.com " + public, "git.example.com:22", true},
		{"*.example.com,!git.example.com " + public, "git.example.com:22", false},
		{"other.example.com " + public, "git.example.com:22", false},
		{knownhosts.HashHostname("git.example.com") + " " + public, "git.example.com:22", true},
		{knownhosts.HashHostname("[git.example.com]:2222") + " " + public, "git.example.com:2222", true},
		{knownhosts.HashHostname("other.example.com") + " " + public, "git.example.com:22", false},
		{"# a comment\n\n" + public, "git.example.com:22", true},
		{fingerprint, "git.example.com:22", true},
		{"256 " + fingerprint + " git.example.com (ED25519)", "git.example.com:22", true},
		{ssh.FingerprintSHA256(other), "git.example.com:22", false},
		{"", "git.example.com:22", false},
	} {
		h, err := ParseHostKeys(c.text)
		if err != nil {
			t.Errorf("%q: %v", c.text, err)
			continue
		}
		if got, err := h.Trusts(c.address, key); err != nil || got != c.want {
			t.Errorf("%q trusts %s = %v, %v, want %v", c.text, c.address, got, err, c.want)
		}
		if got, _ := h.Trusts(c.address, other); got && !strings.Contains(c.text, ssh.FingerprintSHA256(other)) {
			t.Errorf("%q trusts a strange key", c.text)
		}
	}

	h, err := ParseHostKeys("* " + public + "\n@revoked * " + public)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := h.Trusts("git.example.com:22", key); ok || !errors.Is(err, ErrRevoked) {
		t.Fatalf("a revoked key = %v, %v", ok, err)
	}
	for _, text := range []string{"nonsense", "git.example.com ssh-ed25519 AAAA", "@cert-authority * " + public, "MD5:aa:bb"} {
		if _, err := ParseHostKeys("\n" + text); err == nil || !strings.HasPrefix(err.Error(), "Line 2") {
			t.Errorf("%q = %v", text, err)
		}
	}
}
