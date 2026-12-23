package backup

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/nginxui/plugin-sdk-go/protocol"

	"github.com/nginxui/plugin-git-backup/internal/remote"
)

// Files is the part of the host API the configuration is read through. The
// host lists configuration files only: nginx.conf, *.conf and the site and
// stream files, no keys, no password files and no symbolic links.
type Files interface {
	NginxConfigList(ctx context.Context) ([]string, error)
	NginxConfigGet(ctx context.Context, path string) (string, error)
}

// hostListLimit is where the host cuts its list without saying so. A list
// that long may miss files, so nothing is deleted because of it.
const hostListLimit = 5000

// Withheld is a file that is not backed up, and why.
type Withheld struct {
	Path   string
	Reason string
}

func (w Withheld) String() string { return printable(w.Path) + " (" + w.Reason + ")" }

// errNoFiles guards the backup against an unmounted configuration directory:
// nginx cannot run without nginx.conf, so an empty list is no real state.
var errNoFiles = errors.New("Nginx UI returned no configuration files, the backup keeps its last state") //nolint:staticcheck // Nginx UI is a name

// collector reads the configuration for one backup, one file at a time.
type collector struct {
	ctx      context.Context
	files    Files
	withheld map[string]Withheld
}

func newCollector(ctx context.Context, files Files) *collector {
	return &collector{ctx: ctx, files: files, withheld: map[string]Withheld{}}
}

// snapshot lists the files to back up.
func (c *collector) snapshot() (remote.Snapshot, error) {
	listed, err := c.list()
	if err != nil {
		return remote.Snapshot{}, err
	}
	if len(listed) == 0 {
		return remote.Snapshot{}, errNoFiles
	}
	snapshot := remote.Snapshot{Incomplete: len(listed) >= hostListLimit, Owns: owns, Read: c.read}
	for _, file := range listed {
		if storable(file) {
			snapshot.Files = append(snapshot.Files, file)
		}
	}
	return snapshot, nil
}

func (c *collector) list() ([]string, error) {
	listed, err := c.files.NginxConfigList(c.ctx)
	if err != nil {
		return nil, fmt.Errorf("list the configuration files: %w", err)
	}
	return listed, nil
}

// read returns a file that may be backed up. It answers remote.ErrKeep for
// one that must not or cannot be, and remote.ErrGone for one deleted since
// the list was made.
func (c *collector) read(file string) ([]byte, error) {
	if reason := secretName(file); reason != "" {
		return nil, c.withhold(file, reason)
	}
	content, err := c.files.NginxConfigGet(c.ctx, file)
	var refused *protocol.Error
	if errors.As(err, &refused) && refused.Code == protocol.CodeInvalidParams {
		listed, err := c.list()
		if err != nil {
			return nil, err
		}
		if !slices.Contains(listed, file) {
			return nil, remote.ErrGone
		}
		return nil, c.withhold(file, printable(refused.Message))
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", printable(file), err)
	}
	if reason := secretContent(content); reason != "" {
		return nil, c.withhold(file, reason)
	}
	return []byte(content), nil
}

func (c *collector) withhold(file, reason string) error {
	c.withheld[file] = Withheld{Path: file, Reason: reason}
	return remote.ErrKeep
}

// report lists the withheld files by name.
func (c *collector) report() []string {
	var lines []string
	for _, file := range slices.Sorted(maps.Keys(c.withheld)) {
		lines = append(lines, c.withheld[file].String())
	}
	return lines
}

// owns mirrors which files the host lists. Anything else in the folder, such
// as a README someone added, is not ours to delete.
func owns(file string) bool {
	dir, _ := path.Split(file)
	return strings.HasSuffix(file, ".conf") || dir == "sites-available/" || dir == "streams-available/"
}

// storable leaves out the internals of a git repository someone keeps in the
// configuration directory; git refuses such paths.
func storable(file string) bool {
	for part := range strings.SplitSeq(file, "/") {
		if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") {
			return false
		}
	}
	return true
}

// The host lists every file in sites-available and streams-available and
// every *.conf file, whatever is in it. These checks keep a key or a password
// file someone put there out of the repository, where it would stay in the
// history for good.

func secretName(file string) string {
	name := strings.ToLower(path.Base(file))
	switch path.Ext(name) {
	case ".key", ".p12", ".pfx", ".jks":
		return "looks like a private key"
	}
	if strings.Contains(name, "htpasswd") || name == ".pgpass" || name == ".netrc" {
		return "looks like a password file"
	}
	return ""
}

var (
	privateKeyPattern = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY( BLOCK)?-----`)
	// passwordHashPattern matches a line of a password file, user:hash.
	passwordHashPattern = regexp.MustCompile(`(?m)^[ \t]*[^\s:#;{}]+:(?:\$[0-9a-z-]{1,12}\$[^\s;]+|\{[A-Z0-9-]{3,12}\}[^\s;{]+)`)
	// cryptLinePattern is the oldest hash, too plain to stand on its own.
	cryptLinePattern = regexp.MustCompile(`^[^\s:#;{}]+:[./0-9A-Za-z]{13}(?::.*)?$`)
)

func secretContent(content string) string {
	if privateKeyPattern.MatchString(content) {
		return "holds a private key"
	}
	if passwordHashPattern.MatchString(content) || isCryptFile(content) {
		return "holds password hashes"
	}
	return ""
}

func isCryptFile(content string) bool {
	found := false
	for line := range strings.Lines(content) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !cryptLinePattern.MatchString(line) {
			return false
		}
		found = true
	}
	return found
}
