package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/nginxui/plugin-git-backup/internal/settings"
)

type manifest struct {
	IconPath string                     `json:"icon_path"`
	I18n     map[string]json.RawMessage `json:"i18n"`
	Events   []string                   `json:"events"`
	Schema   struct {
		Header   string `json:"header"`
		Settings []struct {
			Key         string   `json:"key"`
			Type        string   `json:"type"`
			DisplayName string   `json:"display_name"`
			HelpText    string   `json:"help_text"`
			Default     any      `json:"default"`
			BoundTo     []string `json:"bound_to"`
		} `json:"settings"`
	} `json:"settings_schema"`
}

func readManifest(t *testing.T) manifest {
	t.Helper()
	data, err := os.ReadFile("plugin.json")
	if err != nil {
		t.Fatal(err)
	}
	var m manifest
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// The form of plugin.json and the code that reads it must name the same keys
// and defaults.
func TestFormMatchesTheCode(t *testing.T) {
	m := readManifest(t)
	defaults := map[string]any{
		settings.KeyURL: nil, settings.KeyBranch: settings.DefaultBranch, settings.KeyFolder: settings.DefaultFolder,
		settings.KeyUsername: nil, settings.KeyToken: nil, settings.KeyHTTPProxy: nil, settings.KeyPrivateKey: nil, settings.KeyPassphrase: nil,
		settings.KeyHostKeys: nil, settings.KeyCA: nil, settings.KeyOnChange: true, settings.KeySchedule: settings.DefaultSchedule,
		settings.KeyAuthorName: settings.DefaultAuthorName, settings.KeyAuthorEmail: settings.DefaultAuthorEmail,
	}
	if len(m.Schema.Settings) != len(defaults) {
		t.Fatalf("the form has %d fields, the code reads %d", len(m.Schema.Settings), len(defaults))
	}
	for _, field := range m.Schema.Settings {
		want, known := defaults[field.Key]
		if !known || field.Default != want {
			t.Errorf("%s has the default %v, the code uses %v (known: %v)", field.Key, field.Default, want, known)
		}
		// Without bound_to a stored secret could be sent anywhere by a save.
		if field.Type == "secret" && len(field.BoundTo) == 0 {
			t.Errorf("the secret %s is bound to nothing", field.Key)
		}
		switch field.Key {
		case settings.KeyHTTPProxy:
			if field.Type != "secret" || !slices.Contains(field.BoundTo, settings.KeyURL) {
				t.Error("the HTTP proxy must be a secret bound to the repository URL")
			}
		case settings.KeyToken:
			if !slices.Contains(field.BoundTo, settings.KeyHTTPProxy) {
				t.Error("the token must be bound to the HTTP proxy")
			}
		}
	}
	if !slices.Equal(m.Events, changeEvents) {
		t.Errorf("events = %v, the code handles %v", m.Events, changeEvents)
	}
	if _, err := os.Stat(m.IconPath); err != nil {
		t.Error(err)
	}
}

var (
	entryPattern       = regexp.MustCompile(`(?m)^msgid "(.+)"\nmsgstr "(.*)"$`)
	noticePattern      = regexp.MustCompile(`(?m)^\t(?:title|content)\w+ += ("(?:.+)")$`)
	placeholderPattern = regexp.MustCompile(`%\{\w+\}`)
)

// Every text of the form and of the notifications is translated into every
// language of the manifest.
func TestTranslationsAreComplete(t *testing.T) {
	m := readManifest(t)
	texts := []string{m.Schema.Header}
	for _, field := range m.Schema.Settings {
		texts = append(texts, field.DisplayName)
		if field.HelpText != "" {
			texts = append(texts, field.HelpText)
		}
	}
	source, err := os.ReadFile("internal/backup/runner.go")
	if err != nil {
		t.Fatal(err)
	}
	notices := noticePattern.FindAllSubmatch(source, -1)
	if len(notices) != 7 {
		t.Fatalf("found %d notification texts", len(notices))
	}
	for _, match := range notices {
		var text string
		if err := json.Unmarshal(match[1], &text); err != nil {
			t.Fatal(err)
		}
		texts = append(texts, text)
	}

	files, err := filepath.Glob("locales/*.po")
	if err != nil || len(files) != len(m.I18n) {
		t.Fatalf("%d locale files for %d languages, %v", len(files), len(m.I18n), err)
	}
	for _, file := range files {
		language := strings.TrimSuffix(filepath.Base(file), ".po")
		if _, ok := m.I18n[language]; !ok {
			t.Errorf("%s is not in the i18n of the manifest", language)
		}
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		entries := map[string]string{}
		for _, match := range entryPattern.FindAllSubmatch(data, -1) {
			entries[string(match[1])] = string(match[2])
		}
		for _, text := range texts {
			translated := entries[text]
			if translated == "" {
				t.Errorf("%s does not translate %q", language, text)
			}
			if want, got := placeholderPattern.FindAllString(text, -1), placeholderPattern.FindAllString(translated, -1); !slices.Equal(want, got) {
				t.Errorf("%s: placeholders %v, want %v in %q", language, got, want, translated)
			}
			delete(entries, text)
		}
		for text := range entries {
			t.Errorf("%s translates %q, which nothing uses", language, text)
		}
	}
}
