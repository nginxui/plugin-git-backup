package backup

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/nginxui/plugin-git-backup/internal/remote"
)

const (
	// maxSubject is where git tools cut the first line.
	maxSubject = 72
	// maxListed bounds the files a commit message names.
	maxListed = 200
)

// commitMessage names the changed files: in the first line when they fit,
// otherwise in a list below it.
func commitMessage(changes []remote.Change) string {
	parts := make([]string, len(changes))
	for i, change := range changes {
		parts[i] = string(change.Op) + " " + printable(change.Path)
	}
	if subject := capitalize(strings.Join(parts, ", ")); len(subject) <= maxSubject || len(changes) == 1 {
		return subject + "\n"
	}

	counts := map[remote.Op]int{}
	for _, change := range changes {
		counts[change.Op]++
	}
	var summary []string
	for _, op := range []remote.Op{remote.Added, remote.Modified, remote.Deleted} {
		if n := counts[op]; n > 0 {
			summary = append(summary, fmt.Sprintf("%s %d", op, n))
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s nginx configuration files\n\n", capitalize(strings.Join(summary, ", ")))
	for i, part := range parts {
		if i == maxListed {
			fmt.Fprintf(&b, "- and %d more\n", len(parts)-maxListed)
			break
		}
		b.WriteString("- " + part + "\n")
	}
	return b.String()
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// printable keeps a file name on one line.
func printable(s string) string {
	return strings.Map(func(c rune) rune {
		if unicode.IsControl(c) || c == unicode.ReplacementChar {
			return '?'
		}
		return c
	}, s)
}

// oneLine joins the lines of an error message of the host.
func oneLine(s string) string {
	return printable(strings.Join(strings.Fields(s), " "))
}
