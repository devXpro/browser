// Command fakehub is test tooling of the browser module and never ships (the module's image builds cmd/browser
// only). It plays the Family Hub for the module's image on the local Docker (package internal/fakehub):
//
//	fakehub run -image brm-browser:camoufox [-internet] [-fixture-bin <linux build of fakehub>]
//	    brings up main (and the fixture site), plays the hub until interrupted, then removes everything; an MCP
//	    client of a test person uses <gateway>/as/<account>/<person>/mcp
//	fakehub fixture -addr :8000
//	    serves the end-to-end tests' fixture site (it runs inside the test network)
//
// The scripted scenario and the real-site smoke are Go tests: go test -tags e2e ./test/e2e (see README).
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/devXpro/browser/internal/fakehub"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: fakehub run|fixture [flags]")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "run":
		err = run(os.Args[2:])
	case "fixture":
		err = fixture(os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "fakehub:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	image := fs.String("image", "", "the module image")
	repo := fs.String("repo", ".", "the module's checkout (its hub-module.yaml)")
	dir := fs.String("dir", "", "a scratch directory for the JWKS and the KEK (default: a new temporary one)")
	internet := fs.Bool("internet", false, "workers get internet egress (else an internal network with the fixture site)")
	fixtureBin := fs.String("fixture-bin", "", "a linux build of fakehub to serve the fixture site")
	limit := fs.Int("limit", 0, "the server's worker limit (0: min(max, 2))")
	_ = fs.Parse(args)
	if *dir == "" {
		d, err := os.MkdirTemp("", "brm-e2e-")
		if err != nil {
			return err
		}
		defer func() { _ = os.RemoveAll(d) }()
		*dir = d
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	h, err := fakehub.Start(ctx, fakehub.Config{Image: *image, Repo: *repo, Dir: *dir, Internet: *internet,
		FixtureBin: *fixtureBin, Limit: *limit, Log: log})
	if err != nil {
		if h != nil {
			_ = h.Close()
		}
		return err
	}
	fmt.Printf("gateway %s\nmcp of a test person: %s/as/<account>/<person>/mcp\nmain %s\n", h.Issuer(), h.Issuer(),
		h.ModuleURL())
	<-ctx.Done()
	return h.Close()
}

func fixture(args []string) error {
	fs := flag.NewFlagSet("fixture", flag.ExitOnError)
	addr := fs.String("addr", ":8000", "listen address")
	_ = fs.Parse(args)
	srv := &http.Server{Addr: *addr, Handler: fakehub.FixtureHandler(), ReadHeaderTimeout: 10 * time.Second}
	return srv.ListenAndServe()
}
