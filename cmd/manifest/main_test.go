package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// manifestDoc is the part of plugin.json the tests look at. Unknown members
// are fine: the spec schema checks the whole file in CI.
type manifestDoc struct {
	ID          string   `json:"id"`
	Version     string   `json:"version"`
	Permissions []string `json:"permissions"`
	Server      struct {
		Executables map[string]string `json:"executables"`
		Lifecycle   string            `json:"lifecycle"`
	} `json:"server"`
	PermissionReasons map[string]string `json:"permission_reasons"`
	I18n              map[string]struct {
		Name              string            `json:"name"`
		Description       string            `json:"description"`
		PermissionReasons map[string]string `json:"permission_reasons"`
	} `json:"i18n"`
}

func readPluginJSON(t *testing.T) ([]byte, manifestDoc) {
	t.Helper()
	root, err := repoRoot()
	if err != nil {
		t.Fatalf("repo root: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(root, "plugin.json"))
	if err != nil {
		t.Fatalf("read plugin.json: %v", err)
	}
	var m manifestDoc
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("decode plugin.json: %v", err)
	}
	return data, m
}

// executablePath is the packaged path build.sh gives one platform's binary.
func executablePath(platform string) string {
	name := "git-backup-" + platform
	if strings.HasPrefix(platform, "windows-") {
		name += ".exe"
	}
	return "server/dist/" + name
}

// The hand written file keeps the layout of the packaged ones, so a narrowed
// manifest differs from it only where the platform is concerned.
func TestPluginJSONIsLaidOut(t *testing.T) {
	data, _ := readPluginJSON(t)
	var compact bytes.Buffer
	if err := json.Compact(&compact, data); err != nil {
		t.Fatalf("compact: %v", err)
	}
	formatted, err := layout(compact.Bytes())
	if err != nil {
		t.Fatalf("layout: %v", err)
	}
	if !bytes.Equal(formatted, data) {
		t.Fatal("plugin.json is not laid out with two space indentation and a trailing newline")
	}
}

func TestManifestShape(t *testing.T) {
	_, m := readPluginJSON(t)

	if m.ID != "com.nginxui.git-backup" || m.Version == "" {
		t.Fatalf("id = %q, version = %q", m.ID, m.Version)
	}
	for locale, tr := range m.I18n {
		if tr.Name == "" || tr.Description == "" || len(tr.PermissionReasons) != len(m.Permissions) {
			t.Fatalf("i18n[%s] = %+v", locale, tr)
		}
	}
	if m.Server.Lifecycle != "resident" || len(m.Server.Executables) != 15 {
		t.Fatalf("server = %+v", m.Server)
	}
	for platform, path := range m.Server.Executables {
		if path != executablePath(platform) {
			t.Fatalf("executable %s = %q, build.sh packages %q", platform, path, executablePath(platform))
		}
	}
}

// A reason must explain a permission the plugin asks for, the host refuses
// the manifest otherwise.
func TestPermissionReasonsNameRequestedPermissions(t *testing.T) {
	_, m := readPluginJSON(t)
	check := func(where string, reasons map[string]string) {
		for permission := range reasons {
			if !slices.Contains(m.Permissions, permission) {
				t.Errorf("%s explains %q, which is not in permissions", where, permission)
			}
		}
	}
	check("permission_reasons", m.PermissionReasons)
	for locale, translated := range m.I18n {
		check(fmt.Sprintf("i18n.%s.permission_reasons", locale), translated.PermissionReasons)
	}
}

func TestFilterPlatformKeepsOnlyOneExecutable(t *testing.T) {
	data, m := readPluginJSON(t)

	for platform, path := range m.Server.Executables {
		narrowed, err := FilterPlatform(data, platform)
		if err != nil {
			t.Fatalf("filter %s: %v", platform, err)
		}

		var got manifestDoc
		if err := json.Unmarshal(narrowed, &got); err != nil {
			t.Fatalf("decode %s: %v", platform, err)
		}
		if len(got.Server.Executables) != 1 || got.Server.Executables[platform] != path {
			t.Fatalf("executables for %s = %v", platform, got.Server.Executables)
		}

		// Everything but the executables map survives byte for byte.
		restored, err := withExecutablesOf(narrowed, data)
		if err != nil {
			t.Fatalf("restore %s: %v", platform, err)
		}
		if !bytes.Equal(restored, data) {
			t.Fatalf("the %s manifest differs from plugin.json beyond server.executables", platform)
		}
	}

	if _, err := FilterPlatform(data, "plan9-386"); err == nil {
		t.Fatal("an undeclared platform must be refused")
	}
}

// serverExecutables decodes a manifest down to its server block and finds
// server.executables in it.
func serverExecutables(data []byte) (manifest object, at int, server object, exeAt int, err error) {
	if manifest, err = decodeObject(data); err != nil {
		return
	}
	at = manifest.index("server")
	if server, err = decodeObject(manifest[at].Value); err != nil {
		return
	}
	exeAt = server.index("executables")
	return
}

// withExecutablesOf puts the server.executables of source back into a
// narrowed manifest.
func withExecutablesOf(narrowed, source []byte) ([]byte, error) {
	manifest, at, server, exeAt, err := serverExecutables(narrowed)
	if err != nil {
		return nil, err
	}
	_, _, sourceServer, sourceExeAt, err := serverExecutables(source)
	if err != nil {
		return nil, err
	}
	server[exeAt].Value = sourceServer[sourceExeAt].Value
	manifest[at].Value = server.encode()
	return layout(manifest.encode())
}
