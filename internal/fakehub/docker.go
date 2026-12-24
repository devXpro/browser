package fakehub

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/devXpro/family-hub/pkg/contract"
)

// The stack, as the deployer runs a module (family-hub internal/deployer/runtime: profile.go, workers.go), on the
// local Docker through its CLI:
//   - main, brm-e2e-<run>-main: the module profile (read-only root, tmpfs /tmp, no capabilities, no new privileges,
//     private IPC, the manifest's limits), /run/hub and /run/secrets bind-mounted read-only, /data a tmpfs (as in
//     the hub's sandbox) or, with Config.Volume, a volume of the run (as the deployer's storage.volume, kept across
//     RestartMain); its port is published on the loopback for the fake hub, which lives on the host;
//   - the workers' network: internal (main, the workers and the fixture site, nothing else: no internet, no host),
//     or, for the real-site smoke, a plain bridge with internet egress (main and the workers);
//   - every worker, brm-e2e-<run>-<worker id>: the hub's worker box (see workerArgs).

// manifest is what the fake hub reads of hub-module.yaml.
type manifest struct {
	ID   string `yaml:"id"`
	HTTP struct {
		Port int `yaml:"port"`
	} `yaml:"http"`
	Limits  limits                `yaml:"limits"`
	Workers map[string]workerSpec `yaml:"workers"`
}

type limits struct {
	Memory string  `yaml:"memory"`
	CPUs   float64 `yaml:"cpus"`
	PIDs   int     `yaml:"pids"`
}

type workerSpec struct {
	Command []string `yaml:"command"`
	Max     int      `yaml:"max"`
	Limits  limits   `yaml:"limits"`
	Shm     string   `yaml:"shm"`
	Tmpfs   string   `yaml:"tmpfs"`
}

// WorkerKind is the worker kind of the module's manifest.
const WorkerKind = "browser"

func (m manifest) worker() workerSpec { return m.Workers[WorkerKind] }

func readManifest(path string) (manifest, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // G304: the module checkout's manifest, named by the test
	if err != nil {
		return manifest{}, err
	}
	var m manifest
	if err := yaml.Unmarshal(raw, &m); err != nil {
		return manifest{}, fmt.Errorf("fakehub: %s: %w", path, err)
	}
	w, ok := m.Workers[WorkerKind]
	switch {
	case m.ID != Module:
		return m, fmt.Errorf("fakehub: the manifest is of module %q, not %q", m.ID, Module)
	case m.HTTP.Port == 0:
		return m, errors.New("fakehub: the manifest has no http.port")
	case !ok || len(w.Command) == 0 || w.Max < 1:
		return m, fmt.Errorf("fakehub: the manifest has no usable workers.%s", WorkerKind)
	}
	return m, nil
}

// Defaults of a worker's box (pkg/contract/workers.go on the hub's browser branch).
const (
	defaultShm   = "64m"
	defaultTmpfs = "256m"
	workerTmp    = 64 << 20 // the worker's /tmp
	firstHost    = 128      // workers take .128-.254 of their /24
	lastHost     = 254
)

// docker runs the docker CLI. env adds to the CLI's environment (a value the container gets with "-e NAME" stays
// off the command line). The error carries the CLI's stderr, which never holds such a value.
func docker(ctx context.Context, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", args...) //nolint:gosec // G204: test tooling runs the docker CLI
	if env != nil {
		cmd.Env = append(os.Environ(), env...)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("docker %s: %w: %s", args[0], err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

func (h *Hub) name(part string) string { return "brm-e2e-" + h.run + "-" + part }

func (h *Hub) labels(role string) []string {
	return []string{"--label", "brm-e2e.run=" + h.run, "--label", "brm-e2e.role=" + role}
}

// MainName is main's container.
func (h *Hub) MainName() string { return h.name("main") }

// FixtureName is the fixture site's container.
func (h *Hub) FixtureName() string { return h.name("fixture") }

// network creates a network of the run with a /24 of its own and gives the /24's first three bytes.
func (h *Hub) network(ctx context.Context, part string, first byte, internal bool) (string, [3]byte, error) {
	name := h.name(part)
	var lastErr error
	for range 8 {
		b := []byte{0}
		_, _ = rand.Read(b)
		sub := [3]byte{10, first, b[0]}
		args := []string{"network", "create", "--driver", "bridge", "--subnet",
			fmt.Sprintf("%d.%d.%d.0/24", sub[0], sub[1], sub[2]), "--label", "brm-e2e.run=" + h.run}
		if internal {
			args = append(args, "--internal")
		}
		if _, err := docker(ctx, nil, append(args, name)...); err != nil {
			lastErr = err
			if strings.Contains(err.Error(), "overlap") {
				continue
			}
			return "", sub, err
		}
		return name, sub, nil
	}
	return "", [3]byte{}, lastErr
}

// up creates the networks, main and the fixture site, and waits for main's health check.
func (h *Hub) up(ctx context.Context) error {
	var err error
	if h.modNet, h.workerSubnet, err = h.network(ctx, "mod", 199, true); err != nil {
		return err
	}
	var pubSubnet [3]byte
	if h.pubNet, pubSubnet, err = h.network(ctx, "pub", 198, false); err != nil {
		return err
	}
	h.workerNet = h.modNet
	if h.cfg.Internet {
		h.workerNet, h.workerSubnet = h.pubNet, pubSubnet
	}
	if err := h.startMain(ctx); err != nil {
		return err
	}
	if h.cfg.FixtureBin != "" {
		if err := h.startFixture(ctx); err != nil {
			return err
		}
	}
	return h.waitHealthy(ctx, 60*time.Second)
}

// startMain creates main with both networks attached before it starts (its own addresses are read once at start),
// then starts it. Its port is published on a free loopback port chosen here, so that a restart keeps it.
func (h *Hub) startMain(ctx context.Context) error {
	l := h.man.Limits
	port, err := freePort()
	if err != nil {
		return err
	}
	data := "--tmpfs=/data:rw,noexec,nosuid,size=1g,mode=0700,uid=65532,gid=65532"
	if h.cfg.Volume {
		if data, err = h.dataVolume(ctx); err != nil {
			return err
		}
	}
	args := append([]string{"create", "--name", h.MainName()}, h.labels("main")...)
	args = append(args,
		"--network", h.pubNet, "--publish", "127.0.0.1:"+strconv.Itoa(port)+":"+strconv.Itoa(h.man.HTTP.Port),
		"--read-only", "--tmpfs", "/tmp:rw,noexec,nosuid,size=256m", data,
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges:true", "--ipc", "private",
		"--memory", l.Memory, "--memory-swap", l.Memory, "--cpus", strconv.FormatFloat(l.CPUs, 'f', -1, 64),
		"--pids-limit", strconv.Itoa(l.PIDs), "--restart", "no", "--no-healthcheck",
		"--log-driver", "json-file", "--log-opt", "max-size=10m", "--log-opt", "max-file=3",
		"--volume", filepath.Join(h.cfg.Dir, "hub")+":/run/hub:ro",
		"--volume", filepath.Join(h.cfg.Dir, "secrets")+":/run/secrets:ro",
		"--env", contract.EnvModuleID+"="+Module,
		"--env", contract.EnvIssuer+"="+h.issuer,
		"--env", contract.EnvJWKSFile+"=/run/hub/identity.jwks",
		"--env", contract.EnvSecretsDir+"=/run/secrets",
		"--env", contract.EnvKEKFile+"=/run/secrets/"+contract.SecretKEK,
		"--env", contract.EnvDataDir+"=/data",
		h.cfg.Image)
	if _, err := docker(ctx, nil, args...); err != nil {
		return err
	}
	if _, err := docker(ctx, nil, "network", "connect", h.modNet, h.MainName()); err != nil {
		return err
	}
	if _, err := docker(ctx, nil, "start", h.MainName()); err != nil {
		return err
	}
	h.module = "http://127.0.0.1:" + strconv.Itoa(port)
	return nil
}

// freePort is a free TCP port on the loopback, for main's published port.
func freePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// VolumeName is the volume of main's /data with Config.Volume.
func (h *Hub) VolumeName() string { return h.name("data") }

// dataVolume creates the run's volume for main's /data, owned by main's user (a helper container of the image sets
// it once, as the deployer prepares a module's volume), and gives its --mount flag.
func (h *Hub) dataVolume(ctx context.Context) (string, error) {
	if _, err := docker(ctx, nil, append(append([]string{"volume", "create"}, h.labels("data")...),
		h.VolumeName())...); err != nil {
		return "", err
	}
	if _, err := docker(ctx, nil, append(append([]string{"run", "--rm", "--name", h.name("chown")}, h.labels("chown")...),
		"--user", "0:0", "--network", "none", "--volume", h.VolumeName()+":/data", "--entrypoint", "/bin/sh",
		h.cfg.Image, "-c", "chown 65532:65532 /data && chmod 0700 /data")...); err != nil {
		return "", err
	}
	return "--mount=type=volume,src=" + h.VolumeName() + ",dst=/data", nil
}

// RestartMain stops main as the deployer stops a module for an update or a restart (SIGTERM, then SIGKILL after the
// 30 s grace), checks that it exited by itself within the grace, and starts the same container again, its /data
// kept (Config.Volume). It answers how long main took to exit.
func (h *Hub) RestartMain(ctx context.Context) (time.Duration, error) {
	if !h.cfg.Volume {
		return 0, errors.New("fakehub: RestartMain needs Config.Volume")
	}
	began := time.Now()
	if _, err := docker(ctx, nil, "stop", "--time", "30", h.MainName()); err != nil {
		return 0, err
	}
	took := time.Since(began)
	code, err := docker(ctx, nil, "inspect", "--format", "{{.State.ExitCode}}", h.MainName())
	if err != nil {
		return took, err
	}
	if _, err := docker(ctx, nil, "start", h.MainName()); err != nil {
		return took, err
	}
	if err := h.waitHealthy(ctx, 60*time.Second); err != nil {
		return took, err
	}
	// The hub polls the new process at once, as the real one does once the module is healthy again; the poll is
	// held open there, so it is in by the time the next step calls a tool.
	select {
	case h.repoll <- struct{}{}:
	default:
	}
	if err := sleep(ctx, time.Second); err != nil {
		return took, err
	}
	if code != "0" { // started again all the same: the steps after this one run on a main that is up
		return took, fmt.Errorf("fakehub: main exited with %s after SIGTERM (%.1fs), not cleanly within the grace",
			code, took.Seconds())
	}
	return took, nil
}

// startFixture runs the fixture site (cmd/fakehub fixture) in a container of the module image, on the workers'
// network as FixtureHost, under the same hardened profile.
func (h *Hub) startFixture(ctx context.Context) error {
	args := append([]string{"run", "--detach", "--name", h.FixtureName()}, h.labels("fixture")...)
	args = append(args, "--network", h.workerNet, "--network-alias", FixtureHost, "--network-alias", FixtureOtherHost,
		"--read-only", "--cap-drop", "ALL", "--security-opt", "no-new-privileges:true",
		"--user", "65532:65532", "--memory", "64m", "--pids-limit", "64", "--restart", "no",
		"--volume", h.cfg.FixtureBin+":/fixture/fakehub:ro", "--entrypoint", "/fixture/fakehub",
		h.cfg.Image, "fixture", "-addr", ":"+strconv.Itoa(FixturePort))
	_, err := docker(ctx, nil, args...)
	return err
}

// worker is a worker container the hub started.
type worker struct {
	ID, Account, Person, State string
	IP                         string
	StartedAt                  time.Time
	HoldUntil                  time.Time // workers.hold; zero: none
}

// container is a worker's container name.
func (h *Hub) container(id string) string { return h.name(id) }

// workerArgs are the docker run arguments of a worker: the hub's worker box (deployer runtime workers.go). The
// module profile with the worker's limits from the manifest; a read-only root; tmpfs /work (the manifest's size,
// owned by the image's user, noexec) and /tmp (64m, noexec); a private /dev/shm of the manifest's size; no
// capabilities, no new privileges, private IPC; no restart, no health check; the workers' network alone with a
// fixed address in .128-.254; the image's user; the empty entrypoint and the manifest's command; and only the five
// HUB_* variables of a worker (no /run/secrets, no KEK, no /data, no /run/hub). The token comes from the CLI's
// environment, never the command line.
func (h *Hub) workerArgs(w worker, accountHash string) ([]string, error) {
	spec := h.man.worker()
	shm, tmpfs := spec.Shm, spec.Tmpfs
	if shm == "" {
		shm = defaultShm
	}
	if tmpfs == "" {
		tmpfs = defaultTmpfs
	}
	shmBytes, err := contract.MemoryBytes(shm)
	if err != nil {
		return nil, err
	}
	tmpfsBytes, err := contract.MemoryBytes(tmpfs)
	if err != nil {
		return nil, err
	}
	l := spec.Limits
	args := append([]string{"run", "--detach", "--name", h.container(w.ID)}, h.labels("worker")...)
	args = append(args, "--label", "brm-e2e.worker-id="+w.ID, "--label", "brm-e2e.account="+accountHash,
		"--network", h.workerNet, "--ip", w.IP,
		"--read-only",
		"--tmpfs", "/tmp:rw,noexec,nosuid,nodev,size="+strconv.FormatInt(workerTmp, 10),
		"--tmpfs", "/work:rw,noexec,nosuid,nodev,size="+strconv.FormatInt(tmpfsBytes, 10)+",mode=0700,uid=65532,gid=65532",
		"--shm-size", strconv.FormatInt(shmBytes, 10),
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges:true", "--ipc", "private",
		"--memory", l.Memory, "--memory-swap", l.Memory, "--cpus", strconv.FormatFloat(l.CPUs, 'f', -1, 64),
		"--pids-limit", strconv.Itoa(l.PIDs), "--restart", "no", "--no-healthcheck", "--stop-timeout", "10",
		"--log-driver", "json-file", "--log-opt", "max-size=10m", "--log-opt", "max-file=3",
		"--env", "HUB_MODULE_ID="+Module, "--env", "HUB_WORKER_NAME="+WorkerKind, "--env", "HUB_WORKER_ID="+w.ID,
		"--env", "HUB_WORKER_TOKEN",
		"--env", "HUB_MODULE_URL=http://"+h.MainName()+":"+strconv.Itoa(h.man.HTTP.Port),
		"--entrypoint", "", h.cfg.Image)
	return append(args, spec.Command...), nil
}

// freeIP is the lowest of .128-.254 of the workers' /24 no worker holds. h.mu is held.
func (h *Hub) freeIP() (string, bool) {
	used := map[string]bool{}
	for _, w := range h.workers {
		used[w.IP] = true
	}
	for host := firstHost; host <= lastHost; host++ {
		ip := fmt.Sprintf("%d.%d.%d.%d", h.workerSubnet[0], h.workerSubnet[1], h.workerSubnet[2], host)
		if !used[ip] {
			return ip, true
		}
	}
	return "", false
}

// removeWorker stops a worker with the hub's delete grace (its release came before) and removes it.
func (h *Hub) removeWorker(ctx context.Context, id string) error {
	name := h.container(id)
	_, _ = docker(ctx, nil, "stop", "--time", "5", name)
	if _, err := docker(ctx, nil, "rm", "--force", "--volumes", name); err != nil &&
		!strings.Contains(err.Error(), "No such container") {
		return err
	}
	return nil
}

// Containers lists the run's containers of a role ("worker", "main", "fixture"; "" all), running or not.
func (h *Hub) Containers(ctx context.Context, role string) ([]string, error) {
	args := []string{"ps", "--all", "--format", "{{.Names}}", "--filter", "label=brm-e2e.run=" + h.run}
	if role != "" {
		args = append(args, "--filter", "label=brm-e2e.role="+role)
	}
	out, err := docker(ctx, nil, args...)
	if err != nil || out == "" {
		return nil, err
	}
	return strings.Split(out, "\n"), nil
}

// Exec runs a command in a running container of the run as its own user and gives its output.
func (h *Hub) Exec(ctx context.Context, container string, cmd ...string) (string, error) {
	return docker(ctx, nil, append([]string{"exec", container}, cmd...)...)
}

// Logs is the tail of a container's log.
func (h *Hub) Logs(ctx context.Context, container string, lines int) string {
	cmd := exec.CommandContext(ctx, "docker", "logs", "--tail", strconv.Itoa(lines), container) //nolint:gosec // G204: test tooling
	out, _ := cmd.CombinedOutput()
	return string(out)
}

// WorkerContainer is the container of a worker id.
func (h *Hub) WorkerContainer(id string) string { return h.container(id) }

// down removes every container and network of the run.
func (h *Hub) down() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var errs []error
	if names, err := h.Containers(ctx, ""); err != nil {
		errs = append(errs, err)
	} else if len(names) > 0 {
		if _, err := docker(ctx, nil, append([]string{"rm", "--force", "--volumes"}, names...)...); err != nil {
			errs = append(errs, err)
		}
	}
	for _, n := range []string{h.modNet, h.pubNet} {
		if n == "" {
			continue
		}
		if _, err := docker(ctx, nil, "network", "rm", n); err != nil {
			errs = append(errs, err)
		}
	}
	if h.cfg.Volume {
		if out, err := docker(ctx, nil, "volume", "ls", "--quiet", "--filter", "name="+h.VolumeName()); err == nil &&
			out != "" {
			if _, err := docker(ctx, nil, "volume", "rm", "--force", h.VolumeName()); err != nil {
				errs = append(errs, err)
			}
		} else if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
