package remote

import (
	"fmt"
	"net"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/nginxui/plugin-git-backup/internal/settings"
)

func TestProxyOptions(t *testing.T) {
	conn := NewConn(settings.Settings{HTTPProxy: "http://proxy.example.com:8080"})
	options := conn.proxyOptions()
	if options.URL != "http://proxy.example.com:8080" {
		t.Fatalf("proxy URL = %q", options.URL)
	}

	conn = NewConn(settings.Settings{})
	options = conn.proxyOptions()
	if options.URL != "" || options.Username != "" || options.Password != "" {
		t.Fatalf("empty proxy options = %+v", options)
	}

	conn = NewConn(settings.Settings{SSH: true, HTTPProxy: "http://proxy.example.com:8080"})
	options = conn.proxyOptions()
	if options.URL != "" || options.Username != "" || options.Password != "" {
		t.Fatalf("SSH proxy options = %+v", options)
	}
}

func TestProxyConnectionFailure(t *testing.T) {
	s := settings.Settings{HTTPProxy: "http://proxy.example.com:8080"}
	for _, cause := range []error{
		&net.DNSError{Err: "no such host", Name: "proxy.example.com"},
		syscall.ECONNREFUSED,
	} {
		err := fmt.Errorf("request failed: %w", &net.OpError{Op: "proxyconnect", Net: "tcp", Err: cause})
		expectFailure(t, explain(err, s), settings.KeyHTTPProxy, true, "HTTP proxy")
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	proxyURL := "http://" + listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	s = httpSettings(t, "http://git.example.com/repo.git", map[string]any{settings.KeyHTTPProxy: proxyURL})
	_, err = Check(t.Context(), NewConn(s))
	expectFailure(t, err, settings.KeyHTTPProxy, true, "HTTP proxy")

	repo := NewRepo(filepath.Join(t.TempDir(), "clone"))
	_, err = repo.Backup(t.Context(), NewConn(s), job(s, map[string]string{"nginx.conf": "1"}))
	expectFailure(t, err, settings.KeyHTTPProxy, true, "HTTP proxy")
}
