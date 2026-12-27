// Command browser is the main process of the Family Hub module "browser": the MCP server, the sessions and their
// queue, the sealed profiles and files, the Vault receivers, the tab. Each person's browser runs in a worker the hub
// starts on demand from this module's image. It reads the environment the hub's deployer gives every module
// (family-hub docs/CONTRACT.md, "Runtime").
package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata" // the image has no zoneinfo

	"github.com/devXpro/family-hub/pkg/contract"
	"go.yaml.in/yaml/v3"

	"github.com/devXpro/browser"
	"github.com/devXpro/browser/internal/hubapi"
	"github.com/devXpro/browser/internal/hubauth"
	"github.com/devXpro/browser/internal/hubreq"
	"github.com/devXpro/browser/internal/outbox"
	"github.com/devXpro/browser/internal/receiver"
	"github.com/devXpro/browser/internal/seal"
	"github.com/devXpro/browser/internal/server"
	"github.com/devXpro/browser/internal/session"
	"github.com/devXpro/browser/internal/store"
	"github.com/devXpro/browser/internal/tools"
	"github.com/devXpro/browser/internal/worker"
)

// version is the module's version: set at build time (-ldflags "-X main.version=…"), else version: of the embedded
// hub-module.yaml, the one place a release changes.
var version string

// moduleVersion is version, or the manifest's. It reads only version:, not contract.Parse: the contract package this
// module vendors predates workers, tunnel and requests, and would refuse the manifest.
func moduleVersion() string {
	if version != "" {
		return version
	}
	var m struct {
		Version string `yaml:"version"`
	}
	if err := yaml.Unmarshal(browser.Manifest, &m); err == nil && m.Version != "" {
		return m.Version
	}
	return "unknown"
}

const (
	listenAddr = ":8080"   // http.port in hub-module.yaml
	workerKind = "browser" // workers.browser in hub-module.yaml
)

func main() {
	version = moduleVersion()
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("browser stopped", "err", err)
		os.Exit(1)
	}
}

// filler lets the receivers fill into the sessions, which are made after them.
type filler struct{ m *session.Manager }

func (f *filler) Fill(ctx context.Context, p store.Person, req receiver.FillRequest) receiver.FillResult {
	return f.m.Fill(ctx, p, req)
}

func (f *filler) Precheck(ctx context.Context, p store.Person, req receiver.PrecheckRequest) receiver.PrecheckResult {
	return f.m.Precheck(ctx, p, req)
}

func run(log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	module, issuer := os.Getenv(contract.EnvModuleID), os.Getenv(contract.EnvIssuer)
	kek, err := seal.LoadKEK(os.Getenv(contract.EnvKEKFile))
	if err != nil {
		return err
	}
	keys, err := seal.NewKeys(kek, module)
	clear(kek)
	if err != nil {
		return err
	}
	dataDir := os.Getenv(contract.EnvDataDir)
	if dataDir == "" {
		return errors.New("no data directory: the manifest asks for storage.volume")
	}
	st, err := store.New(store.Config{Dir: dataDir, Keys: keys, Spooled: worker.Spooled})
	if err != nil {
		return err
	}
	v, err := contract.NewVerifierFromEnv()
	if err != nil {
		return err
	}
	hubAuth, err := hubauth.New(contract.VerifierConfig{JWKSFile: os.Getenv(contract.EnvJWKSFile), Issuer: issuer,
		ModuleID: module})
	if err != nil {
		return err
	}
	requests := hubreq.New(log)
	ob := outbox.New()
	fill := &filler{}
	vault := receiver.New(receiver.Config{Hub: issuer, Issuer: issuer, States: st, Leases: st, Filler: fill, Log: log})
	// Every paired person's receiver polls Vault from now on, browser or not (R7 M1).
	if people, err := st.Everyone(); err != nil {
		log.Warn("the people with a Vault pairing could not be listed: they come online with their next browser",
			"error", err.Error())
	} else {
		vault.Start(people)
	}
	self := tools.SelfHosts()
	sessions := session.New(session.Config{Hub: &hubapi.Client{D: requests, Kind: workerKind}, Store: st,
		Vault: vault, Outbox: ob, Log: log, Address: tools.LiveAddress(self)})
	fill.m = sessions
	go sessions.Run(ctx)
	svc := &tools.Service{Sessions: sessions, Vault: vault, Store: st, Issuer: issuer, Module: module,
		Version: version, Log: log, Self: self, HubReady: func() bool {
			polled := requests.LastPoll()
			return !polled.IsZero() && time.Since(polled) < 2*time.Minute
		}}
	// Bodies are read within 30 s by the doors' own guard (not on the WebSocket doors); idle links go (SR1 M4).
	// Requests run on doors' context: at the stop, what still holds a door open once the others closed (an MCP
	// event stream of the hub's gateway) is ended, so main exits within its grace.
	doors, endDoors := context.WithCancel(context.Background())
	defer endDoors()
	srv := &http.Server{Addr: listenAddr, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second,
		MaxHeaderBytes: 64 << 10, BaseContext: func(net.Listener) context.Context { return doors },
		Handler: server.New(server.Config{Verifier: v, HubAuth: hubAuth, Requests: requests, Sessions: sessions,
			Vault: vault, Store: st, Outbox: ob, Tools: svc, Log: log})}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("browser listening", "addr", listenAddr, "version", version)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	// SIGTERM gives 30 s. The Vault receivers stop calling vault at once (the next process may take over now), then
	// the running browsers' profiles are saved (the hub releases them too), then the doors close.
	vault.BeginShutdown()
	save, cancelSave := context.WithTimeout(context.Background(), 20*time.Second)
	sessions.Shutdown(save)
	cancelSave()
	requests.Close() // the hub's long poll answers now: the doors close within the grace
	shutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	err = srv.Shutdown(shutdown)
	cancel()
	if errors.Is(err, context.DeadlineExceeded) {
		endDoors() // streams that never end by themselves
		shutdown, cancel = context.WithTimeout(context.Background(), 3*time.Second)
		err = srv.Shutdown(shutdown)
		cancel()
	}
	vault.Close()
	sessions.Close()
	return err
}
