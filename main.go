package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		log.Fatal(err)
	}
}

func run(args []string, in io.Reader, out io.Writer) error {
	switch {
	case len(args) == 1 && args[0] == "mcp":
		return serveMCP(in, out)
	case len(args) == 1 && args[0] == "--version":
		_, err := fmt.Fprintln(out, version)
		return err
	case len(args) > 0:
		return errors.New("usage: claude-codex-proxy [mcp | --version]")
	}
	return serve()
}

func serve() error {
	path, own, err := socketPath()
	if err != nil {
		return err
	}
	listener, err := listenSocket(path, own)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	cleanMediaCache(time.Now())
	auth := DefaultAuthStore(ctx)
	gateway := NewGateway(ctx, auth, NewBackend(ctx, auth, gatewayHTTPClient(), backendBaseURL()), expandMedia)
	server := &http.Server{Handler: gateway, BaseContext: func(net.Listener) context.Context { return ctx }, ReadHeaderTimeout: 30 * time.Second}
	go func() {
		<-ctx.Done()
		server.Close()
	}()
	if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func socketPath() (string, bool, error) {
	if path := os.Getenv("ASTRA_GATEWAY_SOCKET"); path != "" {
		return path, false, nil
	}
	runtime := os.Getenv("XDG_RUNTIME_DIR")
	if runtime == "" {
		return "", false, errors.New("XDG_RUNTIME_DIR is not set")
	}
	return filepath.Join(runtime, "claude-codex-proxy", "gateway.sock"), true, nil
}

func listenSocket(path string, own bool) (net.Listener, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if own {
		if err := os.Chmod(dir, 0o700); err != nil {
			return nil, err
		}
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("%s exists and is not a socket", path)
		}
		if stat, ok := info.Sys().(*syscall.Stat_t); !ok || stat.Uid != uint32(os.Getuid()) {
			return nil, fmt.Errorf("%s belongs to another user", path)
		}
		conn, err := net.DialTimeout("unix", path, time.Second)
		if err == nil {
			conn.Close()
			return nil, fmt.Errorf("another gateway is listening on %s", path)
		}
		if !errors.Is(err, syscall.ECONNREFUSED) && !errors.Is(err, syscall.ENOENT) {
			return nil, fmt.Errorf("%s cannot be checked: %w", path, err)
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	mask := syscall.Umask(0o177)
	listener, err := net.Listen("unix", path)
	syscall.Umask(mask)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		listener.Close()
		return nil, err
	}
	return listener, nil
}
