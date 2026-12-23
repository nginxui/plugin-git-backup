package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/nginxui/plugin-sdk-go"
	"github.com/nginxui/plugin-sdk-go/protocol"

	"github.com/nginxui/plugin-git-backup/internal/gittest"
	"github.com/nginxui/plugin-git-backup/internal/remote"
)

func TestMain(m *testing.M) {
	sdk.Logger.SetOutput(io.Discard)
	os.Exit(m.Run())
}

// fakeHost is Nginx UI with files in memory.
type fakeHost struct {
	mu        sync.Mutex
	files     map[string]string
	unlisted  map[string]bool // gone right after the list
	listErr   error
	notices   []string
	schedules map[string]string
}

func newHost(files map[string]string) *fakeHost {
	return &fakeHost{files: files, schedules: map[string]string{}, unlisted: map[string]bool{}}
}

func (h *fakeHost) NginxConfigList(context.Context) ([]string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Sorted(maps.Keys(h.files)), h.listErr
}

func (h *fakeHost) NginxConfigGet(_ context.Context, path string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.unlisted[path] {
		delete(h.files, path)
	}
	content, ok := h.files[path]
	if !ok {
		return "", &protocol.Error{Code: protocol.CodeInvalidParams, Message: "no such configuration file"}
	}
	if content == "too large" {
		return "", &protocol.Error{Code: protocol.CodeInvalidParams, Message: "file exceeds 1048576 bytes"}
	}
	return content, nil
}

func (h *fakeHost) Notify(_ context.Context, level, title, _ string, details any) error {
	data, err := json.Marshal(details)
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.notices = append(h.notices, level+": "+title+" "+string(data))
	return nil
}

func (h *fakeHost) CronRegister(_ context.Context, id, schedule, _ string) error {
	if strings.HasPrefix(schedule, "99") {
		return &protocol.Error{Code: protocol.CodeInvalidParams, Message: "parse failure\nminute out of range"}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.schedules[id] = schedule
	return nil
}

func (h *fakeHost) CronUnregister(_ context.Context, id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.schedules, id)
	return nil
}

func (h *fakeHost) write(path, content string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.files[path] = content
}

func (h *fakeHost) remove(path string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.files, path)
}

// told returns the notifications so far without their details.
func (h *fakeHost) told() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	titles := []string{}
	for _, notice := range h.notices {
		title, _, _ := strings.Cut(notice, " {")
		titles = append(titles, title)
	}
	return titles
}

var testTiming = Timing{
	Debounce: 100 * time.Millisecond,
	MaxWait:  400 * time.Millisecond,
	Start:    10 * time.Millisecond,
	Retry:    []time.Duration{30 * time.Millisecond, time.Hour},
}

func start(t *testing.T, host *fakeHost, dir string, values map[string]any) *Runner {
	t.Helper()
	r := New(host, dir, testTiming)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); r.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	if values != nil {
		if err := r.Configure(values); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func eventually(t *testing.T, what string, check func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if check() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func values(server *gittest.HTTP) map[string]any {
	return map[string]any{"repository_url": server.URL, "username": gittest.User, "token": gittest.Token}
}

const privateKey = "-----BEGIN EC PRIVATE KEY-----\nMHcCAQEE\n-----END EC PRIVATE KEY-----\n"

func TestChangesBecomeOneCommit(t *testing.T) {
	repo := gittest.New(t)
	server := repo.ServeHTTP(false)
	host := newHost(map[string]string{"nginx.conf": "events {}", "sites-available/a": "server {}"})
	r := start(t, host, t.TempDir(), values(server))
	eventually(t, "the first backup", func() bool { return repo.Commits("main") == 1 })
	if host.schedules["backup"] != "0 * * * *" {
		t.Fatalf("schedules = %v", host.schedules)
	}

	for i := range 5 {
		host.write("sites-available/a", fmt.Sprintf("server { listen %d; }", 8000+i))
		r.Changed()
		time.Sleep(20 * time.Millisecond)
	}
	host.write("sites-available/b", "server {}")
	r.Changed()
	eventually(t, "the second commit", func() bool { return repo.Commits("main") == 2 })
	time.Sleep(3 * testTiming.Debounce)
	if n := repo.Commits("main"); n != 2 {
		t.Fatalf("a burst made %d commits", n-1)
	}
	if subject := repo.Git("log", "-1", "--format=%s", "main"); subject != "Update sites-available/a, add sites-available/b" {
		t.Fatalf("subject = %q", subject)
	}

	host.remove("sites-available/b")
	r.Changed()
	eventually(t, "the removal", func() bool { return repo.Commits("main") == 3 })
	if _, there := repo.Files("main")["nginx/sites-available/b"]; there {
		t.Fatal("the deleted site is still in the repository")
	}
	if told := host.told(); !slices.Equal(told, []string{"success: Git backup is set up"}) {
		t.Fatalf("told = %q", told)
	}
}

func TestConstantChangesDoNotPutTheBackupOff(t *testing.T) {
	repo := gittest.New(t)
	host := newHost(map[string]string{"nginx.conf": "0"})
	r := start(t, host, t.TempDir(), values(repo.ServeHTTP(false)))
	eventually(t, "the first backup", func() bool { return repo.Commits("main") == 1 })

	host.write("nginx.conf", "1")
	for started := time.Now(); repo.Commits("main") < 2; time.Sleep(testTiming.Debounce / 4) {
		if time.Since(started) > 5*time.Second {
			t.Fatal("the backup waits for the changes to end")
		}
		r.Changed()
	}
}

func TestBackupOnChangeCanBeOff(t *testing.T) {
	repo := gittest.New(t)
	host := newHost(map[string]string{"nginx.conf": "0"})
	v := values(repo.ServeHTTP(false))
	v["backup_on_change"] = false
	v["schedule"] = ""
	r := start(t, host, t.TempDir(), v)
	eventually(t, "the first backup", func() bool { return repo.Commits("main") == 1 })
	host.write("nginx.conf", "1")
	r.Changed()
	time.Sleep(3 * testTiming.Debounce)
	if repo.Commits("main") != 1 || len(host.schedules) != 0 {
		t.Fatalf("%d commits, schedules %v", repo.Commits("main"), host.schedules)
	}
	r.Now()
	eventually(t, "the scheduled backup", func() bool { return repo.Commits("main") == 2 })
}

// Neither the files nor any commit may ever hold a key or a password hash.
func TestSecretsNeverReachTheRepository(t *testing.T) {
	repo := gittest.New(t)
	host := newHost(map[string]string{
		"nginx.conf":                  "events {}",
		"sites-available/site.key":    "MARKER-name",
		"sites-available/pasted":      "server {}\n" + privateKey + "MARKER-key",
		"conf.d/passwords.conf":       "# users\nMARKER:$apr1$abcdefgh$0123456789abcdefghijk.\n",
		"conf.d/des.conf":             "MARKER:rqXexS6ZhobKA\n",
		"conf.d/ldap.conf":            "MARKER:{SHA}2jmj7l5rSw0yVb/vlWAYkK/YBwk=\n",
		"streams-available/.htpasswd": "MARKER:plain",
		"conf.d/large.conf":           "too large",
		"conf.d/gone.conf":            "x",
		"conf.d/fine.conf":            "map $host $x { default $1; a:b $2; } # user:$1 {\n",
		"conf.d/.git/config.conf":     "[core]",
	})
	host.unlisted["conf.d/gone.conf"] = true
	r := start(t, host, t.TempDir(), values(repo.ServeHTTP(false)))
	eventually(t, "the notification", func() bool { return len(host.told()) == 2 })

	files := slices.Sorted(maps.Keys(repo.Files("main")))
	if want := []string{"nginx/conf.d/fine.conf", "nginx/nginx.conf"}; !slices.Equal(files, want) {
		t.Fatalf("files = %v, want %v", files, want)
	}
	notice := host.notices[1]
	for _, name := range []string{"site.key", "pasted", "passwords.conf", "des.conf", "ldap.conf", ".htpasswd", "large.conf (file exceeds 1048576 bytes)"} {
		if !strings.Contains(notice, name) {
			t.Errorf("the notification does not name %s: %s", name, notice)
		}
	}
	if strings.Contains(notice, "MARKER") || strings.Contains(notice, "gone.conf") {
		t.Errorf("notice = %s", notice)
	}

	// A file that gets a key later keeps its last clean version.
	host.write("conf.d/fine.conf", privateKey)
	host.write("nginx.conf", "events { }")
	r.Now()
	eventually(t, "the second backup", func() bool { return repo.Commits("main") == 2 })
	if got := repo.Files("main")["nginx/conf.d/fine.conf"]; !strings.HasPrefix(got, "map ") {
		t.Fatalf("fine.conf = %q", got)
	}
	for _, needle := range []string{"MARKER", "PRIVATE KEY"} {
		if found := repo.Git("log", "--all", "--oneline", "-S", needle); found != "" {
			t.Fatalf("%s is in the history: %s", needle, found)
		}
	}
}

func TestOutageIsReportedOnce(t *testing.T) {
	repo := gittest.New(t)
	server := repo.ServeHTTP(false)
	server.Down.Store(true)
	host := newHost(map[string]string{"nginx.conf": "events {}"})
	dir := t.TempDir()
	r := start(t, host, dir, values(server))
	failed := []string{"error: Git backup failed"}
	eventually(t, "the failure notification", func() bool { return slices.Equal(host.told(), failed) })
	// The state is saved after the notification.
	eventually(t, "the second failure in the state", func() bool { return loadState(r.stateFile).Failures == 2 })
	for range 3 {
		before := loadState(r.stateFile).Failures
		r.Now()
		eventually(t, "another failure", func() bool { return loadState(r.stateFile).Failures > before })
	}

	// A restart does not repeat it.
	restarted := start(t, host, dir, values(server))
	before := loadState(r.stateFile).Failures
	eventually(t, "the failure after the restart", func() bool { return loadState(r.stateFile).Failures > before })
	if told := host.told(); !slices.Equal(told, failed) {
		t.Fatalf("told = %q", told)
	}

	server.Down.Store(false)
	restarted.Now()
	eventually(t, "the recovery", func() bool {
		return slices.Equal(host.told(), append(slices.Clone(failed), "success: Git backup works again"))
	})
	if repo.Commits("main") != 1 {
		t.Fatalf("%d commits", repo.Commits("main"))
	}
}

func TestWrongTokenThenNewSettings(t *testing.T) {
	repo := gittest.New(t)
	server := repo.ServeHTTP(false)
	host := newHost(map[string]string{"nginx.conf": "events {}"})
	wrong := values(server)
	wrong["token"] = "wrong-token-value"
	r := start(t, host, t.TempDir(), wrong)
	eventually(t, "the failure", func() bool { return len(host.told()) == 1 })
	if r.due() != (time.Time{}) {
		t.Fatal("a wrong token is tried again on its own, which can lock the account")
	}

	// Saving another wrong token is answered again.
	wrong2 := maps.Clone(wrong)
	wrong2["token"] = "wrong-token-again"
	if err := r.Configure(wrong2); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the second failure", func() bool { return len(host.told()) == 2 })
	if err := r.Configure(values(server)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the recovery", func() bool { return len(host.told()) == 3 })
	for _, notice := range host.notices {
		if strings.Contains(notice, "wrong-token") || strings.Contains(notice, gittest.Token) {
			t.Fatalf("a token is in %s", notice)
		}
	}
	state, err := os.ReadFile(r.stateFile)
	if err != nil || strings.Contains(string(state), "token") {
		t.Fatalf("state = %s, %v", state, err)
	}
}

func TestHostProblemsChangeNothing(t *testing.T) {
	repo := gittest.New(t)
	host := newHost(map[string]string{"nginx.conf": "events {}", "conf.d/a.conf": "a"})
	r := start(t, host, t.TempDir(), values(repo.ServeHTTP(false)))
	eventually(t, "the first backup", func() bool { return repo.Commits("main") == 1 })

	for _, breakIt := range []func(){
		func() { host.files = map[string]string{} },
		func() { host.listErr = errors.New("input/output error") },
	} {
		host.mu.Lock()
		breakIt()
		host.mu.Unlock()
		before := loadState(r.stateFile).Failures
		r.Now()
		eventually(t, "the failure", func() bool { return loadState(r.stateFile).Failures > before })
	}
	if files := repo.Files("main"); len(files) != 2 {
		t.Fatalf("files = %v", files)
	}
}

func TestSettingsTest(t *testing.T) {
	repo := gittest.New(t)
	server := repo.ServeHTTP(false)
	host := newHost(map[string]string{"nginx.conf": "events {}"})
	r := New(host, t.TempDir(), testTiming)
	field := func(v map[string]any) string {
		t.Helper()
		result, err := r.Test(t.Context(), v)
		var invalid *protocol.Error
		if !errors.As(err, &invalid) {
			t.Fatalf("result = %+v, %v, want an error with a field", result, err)
		}
		return invalid.Data.(protocol.InvalidConfigData).Field
	}

	if result, err := r.Test(t.Context(), values(server)); err != nil || !result.OK {
		t.Fatalf("result = %+v, %v", result, err)
	}
	if got := field(map[string]any{}); got != "repository_url" {
		t.Fatalf("field = %s", got)
	}
	v := values(server)
	v["token"] = "wrong"
	if got := field(v); got != "token" {
		t.Fatalf("field = %s", got)
	}
	v = values(server)
	v["schedule"] = "99 * * * *"
	if got := field(v); got != "schedule" {
		t.Fatalf("field = %s", got)
	}
	server.Down.Store(true)
	if result, err := r.Test(t.Context(), values(server)); err != nil || result.OK || !strings.Contains(result.Message, "503") {
		t.Fatalf("result = %+v, %v", result, err)
	}
	if repo.Commits("main") != 0 || len(host.schedules) != 0 || len(host.notices) != 0 {
		t.Fatal("a test left something behind")
	}
	if _, err := os.Stat(filepath.Dir(r.stateFile) + "/repository.git"); err == nil {
		t.Fatal("a test made a clone")
	}
}

func TestBadScheduleIsReported(t *testing.T) {
	repo := gittest.New(t)
	host := newHost(map[string]string{"nginx.conf": "events {}"})
	v := values(repo.ServeHTTP(false))
	v["schedule"] = "99 * * * *"
	start(t, host, t.TempDir(), v)
	eventually(t, "the failure", func() bool { return len(host.told()) == 1 })
	if !strings.Contains(host.notices[0], "parse failure minute out of range") {
		t.Fatalf("notice = %s", host.notices[0])
	}
}

func TestCommitMessage(t *testing.T) {
	change := func(op remote.Op, path string) remote.Change { return remote.Change{Path: path, Op: op} }
	long := "sites-available/" + strings.Repeat("x", 80)
	for _, c := range []struct {
		changes []remote.Change
		want    string
	}{
		{[]remote.Change{change(remote.Modified, "nginx.conf")}, "Update nginx.conf\n"},
		{[]remote.Change{change(remote.Deleted, "a\nb.conf")}, "Delete a?b.conf\n"},
		{[]remote.Change{change(remote.Added, long)}, "Add " + long + "\n"},
		{[]remote.Change{change(remote.Added, "a"), change(remote.Deleted, "b")}, "Add a, delete b\n"},
		{
			[]remote.Change{change(remote.Added, long), change(remote.Modified, "b"), change(remote.Modified, "c")},
			"Add 1, update 2 nginx configuration files\n\n- add " + long + "\n- update b\n- update c\n",
		},
	} {
		if got := commitMessage(c.changes); got != c.want {
			t.Errorf("message = %q, want %q", got, c.want)
		}
	}

	many := make([]remote.Change, maxListed+7)
	for i := range many {
		many[i] = change(remote.Added, fmt.Sprintf("conf.d/%d.conf", i))
	}
	if got := commitMessage(many); !strings.HasSuffix(got, "\n- and 7 more\n") || !strings.HasPrefix(got, "Add 207 nginx") {
		t.Errorf("message = %.60q ... %q", got, got[len(got)-30:])
	}
}

func TestSecretContentLeavesConfigurationAlone(t *testing.T) {
	for _, content := range []string{
		"server { listen 80; return 301 https://$host$request_uri; }",
		"proxy_set_header Host $host:$server_port;\nproxy_pass http://u:$upstream$uri;",
		"log_format x '$remote_addr:$status$1$2';",
		"ssl_certificate /etc/ssl/a.pem;\n# -----BEGIN CERTIFICATE-----",
		"map $a $b {\n  ~^x:{2}$ 1;\n}",
		"",
	} {
		if reason := secretContent(content); reason != "" {
			t.Errorf("%q %s", content, reason)
		}
	}
}
