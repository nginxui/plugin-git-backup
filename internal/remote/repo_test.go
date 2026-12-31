package remote

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/nginxui/plugin-git-backup/internal/gittest"
	"github.com/nginxui/plugin-git-backup/internal/settings"
)

func parse(t *testing.T, values map[string]any) settings.Settings {
	t.Helper()
	s, err := settings.Parse(values)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func httpSettings(t *testing.T, url string, more map[string]any) settings.Settings {
	t.Helper()
	values := map[string]any{"repository_url": url, "username": gittest.User, "token": gittest.Token}
	for key, value := range more {
		values[key] = value
	}
	return parse(t, values)
}

// job backs up files. Everything ending in .conf belongs to the backup.
func job(s settings.Settings, files map[string]string) Job {
	snapshot := Snapshot{
		Owns: func(path string) bool { return strings.HasSuffix(path, ".conf") },
		Read: func(path string) ([]byte, error) { return []byte(files[path]), nil },
	}
	for path := range files {
		snapshot.Files = append(snapshot.Files, path)
	}
	return Job{
		Settings: s,
		Snapshot: snapshot,
		Message:  func(changes []Change) string { return fmt.Sprint(changes) },
		Time:     time.Now(),
	}
}

func mustBackup(t *testing.T, repo *Repo, conn *Conn, j Job) Result {
	t.Helper()
	result, err := repo.Backup(t.Context(), conn, j)
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	return result
}

func expectFiles(t *testing.T, r *gittest.Remote, branch string, want map[string]string) {
	t.Helper()
	if got := r.Files(branch); !reflect.DeepEqual(got, want) {
		t.Fatalf("files on %s = %v, want %v", branch, got, want)
	}
}

func expectFailure(t *testing.T, err error, field string, temporary bool, text string) {
	t.Helper()
	var failure *Failure
	if !errors.As(err, &failure) {
		t.Fatalf("error = %v, want a Failure", err)
	}
	if failure.Field != field || failure.Temporary != temporary || !strings.Contains(failure.Message, text) {
		t.Fatalf("failure = %+v, want field %q, temporary %v and %q", failure, field, temporary, text)
	}
	if strings.Contains(failure.Message, gittest.Token) {
		t.Fatalf("the message repeats the token: %s", failure.Message)
	}
}

func TestBackupLifecycle(t *testing.T) {
	remote := gittest.New(t)
	server := remote.ServeHTTP(false)
	s := httpSettings(t, server.URL, nil)
	conn := NewConn(s)
	repo := NewRepo(filepath.Join(t.TempDir(), "clone"))

	// The repository is empty at first.
	files := map[string]string{"nginx.conf": "events {}\n", "conf.d/a.conf": "a\r\n", "conf.d/b.conf": "b"}
	first := mustBackup(t, repo, conn, job(s, files))
	if len(first.Changes) != 3 || first.Commit == "" {
		t.Fatalf("first = %+v", first)
	}
	expectFiles(t, remote, "main", map[string]string{"nginx/nginx.conf": "events {}\n", "nginx/conf.d/a.conf": "a\r\n", "nginx/conf.d/b.conf": "b"})
	if author := remote.Git("log", "-1", "--format=%an <%ae>", "main"); author != "Nginx UI <nginx-ui@localhost>" {
		t.Fatalf("author = %s", author)
	}

	// Nothing changed, so there is no commit.
	if again := mustBackup(t, repo, conn, job(s, files)); again.Commit != "" || remote.Commits("main") != 1 {
		t.Fatalf("again = %+v, %d commits", again, remote.Commits("main"))
	}

	// One file changes, one goes away with its directory left in place.
	files["conf.d/a.conf"] = "a2"
	delete(files, "conf.d/b.conf")
	second := mustBackup(t, repo, conn, job(s, files))
	if want := []Change{{"conf.d/a.conf", Modified}, {"conf.d/b.conf", Deleted}}; !reflect.DeepEqual(second.Changes, want) {
		t.Fatalf("changes = %v, want %v", second.Changes, want)
	}
	expectFiles(t, remote, "main", map[string]string{"nginx/nginx.conf": "events {}\n", "nginx/conf.d/a.conf": "a2"})

	// A directory without files disappears.
	delete(files, "conf.d/a.conf")
	mustBackup(t, repo, conn, job(s, files))
	expectFiles(t, remote, "main", map[string]string{"nginx/nginx.conf": "events {}\n"})

	// A new clone gives the same result, also after the old one was damaged.
	if err := os.RemoveAll(filepath.Join(repo.dir, "objects")); err != nil {
		t.Fatal(err)
	}
	files["conf.d/c.conf"] = "c"
	mustBackup(t, repo, conn, job(s, files))
	expectFiles(t, remote, "main", map[string]string{"nginx/nginx.conf": "events {}\n", "nginx/conf.d/c.conf": "c"})
	if n := remote.Commits("main"); n != 4 {
		t.Fatalf("%d commits, want 4", n)
	}
}

func TestBackupThroughHTTPProxy(t *testing.T) {
	remote := gittest.New(t)
	remote.Push("main", "initial", map[string]string{"README.md": "initial"})
	server := remote.ServeHTTP(false)
	target, err := url.Parse(server.Server.URL)
	if err != nil {
		t.Fatal(err)
	}

	var receiveInfo, uploadInfo, receivePost atomic.Int64
	reverse := httputil.NewSingleHostReverseProxy(target)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Query().Get("service") == "git-receive-pack":
			receiveInfo.Add(1)
		case r.Method == http.MethodGet && r.URL.Query().Get("service") == "git-upload-pack":
			uploadInfo.Add(1)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git-receive-pack"):
			receivePost.Add(1)
		}
		reverse.ServeHTTP(w, r)
	}))
	defer proxy.Close()

	s := httpSettings(t, server.URL, map[string]any{settings.KeyHTTPProxy: proxy.URL})
	conn := NewConn(s)
	if _, err := Check(t.Context(), conn); err != nil {
		t.Fatalf("check through proxy: %v", err)
	}
	if receiveInfo.Load() == 0 {
		t.Fatal("connection check did not reach the proxy")
	}

	mustBackup(t, NewRepo(filepath.Join(t.TempDir(), "clone")), conn, job(s, map[string]string{"nginx.conf": "events {}"}))
	if uploadInfo.Load() == 0 {
		t.Error("fetch did not reach the proxy")
	}
	if receivePost.Load() == 0 {
		t.Error("git-receive-pack POST did not reach the proxy")
	}
	expectFiles(t, remote, "main", map[string]string{"README.md": "initial", "nginx/nginx.conf": "events {}"})
}

func TestBackupKeepsForeignContent(t *testing.T) {
	remote := gittest.New(t)
	for i := range 3 {
		remote.Push("main", "docs", map[string]string{"README.md": fmt.Sprint("readme ", i), "nginx/NOTES.md": "notes", "nginx/old.conf": "old", "app/x.conf": "x"})
	}
	server := remote.ServeHTTP(false)
	s := httpSettings(t, server.URL, nil)
	conn := NewConn(s)
	repo := NewRepo(filepath.Join(t.TempDir(), "clone"))

	mustBackup(t, repo, conn, job(s, map[string]string{"nginx.conf": "1"}))
	expectFiles(t, remote, "main", map[string]string{"README.md": "readme 2", "nginx/NOTES.md": "notes", "app/x.conf": "x", "nginx/nginx.conf": "1"})
	if n := remote.Commits("main"); n != 4 {
		t.Fatalf("%d commits, the history was not kept", n)
	}

	// Someone else pushes between two backups.
	remote.Push("main", "more docs", map[string]string{"README.md": "readme 4"})
	mustBackup(t, repo, conn, job(s, map[string]string{"nginx.conf": "2"}))
	expectFiles(t, remote, "main", map[string]string{"README.md": "readme 4", "nginx/NOTES.md": "notes", "app/x.conf": "x", "nginx/nginx.conf": "2"})

	// Someone else changes our file: the next backup puts the real one back.
	remote.Push("main", "tamper", map[string]string{"nginx/nginx.conf": "tampered"})
	mustBackup(t, repo, conn, job(s, map[string]string{"nginx.conf": "2"}))
	if got := remote.Files("main")["nginx/nginx.conf"]; got != "2" {
		t.Fatalf("nginx.conf = %q", got)
	}
}

func TestBackupReplaysOnALostRace(t *testing.T) {
	remote := gittest.New(t)
	remote.Push("main", "start", map[string]string{"README.md": "0"})
	server := remote.ServeHTTP(false)
	s := httpSettings(t, server.URL, nil)
	repo := NewRepo(filepath.Join(t.TempDir(), "clone"))

	// The other commit arrives after the backup saw the branch and before its
	// push gets to the repository, twice.
	races := 0
	hook := func() {
		if races < 2 {
			races++
			if err := remote.TryPush("main", "race", map[string]string{"README.md": fmt.Sprint(races)}); err != nil {
				t.Errorf("race: %v", err)
			}
		}
	}
	server.OnReceive.Store(&hook)
	mustBackup(t, repo, NewConn(s), job(s, map[string]string{"nginx.conf": "1"}))
	expectFiles(t, remote, "main", map[string]string{"README.md": "2", "nginx/nginx.conf": "1"})
	if n := remote.Commits("main"); races != 2 || n != 4 {
		t.Fatalf("%d races and %d commits, want 2 and 4", races, n)
	}

	// A branch that never holds still is left alone.
	hook = func() {
		races++
		if err := remote.TryPush("main", "race", map[string]string{"README.md": fmt.Sprint(races)}); err != nil {
			t.Errorf("race: %v", err)
		}
	}
	_, err := repo.Backup(t.Context(), NewConn(s), job(s, map[string]string{"nginx.conf": "2"}))
	expectFailure(t, err, "", true, "changes all the time")
}

func TestBackupCreatesAMissingBranch(t *testing.T) {
	remote := gittest.New(t)
	remote.Push("main", "start", map[string]string{"README.md": "0"})
	server := remote.ServeHTTP(false)
	s := httpSettings(t, server.URL, map[string]any{"branch": "servers/web-1", "folder": ""})

	mustBackup(t, NewRepo(filepath.Join(t.TempDir(), "clone")), NewConn(s), job(s, map[string]string{"nginx.conf": "1"}))
	expectFiles(t, remote, "servers/web-1", map[string]string{"nginx.conf": "1"})
	expectFiles(t, remote, "main", map[string]string{"README.md": "0"})
}

func TestBackupKeepsWhatItCannotRead(t *testing.T) {
	remote := gittest.New(t)
	server := remote.ServeHTTP(false)
	s := httpSettings(t, server.URL, nil)
	conn := NewConn(s)
	repo := NewRepo(filepath.Join(t.TempDir(), "clone"))
	mustBackup(t, repo, conn, job(s, map[string]string{"nginx.conf": "1", "a.conf": "a", "b.conf": "b", "c.conf": "c"}))

	second := job(s, map[string]string{"nginx.conf": "2", "a.conf": "", "b.conf": ""})
	read := second.Snapshot.Read
	second.Snapshot.Read = func(path string) ([]byte, error) {
		switch path {
		case "a.conf":
			return nil, ErrKeep
		case "b.conf":
			return nil, ErrGone
		}
		return read(path)
	}
	mustBackup(t, repo, conn, second)
	expectFiles(t, remote, "main", map[string]string{"nginx/nginx.conf": "2", "nginx/a.conf": "a"})

	// A list that may be cut short deletes nothing.
	third := job(s, map[string]string{"nginx.conf": "3"})
	third.Snapshot.Incomplete = true
	mustBackup(t, repo, conn, third)
	expectFiles(t, remote, "main", map[string]string{"nginx/nginx.conf": "3", "nginx/a.conf": "a"})

	// An error in the middle leaves the repository as it is.
	broken := errors.New("host is gone")
	fourth := job(s, map[string]string{"nginx.conf": "4"})
	fourth.Snapshot.Read = func(string) ([]byte, error) { return nil, broken }
	if _, err := repo.Backup(t.Context(), conn, fourth); !errors.Is(err, broken) || errors.As(err, new(*Failure)) {
		t.Fatalf("error = %v, want the error of the host as it is", err)
	}
	expectFiles(t, remote, "main", map[string]string{"nginx/nginx.conf": "3", "nginx/a.conf": "a"})
}

// A clone knows commits its server has. Used with another server, or after the
// repository was replaced, it would leave them out of the push.
func TestCloneFollowsTheRepository(t *testing.T) {
	first, second := gittest.New(t), gittest.New(t)
	files := map[string]string{"nginx.conf": "1", "conf.d/a.conf": "a"}
	first.Push("main", "start", map[string]string{"nginx/nginx.conf": "1", "nginx/conf.d/a.conf": "a", "README.md": "x"})
	repo := NewRepo(filepath.Join(t.TempDir(), "clone"))
	backup := func(url string) {
		t.Helper()
		s := httpSettings(t, url, nil)
		mustBackup(t, repo, NewConn(s), job(s, files))
	}
	want := map[string]string{"nginx/nginx.conf": "1", "nginx/conf.d/a.conf": "a"}

	backup(first.ServeHTTP(false).URL)
	server := second.ServeHTTP(false)
	backup(server.URL)
	expectFiles(t, second, "main", want)

	// The same address gets a new, empty repository.
	second.Push("main", "docs", map[string]string{"README.md": "y"})
	files["conf.d/b.conf"] = "b"
	backup(server.URL)
	if err := os.RemoveAll(second.Dir); err != nil {
		t.Fatal(err)
	}
	second.Recreate()
	backup(server.URL)
	want["nginx/conf.d/b.conf"] = "b"
	expectFiles(t, second, "main", want)
}

func TestDamagedCloneIsReplaced(t *testing.T) {
	remote := gittest.New(t)
	remote.Push("main", "start", map[string]string{"README.md": "x"})
	s := httpSettings(t, remote.ServeHTTP(false).URL, nil)
	repo := NewRepo(filepath.Join(t.TempDir(), "clone"))
	mustBackup(t, repo, NewConn(s), job(s, map[string]string{"nginx.conf": "0"}))

	// What a power failure can leave behind.
	for i, pattern := range []string{"objects/??/*", "objects/pack/*", "refs/remotes/origin/*", "shallow"} {
		files, err := filepath.Glob(filepath.Join(repo.dir, pattern))
		if err != nil || len(files) == 0 {
			t.Fatalf("%s matches %v, %v", pattern, files, err)
		}
		for _, file := range files {
			if err := os.Chmod(file, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(file, 0); err != nil {
				t.Fatal(err)
			}
		}
		content := fmt.Sprint(i + 1)
		mustBackup(t, repo, NewConn(s), job(s, map[string]string{"nginx.conf": content}))
		expectFiles(t, remote, "main", map[string]string{"README.md": "x", "nginx/nginx.conf": content})
	}
}

func TestBackupRefusesAFolderThatIsAFile(t *testing.T) {
	remote := gittest.New(t)
	remote.Push("main", "start", map[string]string{"nginx": "a file"})
	s := httpSettings(t, remote.ServeHTTP(false).URL, nil)
	_, err := NewRepo(filepath.Join(t.TempDir(), "clone")).Backup(t.Context(), NewConn(s), job(s, map[string]string{"nginx.conf": "1"}))
	expectFailure(t, err, settings.KeyFolder, false, "is a file")
}

func TestHTTPFailures(t *testing.T) {
	remote := gittest.New(t)
	server := remote.ServeHTTP(false)
	files := map[string]string{"nginx.conf": "1"}
	backup := func(s settings.Settings) error {
		_, err := NewRepo(filepath.Join(t.TempDir(), "clone")).Backup(t.Context(), NewConn(s), job(s, files))
		return err
	}

	wrong := httpSettings(t, server.URL, map[string]any{"token": "wrong-token-value"})
	err := backup(wrong)
	expectFailure(t, err, settings.KeyToken, false, "401")
	if strings.Contains(err.Error(), "wrong-token-value") {
		t.Fatalf("the body of the server leaked: %v", err)
	}
	expectFailure(t, backup(httpSettings(t, server.Server.URL+"/owner/none.git", nil)), settings.KeyURL, false, "does not exist")

	server.Down.Store(true)
	expectFailure(t, backup(httpSettings(t, server.URL, nil)), "", true, "503")
	server.Down.Store(false)

	remote.Git("config", "http.receivepack", "false")
	expectFailure(t, backup(httpSettings(t, server.URL, nil)), settings.KeyToken, false, "403")
	remote.Git("config", "http.receivepack", "true")

	url := server.URL
	server.Close()
	expectFailure(t, backup(httpSettings(t, url, nil)), "", true, "refused the connection")
	if remote.Commits("main") != 0 {
		t.Fatal("a failed backup left a commit")
	}
}

func TestPushRefusedByAHook(t *testing.T) {
	remote := gittest.New(t)
	hook := filepath.Join(remote.Dir, "hooks", "pre-receive")
	if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s := httpSettings(t, remote.ServeHTTP(false).URL, nil)
	_, err := NewRepo(filepath.Join(t.TempDir(), "clone")).Backup(t.Context(), NewConn(s), job(s, map[string]string{"nginx.conf": "1"}))
	expectFailure(t, err, settings.KeyBranch, false, "pre-receive hook declined")
}

func TestTLSIsVerified(t *testing.T) {
	remote := gittest.New(t)
	server := remote.ServeHTTP(true)
	_, err := Check(t.Context(), NewConn(httpSettings(t, server.URL, nil)))
	expectFailure(t, err, settings.KeyCA, false, "unknown authority")

	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	s := httpSettings(t, server.URL, map[string]any{"ca_certificate": string(ca)})
	if message, err := Check(t.Context(), NewConn(s)); err != nil || !strings.Contains(message, "empty") {
		t.Fatalf("check = %q, %v", message, err)
	}
	mustBackup(t, NewRepo(filepath.Join(t.TempDir(), "clone")), NewConn(s), job(s, map[string]string{"nginx.conf": "1"}))
	expectFiles(t, remote, "main", map[string]string{"nginx/nginx.conf": "1"})
}

// A redirect to another server must never carry the token there.
func TestRedirectToAnotherServerIsRefused(t *testing.T) {
	reached := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer other.Close()
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.RequestURI(), http.StatusFound)
	}))
	defer first.Close()

	_, err := Check(t.Context(), NewConn(httpSettings(t, first.URL+"/owner/conf.git", nil)))
	expectFailure(t, err, settings.KeyURL, false, "redirects to another server")
	if reached {
		t.Fatal("the redirect was followed")
	}
}

func TestSSH(t *testing.T) {
	remote := gittest.New(t)
	server := remote.ServeSSH()
	values := func(hostKeys string) map[string]any {
		return map[string]any{"repository_url": server.URL, "ssh_private_key": server.ClientKey, "ssh_known_hosts": hostKeys}
	}
	host, port, _ := net.SplitHostPort(server.Address)
	line := fmt.Sprintf("[%s]:%s %s", host, port, ssh.MarshalAuthorizedKey(server.HostKey))
	fingerprint := ssh.FingerprintSHA256(server.HostKey)
	_, strange := gittest.NewKey(t, "")

	// Every way to enter the right key works.
	for i, hostKeys := range []string{line, fingerprint, string(ssh.MarshalAuthorizedKey(server.HostKey))} {
		s := parse(t, values(hostKeys))
		if message, err := Check(t.Context(), NewConn(s)); err != nil || !strings.HasPrefix(message, "Connected") {
			t.Fatalf("check with %q = %q, %v", hostKeys, message, err)
		}
		mustBackup(t, NewRepo(filepath.Join(t.TempDir(), "clone")), NewConn(s), job(s, map[string]string{"nginx.conf": fmt.Sprint(i)}))
		expectFiles(t, remote, "main", map[string]string{"nginx/nginx.conf": fmt.Sprint(i)})
	}

	// A wrong or missing one stops before the login.
	logins := server.Logins.Load()
	for _, hostKeys := range []string{
		ssh.FingerprintSHA256(strange),
		fmt.Sprintf("[%s]:%s %s", host, port, ssh.MarshalAuthorizedKey(strange)),
		"other.example.com " + string(ssh.MarshalAuthorizedKey(server.HostKey)),
		"@revoked * " + string(ssh.MarshalAuthorizedKey(server.HostKey)),
		"",
	} {
		_, err := Check(t.Context(), NewConn(parse(t, values(hostKeys))))
		expectFailure(t, err, settings.KeyHostKeys, false, "host key")
		if hostKeys == "" && !strings.Contains(err.Error(), fingerprint) {
			t.Fatalf("the message does not name the fingerprint: %v", err)
		}
	}
	if server.Logins.Load() != logins {
		t.Fatal("the key was offered to an unverified server")
	}

	stranger, _ := gittest.NewKey(t, "")
	wrongKey := values(fingerprint)
	wrongKey["ssh_private_key"] = stranger
	_, err := Check(t.Context(), NewConn(parse(t, wrongKey)))
	expectFailure(t, err, settings.KeyPrivateKey, false, "does not accept the SSH key")

	missing := values(fingerprint)
	missing["repository_url"] = "ssh://git@" + server.Address + "/none.git"
	_, err = Check(t.Context(), NewConn(parse(t, missing)))
	expectFailure(t, err, settings.KeyURL, false, "does not exist")
}

// A server that accepts the connection and then says nothing must not hold a
// backup up.
func TestSilentServerTimesOut(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	key, _ := gittest.NewKey(t, "")
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()

	for _, s := range []settings.Settings{
		parse(t, map[string]any{"repository_url": "ssh://git@" + listener.Addr().String() + "/x.git", "ssh_private_key": key}),
		httpSettings(t, "http://"+listener.Addr().String()+"/x.git", nil),
	} {
		started := time.Now()
		_, err := Check(ctx, NewConn(s))
		expectFailure(t, err, "", true, "in time")
		if took := time.Since(started); took > 5*time.Second {
			t.Fatalf("the check took %s", took)
		}
	}
}
