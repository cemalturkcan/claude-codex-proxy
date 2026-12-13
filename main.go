package main

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
)

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		log.Fatal(err)
	}
}

func run(args []string, in io.Reader, out io.Writer) error {
	if len(args) == 1 && args[0] == "mcp" {
		return serveMCP(in, out)
	}
	if len(args) > 0 {
		return errors.New("usage: claude-codex-proxy [mcp]")
	}
	upstream := &url.URL{Scheme: "https", Host: "api.anthropic.com"}
	handler := gateway(upstream, func(ctx context.Context, req Request) (Turn, error) {
		return translate(ctx, req, expandMedia)
	}, generate)
	return http.ListenAndServe("127.0.0.1:18463", handler)
}
