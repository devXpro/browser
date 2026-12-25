package contract

import "time"

// Workers (docs/CONTRACT.md, "Workers"): a module that declares Manifest.Workers asks the hub for throw-away worker
// containers, one per person, started on demand from the module's own image. A worker gets no module secrets, no
// key-encryption key, no /data and no database network: it reaches only the module's main process (EnvModuleURL),
// DNS and the internet. The module asks over its requests channel (OpWorkersCreate, OpWorkersList, OpWorkersDelete,
// OpWorkersHold), and the hub tells it with POST /hub/v1/workers/{id}/release (ScopeWorkers) when someone else needs a
// worker gone.
//
// This file holds the wire types and names only; validate_workers.go checks a manifest's workers.

// Worker is one kind of worker of the manifest (Manifest.Workers, by its name).
type Worker struct {
	// Command is the whole argv, run from the module's image with its entrypoint cleared, as a process's is.
	Command []string `yaml:"command" json:"command"`
	// Max is the ceiling of workers of this kind running on the server at once, 1 to WorkerMaxPerKind. The superadmin
	// sets the server's limit at or below it (WorkerDefaultLimit until then).
	Max int `yaml:"max" json:"max"`
	// Limits are each worker's resources: memory at most 4g (default 512m), cpus 0 to 2 (0 = 1), pids 0 to 2048
	// (0 = 256).
	Limits Limits `yaml:"limits,omitempty" json:"limits,omitzero"`
	// Shm is the size of /dev/shm, 64m to 2g; 64m when empty.
	Shm string `yaml:"shm,omitempty" json:"shm,omitempty"`
	// Tmpfs is the size of the writable WorkerDir, 64m to 8g; 256m when empty.
	Tmpfs string `yaml:"tmpfs,omitempty" json:"tmpfs,omitempty"`
}

// Bounds and defaults of the workers of a manifest.
const (
	WorkerMaxKinds          = 4  // kinds of workers per module
	WorkerMaxPerKind        = 16 // the highest Worker.Max
	WorkerDefaultLimit      = 2  // the server's limit of a kind until the superadmin sets one: min(Max, 2)
	WorkerMaxMemoryBytes    = 4 << 30
	WorkerMaxCPUs           = 2.0
	WorkerMaxPIDs           = 2048
	WorkerMinShmBytes       = 64 << 20
	WorkerMaxShmBytes       = 2 << 30
	WorkerDefaultShmBytes   = 64 << 20
	WorkerMinTmpfsBytes     = 64 << 20
	WorkerMaxTmpfsBytes     = 8 << 30
	WorkerDefaultTmpfsBytes = 256 << 20
	WorkerTmpBytes          = 64 << 20 // the worker's /tmp
)

// WorkerDir is the worker's writable directory: a tmpfs of Worker.Tmpfs, owned by the image's user. With /tmp and
// /dev/shm it is all a worker may write; everything in it is gone with the worker.
const WorkerDir = "/work"

// Environment variables the deployer sets for a worker, besides EnvModuleID. A worker gets none of a module's other
// variables: no HUB_ISSUER, HUB_JWKS_FILE, HUB_SECRETS_DIR, HUB_DATA_DIR, HUB_DB_URL_FILE or HUB_KEK_FILE.
//
//nolint:gosec // G101: these are variable names, not credentials
const (
	EnvWorkerName = "HUB_WORKER_NAME" // the worker's kind, a key of Manifest.Workers
	EnvWorkerID   = "HUB_WORKER_ID"   // w-<16 hex>, as workers.create answered
	// EnvWorkerToken is the token the worker shows the module's main process: 32 random bytes in base64url, the one
	// value workers.create answered with. The hub keeps only its hash.
	EnvWorkerToken = "HUB_WORKER_TOKEN"
	EnvModuleURL   = "HUB_MODULE_URL" // http://fh-mod-<id>:<http.port>: the module's main process, all a worker reaches
)

// ScopeWorkers is the scope of POST /hub/v1/workers/{id}/release: clt hub, acc and sub the worker's account and
// person, no name or role.
const ScopeWorkers = "workers"

// PathWorkerRelease is POST /hub/v1/workers/{id}/release, which a module with workers serves: the hub needs the
// worker gone (the superadmin stopped it, the module is being updated, rolled back, stopped or removed, or the person
// lost the module). The module answers 202 at once, also for a worker it does not know, saves what it must and
// deletes the worker (OpWorkersDelete); the hub removes the worker anyway WorkerReleaseGraceSeconds after it sent the
// release. As a pattern of net/http's ServeMux: mux.Handle("POST "+contract.PathWorkerRelease, ...), then
// r.PathValue("id"). WorkerReleasePath gives the path of one worker.
const PathWorkerRelease = "/hub/v1/workers/{id}/release"

// WorkerReleasePath is PathWorkerRelease for worker id (an id the hub made, so it needs no escaping).
func WorkerReleasePath(id string) string { return "/hub/v1/workers/" + id + "/release" }

// WorkerReleaseGraceSeconds is how long after a release the hub removes the worker whether the module deleted it
// or not.
const WorkerReleaseGraceSeconds = 30

// WorkerRelease is the body of POST /hub/v1/workers/{id}/release.
type WorkerRelease struct {
	Reason string `json:"reason"` // ReleaseAdmin, ReleaseModule, ReleaseAccess or ReleaseRoute
}

// Reasons of a release.
const (
	ReleaseAdmin  = "admin"  // the superadmin stopped the worker
	ReleaseModule = "module" // the module is being updated, rolled back, stopped or removed
	ReleaseAccess = "access" // the person may no longer use the module (it was switched off, or they were left out)
	// ReleaseRoute: the worker's way out would change (its tunnel's profile is removed or replaced, the family no
	// longer puts the module through its tunnel, or the tunnel, kill switch or LAN of its route is another now). Its
	// traffic keeps its way until it goes; a new worker takes the new one.
	ReleaseRoute = "route"
)

// Ops of a module's requests channel for its workers. Each mirrors one call of the workers API: workers.create is
// POST /hub/v1/workers, workers.list GET /hub/v1/workers, workers.delete DELETE /hub/v1/workers/{id}; a result
// carries that call's status, its error code (WorkerErr*) and its JSON body.
const (
	OpWorkersCreate = "workers.create" // args WorkerCreate; 201 WorkerCreated, 429 busy WorkerBusy, 403, 400, 503
	OpWorkersList   = "workers.list"   // no args; 200 WorkerList
	OpWorkersDelete = "workers.delete" // args WorkerDelete; 204, also for a worker that is gone (idempotent)
	// OpWorkersHold tells the hub a worker's hold (args WorkerHold): the time until which the module keeps it, which the
	// superadmin's list shows. 204, also for a worker that is gone or another module's (nothing changes); 400 invalid.
	// The hold is the module's: the hub only shows it, and the superadmin can stop a held worker.
	OpWorkersHold = "workers.hold"
)

// WorkerMaxHoldSeconds is how far ahead a hold may reach (WorkerHold.Until), from the moment the hub takes it, with
// WorkerHoldSkewSeconds more for the clocks.
const (
	WorkerMaxHoldSeconds  = 3600
	WorkerHoldSkewSeconds = 60
)

// WorkerHold is the args of OpWorkersHold: Until, at most WorkerMaxHoldSeconds ahead, or null (or a time not ahead)
// for none.
type WorkerHold struct {
	ID    string     `json:"id"`
	Until *time.Time `json:"until"`
}

// WorkerCreate is the args of OpWorkersCreate: a worker of a kind for one person of one family. The person must be
// of that family, the family must have the module on and the person may use it, or the answer is 403 no_access.
type WorkerCreate struct {
	Worker  string `json:"worker"`  // a key of Manifest.Workers, else 400 unknown_worker
	Account string `json:"account"` // the family's account id, as the identity's acc carried it
	Person  string `json:"person"`  // the person's id, as the identity's sub carried it
}

// WorkerCreated is the result of OpWorkersCreate (201): the worker's container has started. Readiness is the
// module's business: the worker dials EnvModuleURL.
type WorkerCreated struct {
	ID        string    `json:"id"`    // w-<16 hex>
	Token     string    `json:"token"` // base64url of 32 random bytes; the worker has it as EnvWorkerToken
	StartedAt time.Time `json:"started_at"`
}

// WorkerBusy is the result of OpWorkersCreate answered 429 busy: Running workers of that kind run, at the server's
// Limit. The module keeps its own queue.
type WorkerBusy struct {
	Running int `json:"running"`
	Limit   int `json:"limit"`
}

// WorkerUnavailable is the result of an answer 503 unavailable: the module is not running or is being updated, the
// deployer is down or refused, and so on.
type WorkerUnavailable struct {
	Reason string `json:"reason"`
}

// WorkerDelete is the args of OpWorkersDelete.
type WorkerDelete struct {
	ID string `json:"id"`
}

// WorkerList is the result of OpWorkersList (200): the module's workers that run or are on their way.
type WorkerList struct {
	// Limit is the server's limit of the module's workers: of its one kind, or the sum over its kinds.
	Limit int `json:"limit"`
	// Limits is the limit of each kind.
	Limits  map[string]int `json:"limits,omitempty"`
	Workers []WorkerInfo   `json:"workers"`
}

// WorkerInfo is one worker of WorkerList.
type WorkerInfo struct {
	ID        string    `json:"id"`
	Worker    string    `json:"worker"`
	Account   string    `json:"account"`
	Person    string    `json:"person"`
	StartedAt time.Time `json:"started_at"`
	State     string    `json:"state"` // WorkerStarting, WorkerRunning or WorkerStopping
}

// States of a worker.
const (
	WorkerStarting = "starting" // the hub is starting it
	WorkerRunning  = "running"
	WorkerStopping = "stopping" // released: the hub removes it at the latest WorkerReleaseGraceSeconds after
)

// Error codes of the workers ops.
const (
	WorkerErrInvalid       = "invalid"        // 400: the args are not the op's
	WorkerErrUnknownWorker = "unknown_worker" // 400: the manifest has no worker of that name
	WorkerErrNoAccess      = "no_access"      // 403
	WorkerErrBusy          = "busy"           // 429
	WorkerErrUnavailable   = "unavailable"    // 503
)
