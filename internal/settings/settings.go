// Package settings turns the settings map of the host into checked values.
// Every problem is reported as an invalid config error that names the field,
// and no message ever repeats a secret.
package settings

import (
	"crypto/x509"
	"errors"
	"net"
	"net/url"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	sdk "github.com/nginxui/plugin-sdk-go"
	"golang.org/x/crypto/ssh"
)

// Keys of the settings form in plugin.json.
const (
	KeyURL         = "repository_url"
	KeyBranch      = "branch"
	KeyFolder      = "folder"
	KeyUsername    = "username"
	KeyToken       = "token"
	KeyHTTPProxy   = "http_proxy"
	KeyPrivateKey  = "ssh_private_key"
	KeyPassphrase  = "ssh_passphrase"
	KeyHostKeys    = "ssh_known_hosts"
	KeyCA          = "ca_certificate"
	KeyOnChange    = "backup_on_change"
	KeySchedule    = "schedule"
	KeyAuthorName  = "author_name"
	KeyAuthorEmail = "author_email"
)

// Defaults, the same as in plugin.json.
const (
	DefaultBranch      = "main"
	DefaultFolder      = "nginx"
	DefaultSchedule    = "0 * * * *"
	DefaultAuthorName  = "Nginx UI"
	DefaultAuthorEmail = "nginx-ui@localhost"

	defaultSSHUser = "git"
	// defaultHTTPUser accompanies a token entered without a user name. The
	// large providers look at the token only.
	defaultHTTPUser = "git"

	// minInterval keeps "@every" schedules from hammering the server.
	minInterval = time.Minute
	// maxTextBytes bounds every single value.
	maxTextBytes = 64 << 10
)

// Settings are the checked settings of the plugin.
type Settings struct {
	// URL is the address as entered. It never holds a credential.
	URL string
	// SSH tells the two transports apart.
	SSH bool
	// Address is the host:port of the SSH server.
	Address string
	// User is the SSH or HTTP user.
	User string

	Branch string
	// Folder is relative to the top of the repository, empty for the top.
	Folder string

	Token string
	// HTTPProxy is the proxy URL for HTTP(S) Git requests.
	HTTPProxy string
	// CA holds additional PEM certificates HTTPS servers may be signed by.
	CA []byte

	Signer   ssh.Signer
	HostKeys *HostKeys

	OnChange bool
	// Schedule is empty when scheduled backups are off.
	Schedule string

	AuthorName  string
	AuthorEmail string

	secrets []string
}

// Configured reports whether a repository was entered at all.
func (s Settings) Configured() bool { return s.URL != "" }

// Target identifies where the backup goes.
func (s Settings) Target() string { return s.URL + "#" + s.Branch + ":" + s.Folder }

// Scrub removes the secrets from a text that came from a library or a server.
func (s Settings) Scrub(text string) string {
	for _, secret := range s.secrets {
		text = strings.ReplaceAll(text, secret, "***")
		text = strings.ReplaceAll(text, url.QueryEscape(secret), "***")
	}
	return text
}

// Hostname is replaced in tests.
var Hostname = os.Hostname

// Parse checks the settings. A map without a repository gives settings that
// are not Configured, which is no error: that is a fresh install.
func Parse(values map[string]any) (Settings, error) {
	r := reader{values: values}
	s := Settings{
		URL:         strings.TrimSpace(r.text(KeyURL, "")),
		Token:       strings.TrimSpace(r.text(KeyToken, "")),
		HTTPProxy:   strings.TrimSpace(r.text(KeyHTTPProxy, "")),
		OnChange:    r.flag(KeyOnChange, true),
		AuthorName:  strings.TrimSpace(r.text(KeyAuthorName, DefaultAuthorName)),
		AuthorEmail: strings.TrimSpace(r.text(KeyAuthorEmail, DefaultAuthorEmail)),
	}
	branch := strings.TrimSpace(r.text(KeyBranch, DefaultBranch))
	folder := r.text(KeyFolder, DefaultFolder)
	username := strings.TrimSpace(r.text(KeyUsername, ""))
	privateKey := r.text(KeyPrivateKey, "")
	passphrase := r.text(KeyPassphrase, "")
	hostKeys := r.text(KeyHostKeys, "")
	ca := strings.TrimSpace(r.text(KeyCA, ""))
	schedule := strings.TrimSpace(r.text(KeySchedule, DefaultSchedule))
	if r.err != nil {
		return Settings{}, r.err
	}
	for _, secret := range []string{s.Token, passphrase, strings.TrimSpace(privateKey)} {
		if secret != "" {
			s.secrets = append(s.secrets, secret)
		}
	}
	if s.HTTPProxy != "" {
		proxyURL, err := checkHTTPProxy(s.HTTPProxy)
		if err != nil {
			return Settings{}, err
		}
		s.HTTPProxy = proxyURL.String()
		s.secrets = append(s.secrets, s.HTTPProxy)
	}
	if s.URL == "" {
		return s, nil
	}

	var err error
	if err = s.parseURL(username); err != nil {
		return Settings{}, err
	}
	if s.Branch, err = checkBranch(branch); err != nil {
		return Settings{}, err
	}
	if s.Folder, err = resolveFolder(folder); err != nil {
		return Settings{}, err
	}
	if s.Schedule, err = checkSchedule(schedule); err != nil {
		return Settings{}, err
	}
	if s.AuthorName == "" {
		s.AuthorName = DefaultAuthorName
	}
	if s.AuthorEmail == "" {
		s.AuthorEmail = DefaultAuthorEmail
	}
	if strings.ContainsAny(s.AuthorName, "<>\r\n\x00") {
		return Settings{}, sdk.InvalidConfig(KeyAuthorName, "The author name must be one line without < and >.")
	}
	if strings.ContainsAny(s.AuthorEmail, "<> \t\r\n\x00") {
		return Settings{}, sdk.InvalidConfig(KeyAuthorEmail, "The author email must not contain spaces, < or >.")
	}

	if s.SSH {
		if s.Signer, err = parsePrivateKey(privateKey, passphrase); err != nil {
			return Settings{}, err
		}
		if s.HostKeys, err = ParseHostKeys(hostKeys); err != nil {
			return Settings{}, sdk.InvalidConfig(KeyHostKeys, err.Error())
		}
		return s, nil
	}
	if ca != "" {
		if !x509.NewCertPool().AppendCertsFromPEM([]byte(ca)) {
			return Settings{}, sdk.InvalidConfig(KeyCA, "The CA certificate is not a PEM certificate.")
		}
		s.CA = []byte(ca)
	}
	return s, nil
}

// scpPattern is the short SSH form, user@host:path. The path must not start
// with a slash pair, which would be a URL without a scheme.
var scpPattern = regexp.MustCompile(`^(?:([^@/:\s]+)@)?([^@/:\s\[\]]+|\[[0-9A-Fa-f:.]+\]):([^\s]+)$`)

func (s *Settings) parseURL(username string) error {
	invalid := func(message string) error { return sdk.InvalidConfig(KeyURL, message) }

	if strings.ContainsFunc(s.URL, func(c rune) bool { return unicode.IsControl(c) || unicode.IsSpace(c) }) {
		return invalid("The repository URL must not contain spaces or line breaks.")
	}

	if !strings.Contains(s.URL, "://") {
		m := scpPattern.FindStringSubmatch(s.URL)
		if m == nil || strings.HasPrefix(m[3], "//") || strings.Contains(s.URL, `\`) || len(m[2]) == 1 {
			return invalid("Enter the address as https://host/owner/repository.git, ssh://git@host/owner/repository.git or git@host:owner/repository.git.")
		}
		s.SSH = true
		s.User = m[1]
		s.Address = net.JoinHostPort(strings.Trim(m[2], "[]"), "22")
	} else {
		u, err := url.Parse(s.URL)
		if err != nil || u.Hostname() == "" {
			// The text of err repeats the URL, which may hold a password.
			return invalid("The repository URL is not a valid address.")
		}
		if _, hasPassword := u.User.Password(); hasPassword {
			return invalid("Do not put a password or token into the URL, use the token field.")
		}
		if u.RawQuery != "" || u.Fragment != "" {
			return invalid("The repository URL must not contain ? or #.")
		}
		if strings.Trim(u.Path, "/") == "" {
			return invalid("The repository URL has no path to a repository.")
		}
		switch u.Scheme {
		case "http", "https":
			if u.User != nil {
				return invalid("Do not put the user name into the URL, use the user name and token fields.")
			}
		case "ssh":
			s.SSH = true
			s.User = u.User.Username()
			port := u.Port()
			if port == "" {
				port = "22"
			}
			s.Address = net.JoinHostPort(u.Hostname(), port)
		default:
			return invalid("Only https, http and ssh addresses are supported.")
		}
	}

	if s.SSH {
		if s.User == "" {
			s.User = defaultSSHUser
		}
		return nil
	}
	s.User = username
	if s.User == "" {
		s.User = defaultHTTPUser
	}
	if strings.Contains(s.User, ":") {
		return sdk.InvalidConfig(KeyUsername, "The user name must not contain a colon.")
	}
	return nil
}

func checkHTTPProxy(text string) (*url.URL, error) {
	u, err := url.Parse(text)
	if err != nil || u.Hostname() == "" {
		return nil, sdk.InvalidConfig(KeyHTTPProxy, "Enter a proxy URL such as http://proxy.example.com:8080.")
	}
	if u.User != nil {
		return nil, sdk.InvalidConfig(KeyHTTPProxy, "The proxy URL must not contain a username or password.")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, sdk.InvalidConfig(KeyHTTPProxy, "Only http:// and https:// proxy addresses are supported.")
	}
	if u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, sdk.InvalidConfig(KeyHTTPProxy, "Enter only the proxy server address, without path, ? or #.")
	}
	u.Path = ""
	return u, nil
}

// checkBranch applies the rules of git check-ref-format to a branch name.
func checkBranch(name string) (string, error) {
	name = strings.TrimPrefix(name, "refs/heads/")
	if name == "" {
		name = DefaultBranch
	}
	bad := len(name) > 200 || name == "@" || strings.HasPrefix(name, "-") || strings.HasSuffix(name, ".") ||
		strings.Contains(name, "..") || strings.Contains(name, "@{") || strings.ContainsAny(name, " ~^:?*[\\") ||
		strings.ContainsFunc(name, unicode.IsControl)
	for part := range strings.SplitSeq(name, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			bad = true
		}
	}
	if bad {
		return "", sdk.InvalidConfig(KeyBranch, "This is not a valid branch name.")
	}
	return name, nil
}

var unsafeHostname = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// resolveFolder cleans the folder and fills in {hostname}. The result is
// empty for the top of the repository.
func resolveFolder(folder string) (string, error) {
	folder = strings.TrimSpace(folder)
	if strings.Contains(folder, "{hostname}") {
		host, err := Hostname()
		host = strings.Trim(unsafeHostname.ReplaceAllString(host, "-"), ".-")
		if err != nil || host == "" {
			return "", sdk.InvalidConfig(KeyFolder, "The host name of this machine is unknown, enter the folder without {hostname}.")
		}
		folder = strings.ReplaceAll(folder, "{hostname}", host)
	}
	invalid := sdk.InvalidConfig(KeyFolder, "Enter a relative folder such as nginx or servers/web-1.")
	if len(folder) > 500 || strings.ContainsAny(folder, "\\{}") || strings.ContainsFunc(folder, unicode.IsControl) {
		return "", invalid
	}
	folder = strings.Trim(path.Clean("/"+strings.Trim(folder, "/")), "/")
	for part := range strings.SplitSeq(folder, "/") {
		if strings.EqualFold(part, ".git") {
			return "", invalid
		}
	}
	return folder, nil
}

var cronField = regexp.MustCompile(`^[0-9A-Za-z*/,?-]+$`)

// checkSchedule rejects what can be told without a cron parser. The host
// checks the rest when the schedule is registered.
func checkSchedule(schedule string) (string, error) {
	if schedule == "" {
		return "", nil
	}
	if rest, ok := strings.CutPrefix(schedule, "@every "); ok {
		interval, err := time.ParseDuration(strings.TrimSpace(rest))
		if err != nil || interval < minInterval {
			return "", sdk.InvalidConfig(KeySchedule, "Use an interval of at least one minute, such as @every 30m.")
		}
		return schedule, nil
	}
	fields := strings.Fields(schedule)
	valid := len(fields) == 5
	for _, field := range fields {
		valid = valid && cronField.MatchString(field)
	}
	if !valid {
		return "", sdk.InvalidConfig(KeySchedule, "Enter a cron expression with five fields such as 0 * * * *, or @every 30m.")
	}
	return schedule, nil
}

// parsePrivateKey reads the SSH key. The form field is a single line, so a
// browser drops the line breaks of a pasted key; they are put back first.
func parsePrivateKey(text, passphrase string) (ssh.Signer, error) {
	if strings.TrimSpace(text) == "" {
		return nil, sdk.InvalidConfig(KeyPrivateKey, "Enter the SSH private key for this address.")
	}
	pem, ok := restorePEM(text)
	if !ok {
		return nil, sdk.InvalidConfig(KeyPrivateKey, "This is not an SSH private key. Paste the whole file, from -----BEGIN to the last -----.")
	}
	signer, err := ssh.ParsePrivateKey(pem)
	var missing *ssh.PassphraseMissingError
	if errors.As(err, &missing) {
		if passphrase == "" {
			return nil, sdk.InvalidConfig(KeyPassphrase, "The SSH private key is encrypted, enter its passphrase.")
		}
		signer, err = ssh.ParsePrivateKeyWithPassphrase(pem, []byte(passphrase))
		if errors.Is(err, x509.IncorrectPasswordError) {
			return nil, sdk.InvalidConfig(KeyPassphrase, "The passphrase does not open the SSH private key.")
		}
	}
	if err != nil {
		return nil, sdk.InvalidConfig(KeyPrivateKey, "The SSH private key cannot be read. Convert it with: ssh-keygen -p -f <file>")
	}
	return signer, nil
}

var pemPattern = regexp.MustCompile(`(?s)-----BEGIN ([A-Z0-9 ]*PRIVATE KEY)-----(.*?)-----END ([A-Z0-9 ]*PRIVATE KEY)-----`)

// restorePEM lays a private key out in lines again.
func restorePEM(text string) ([]byte, bool) {
	m := pemPattern.FindStringSubmatch(text)
	if m == nil || m[1] != m[3] {
		return nil, false
	}
	if strings.Contains(m[2], ":") {
		// Headers of the old encrypted format, which need their own lines.
		return []byte(m[0] + "\n"), true
	}
	body := strings.Join(strings.Fields(m[2]), "")
	var b strings.Builder
	b.WriteString("-----BEGIN " + m[1] + "-----\n")
	for len(body) > 64 {
		b.WriteString(body[:64] + "\n")
		body = body[64:]
	}
	b.WriteString(body + "\n-----END " + m[1] + "-----\n")
	return []byte(b.String()), true
}

// reader takes typed values out of the map and keeps the first error.
type reader struct {
	values map[string]any
	err    error
}

func (r *reader) text(key, fallback string) string {
	switch v := r.values[key].(type) {
	case nil:
		return fallback
	case string:
		if len(v) > maxTextBytes {
			r.fail(key, "The value is too long.")
			return ""
		}
		return v
	default:
		r.fail(key, "The value must be a text.")
		return ""
	}
}

func (r *reader) flag(key string, fallback bool) bool {
	switch v := r.values[key].(type) {
	case nil:
		return fallback
	case bool:
		return v
	case string:
		if parsed, err := strconv.ParseBool(v); err == nil {
			return parsed
		}
	}
	r.fail(key, "The value must be on or off.")
	return fallback
}

func (r *reader) fail(key, message string) {
	if r.err == nil {
		r.err = sdk.InvalidConfig(key, message)
	}
}
