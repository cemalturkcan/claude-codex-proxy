package main

import (
	"bytes"
	"encoding/json"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestMCPCommandListsMediaTools(t *testing.T) {
	input := strings.NewReader("{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/list\"}\n")
	var output bytes.Buffer
	if err := run([]string{"mcp"}, input, &output); err != nil {
		t.Fatal(err)
	}
	var response struct{ Result struct{ Tools []Tool } }
	if err := json.Unmarshal(output.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	tools := response.Result.Tools
	if len(tools) != 2 || tools[0].Name != "listen" || tools[1].Name != "watch" {
		t.Fatal(tools)
	}
}

func TestVersionPrintsBuildCommit(t *testing.T) {
	var output bytes.Buffer
	if err := run([]string{"--version"}, nil, &output); err != nil || output.String() != "dev\n" {
		t.Fatal(err, output.String())
	}
}

func TestDefaultSocketPathIsInRuntimeDir(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1000")
	t.Setenv("ASTRA_GATEWAY_SOCKET", "")
	path, own, err := socketPath()
	if err != nil || path != "/run/user/1000/claude-codex-proxy/gateway.sock" || !own {
		t.Fatal(path, own, err)
	}
}

func TestSocketPathOverride(t *testing.T) {
	t.Setenv("ASTRA_GATEWAY_SOCKET", "/tmp/x/g.sock")
	path, own, err := socketPath()
	if err != nil || path != "/tmp/x/g.sock" || own {
		t.Fatal(path, own, err)
	}
}

func TestSocketPathNeedsRuntimeDir(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "")
	t.Setenv("ASTRA_GATEWAY_SOCKET", "")
	if _, _, err := socketPath(); err == nil {
		t.Fatal("expected error")
	}
}

func socketTestDir(t *testing.T) string {
	dir, err := os.MkdirTemp("", "ccp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func TestListenCreatesPrivateDirAndSocket(t *testing.T) {
	path := filepath.Join(socketTestDir(t), "claude-codex-proxy", "gateway.sock")
	ln, err := listenSocket(path, true)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	dir, _ := os.Stat(filepath.Dir(path))
	sock, _ := os.Stat(path)
	if dir.Mode().Perm() != 0o700 || sock.Mode().Perm() != 0o600 || sock.Mode()&os.ModeSocket == 0 {
		t.Fatal(dir.Mode(), sock.Mode())
	}
}

func TestListenRefusesWhenAnotherInstanceRuns(t *testing.T) {
	path := filepath.Join(socketTestDir(t), "g.sock")
	ln, err := listenSocket(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if _, err := listenSocket(path, false); err == nil {
		t.Fatal("second instance started")
	}
}

func TestListenReplacesStaleSocket(t *testing.T) {
	path := filepath.Join(socketTestDir(t), "g.sock")
	stale, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	stale.(*net.UnixListener).SetUnlinkOnClose(false)
	stale.Close()
	ln, err := listenSocket(path, false)
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
}

func TestListenRefusesOtherFileType(t *testing.T) {
	path := filepath.Join(socketTestDir(t), "g.sock")
	os.WriteFile(path, []byte("x"), 0o600)
	if _, err := listenSocket(path, false); err == nil {
		t.Fatal("regular file replaced")
	}
	if data, _ := os.ReadFile(path); string(data) != "x" {
		t.Fatal("file changed")
	}
}

func TestBackendURLSeamNeedsLivecheck(t *testing.T) {
	t.Setenv("ASTRA_BACKEND_URL", "http://127.0.0.1:9/codex")
	t.Setenv("ASTRA_LIVECHECK", "")
	if backendBaseURL() != codexBaseURL {
		t.Fatal(backendBaseURL())
	}
	t.Setenv("ASTRA_LIVECHECK", "1")
	if backendBaseURL() != "http://127.0.0.1:9/codex" {
		t.Fatal(backendBaseURL())
	}
}

func TestListenRefusesASocketItCannotDial(t *testing.T) {
	path := filepath.Join(socketTestDir(t), "g.sock")
	stale, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	stale.(*net.UnixListener).SetUnlinkOnClose(false)
	stale.Close()
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if ln, err := listenSocket(path, false); err == nil {
		ln.Close()
		t.Fatal("socket replaced although the dial failed for another reason than a refused connection")
	}
}

func TestListenRefusesASocketOfAnotherUser(t *testing.T) {
	var path string
	for _, candidate := range []string{"/run/dbus/system_bus_socket", "/run/systemd/journal/stdout", "/run/systemd/private"} {
		if info, err := os.Lstat(candidate); err == nil && info.Mode()&os.ModeSocket != 0 && info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
			path = candidate
			break
		}
	}
	if path == "" {
		t.Skip("no socket of another user on this machine")
	}
	_, err := listenSocket(path, false)
	if err == nil || !strings.Contains(err.Error(), "belongs to another user") {
		t.Fatalf("error = %v", err)
	}
}

func TestServeStartRemovesOldExpansions(t *testing.T) {
	_, cache, _ := mediaEnv(t)
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("ASTRA_GATEWAY_SOCKET", filepath.Join(socketTestDir(t), "g.sock"))
	dir := agedEntry(t, cache, "old-listen-"+mediaVersion, 8*24*time.Hour)
	held := make(chan os.Signal, 1)
	signal.Notify(held, syscall.SIGTERM)
	done := make(chan error, 1)
	go func() { done <- serve() }()
	t.Cleanup(func() {
		defer signal.Stop(held)
		for {
			syscall.Kill(os.Getpid(), syscall.SIGTERM)
			select {
			case <-done:
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
	})
	waitFor(t, func() bool {
		_, err := os.Stat(dir)
		return os.IsNotExist(err)
	})
}

func TestMCPCommandLeavesOldExpansions(t *testing.T) {
	_, cache, _ := mediaEnv(t)
	dir := agedEntry(t, cache, "old-listen-"+mediaVersion, 8*24*time.Hour)
	if err := run([]string{"mcp"}, strings.NewReader("{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/list\"}\n"), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
}

func TestListenMakesAnExistingOwnDirPrivate(t *testing.T) {
	dir := filepath.Join(socketTestDir(t), "claude-codex-proxy")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	ln, err := listenSocket(filepath.Join(dir, "gateway.sock"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if info, _ := os.Stat(dir); info.Mode().Perm() != 0o700 {
		t.Fatal(info.Mode())
	}
}
