// Package gittest runs real Git servers for the tests: git http-backend
// behind net/http and a small SSH server that starts git-upload-pack and
// git-receive-pack. Tests are skipped where git is not installed.
package gittest

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/ssh"
)

// User and Token are what the HTTP server accepts.
const (
	User  = "backup"
	Token = "correct-horse-token"
)

// Remote is a bare repository with a separate clone to look at it.
type Remote struct {
	t    testing.TB
	root string
	// Dir is the bare repository.
	Dir string
}

// New creates an empty bare repository.
func New(t testing.TB) *Remote {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	root := t.TempDir()
	r := &Remote{t: t, root: root, Dir: filepath.Join(root, "owner", "conf.git")}
	r.Recreate()
	return r
}

// Recreate makes the bare repository again after it was removed.
func (r *Remote) Recreate() {
	r.t.Helper()
	r.run(r.root, "init", "-q", "--bare", "-b", "main", r.Dir)
	r.run(r.Dir, "config", "http.receivepack", "true")
}

func (r *Remote) run(dir string, args ...string) string {
	r.t.Helper()
	out, err := r.try(dir, args...)
	if err != nil {
		r.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(out)
}

func (r *Remote) try(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_AUTHOR_NAME=Someone", "GIT_AUTHOR_EMAIL=someone@example.com",
		"GIT_COMMITTER_NAME=Someone", "GIT_COMMITTER_EMAIL=someone@example.com")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// Git runs git in the bare repository.
func (r *Remote) Git(args ...string) string {
	r.t.Helper()
	return r.run(r.Dir, args...)
}

// Commits counts the commits of a branch, 0 when it does not exist.
func (r *Remote) Commits(branch string) int {
	r.t.Helper()
	out, err := r.try(r.Dir, "rev-list", branch, "--")
	if err != nil {
		return 0
	}
	return len(strings.Fields(out))
}

// Files returns the paths and contents at the head of a branch, read through
// a fresh clone.
func (r *Remote) Files(branch string) map[string]string {
	r.t.Helper()
	dir := filepath.Join(r.t.TempDir(), "look")
	r.run(r.root, "clone", "-q", "-c", "core.autocrlf=false", "-b", branch, r.Dir, dir)
	r.run(dir, "fsck", "--strict")
	files := map[string]string{}
	for _, name := range strings.Split(r.run(dir, "ls-files"), "\n") {
		if name == "" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			r.t.Fatal(err)
		}
		files[name] = string(data)
	}
	return files
}

// Push commits files as someone else does.
func (r *Remote) Push(branch, message string, files map[string]string) {
	r.t.Helper()
	if err := r.TryPush(branch, message, files); err != nil {
		r.t.Fatal(err)
	}
}

// TryPush is Push for other goroutines.
func (r *Remote) TryPush(branch, message string, files map[string]string) error {
	dir, err := os.MkdirTemp(r.root, "other-*")
	if err != nil {
		return err
	}
	steps := [][]string{{"init", "-q", "-b", branch}, {"remote", "add", "origin", r.Dir}}
	if r.Commits(branch) > 0 {
		steps = append(steps, []string{"fetch", "-q", "origin", branch}, []string{"reset", "-q", "--hard", "FETCH_HEAD"})
	}
	for _, step := range steps {
		if out, err := r.try(dir, step...); err != nil {
			return errors.New(out)
		}
	}
	for name, content := range files {
		file := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			return err
		}
	}
	for _, step := range [][]string{{"add", "-A"}, {"commit", "-q", "-m", message}, {"push", "-q", "origin", "HEAD:refs/heads/" + branch}} {
		if out, err := r.try(dir, step...); err != nil {
			return errors.New(out)
		}
	}
	return nil
}

// HTTP serves the repository with git http-backend and basic auth.
type HTTP struct {
	*httptest.Server
	// URL is the address of the repository.
	URL string
	// Down makes the server answer 503.
	Down atomic.Bool
	// OnReceive runs before each push reaches the repository.
	OnReceive atomic.Pointer[func()]
}

// ServeHTTP starts the HTTP server, with TLS when secure is set.
func (r *Remote) ServeHTTP(secure bool) *HTTP {
	r.t.Helper()
	execPath := r.run(r.root, "--exec-path")
	backend := &cgi.Handler{
		Path: filepath.Join(execPath, "git-http-backend"),
		Env:  []string{"GIT_PROJECT_ROOT=" + r.root, "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=" + User},
	}
	h := &HTTP{}
	handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		user, token, _ := req.BasicAuth()
		switch {
		case h.Down.Load():
			http.Error(w, "maintenance", http.StatusServiceUnavailable)
			return
		case user != User || token != Token:
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			http.Error(w, "denied for "+user+":"+token, http.StatusUnauthorized)
			return
		}
		if hook := h.OnReceive.Load(); hook != nil && req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/git-receive-pack") {
			(*hook)()
		}
		backend.ServeHTTP(w, req)
	})
	if secure {
		h.Server = httptest.NewTLSServer(handler)
	} else {
		h.Server = httptest.NewServer(handler)
	}
	r.t.Cleanup(h.Close)
	h.URL = h.Server.URL + "/owner/conf.git"
	return h
}

// SSH is a running SSH server.
type SSH struct {
	// URL is the address of the repository.
	URL string
	// Address is host:port.
	Address string
	HostKey ssh.PublicKey
	// ClientKey is the private key the server accepts, as a file.
	ClientKey string
	// Logins counts the connections that got as far as logging in.
	Logins atomic.Int32
}

var commandPattern = regexp.MustCompile(`^(git-upload-pack|git-receive-pack) '(.*)'$`)

// ServeSSH starts the SSH server with an ed25519 host key.
func (r *Remote) ServeSSH() *SSH {
	r.t.Helper()
	_, hostPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		r.t.Fatal(err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPrivate)
	if err != nil {
		r.t.Fatal(err)
	}
	clientKey, clientPublic := NewKey(r.t, "")

	s := &SSH{HostKey: hostSigner.PublicKey(), ClientKey: clientKey}
	config := &ssh.ServerConfig{
		PublicKeyCallback: func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			s.Logins.Add(1)
			if conn.User() == "git" && string(key.Marshal()) == string(clientPublic.Marshal()) {
				return nil, nil
			}
			return nil, errors.New("unknown key")
		},
	}
	config.AddHostKey(hostSigner)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { listener.Close() })
	s.Address = listener.Addr().String()
	s.URL = "ssh://git@" + s.Address + r.Dir
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serveSSH(conn, config)
		}
	}()
	return s
}

func serveSSH(conn net.Conn, config *ssh.ServerConfig) {
	defer conn.Close()
	server, channels, requests, err := ssh.NewServerConn(conn, config)
	if err != nil {
		return
	}
	defer server.Close()
	go ssh.DiscardRequests(requests)
	for request := range channels {
		channel, requests, err := request.Accept()
		if err != nil {
			return
		}
		go serveSession(channel, requests)
	}
}

func serveSession(channel ssh.Channel, requests <-chan *ssh.Request) {
	defer channel.Close()
	for request := range requests {
		if request.Type != "exec" {
			_ = request.Reply(request.Type == "env", nil)
			continue
		}
		command := commandPattern.FindStringSubmatch(string(request.Payload[4:]))
		_ = request.Reply(command != nil, nil)
		if command == nil {
			return
		}
		cmd := exec.Command("git", strings.TrimPrefix(command[1], "git-"), command[2])
		cmd.Stdout, cmd.Stderr = channel, channel.Stderr()
		stdin, err := cmd.StdinPipe()
		if err != nil || cmd.Start() != nil {
			return
		}
		go func() {
			_, _ = io.Copy(stdin, channel)
			stdin.Close()
		}()
		var status [4]byte
		if cmd.Wait() != nil {
			binary.BigEndian.PutUint32(status[:], 128)
		}
		_, _ = channel.SendRequest("exit-status", false, status[:])
		return
	}
}

// NewKey returns a new private key as an OpenSSH file, encrypted when a
// passphrase is given, and its public key.
func NewKey(t testing.TB, passphrase string) (string, ssh.PublicKey) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var block *pem.Block
	if passphrase == "" {
		block, err = ssh.MarshalPrivateKey(private, "test")
	} else {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(private, "test", []byte(passphrase))
	}
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(block)), key
}
