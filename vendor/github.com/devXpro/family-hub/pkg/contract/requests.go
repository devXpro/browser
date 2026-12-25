package contract

import (
	"encoding/json"
	"regexp"
)

// Module requests (docs/CONTRACT.md, "Module requests"): a module that declares Manifest.Requests asks the hub for an
// operation (a live session, a worker) without ever calling the hub. Every connection is still the hub's: it keeps a
// long poll open to GET /hub/v1/requests, the module answers it with what it wants, and the hub posts each result
// back with POST /hub/v1/requests/{id}/result. Package requests (pkg/contract/requests) serves both endpoints for a
// Go module and gives it Do.
//
// This file holds the wire types and names only.

// ScopeRequests is the scope of GET /hub/v1/requests and POST /hub/v1/requests/{id}/result. Like ScopeOutbox these
// calls are about the module as a whole: their identity has clt hub and no acc, sub, name, role or app.
const ScopeRequests = "requests"

// Paths a module with Manifest.Requests serves. PathRequestResult is a pattern of net/http's ServeMux: mux.Handle(
// "POST "+contract.PathRequestResult, ...), then r.PathValue("id"); RequestResultPath gives the path of one request.
const (
	PathRequests      = "/hub/v1/requests"
	PathRequestResult = "/hub/v1/requests/{id}/result"
)

// RequestResultPath is PathRequestResult for request id (an id of the RequestIDPattern form, so it needs no escaping).
func RequestResultPath(id string) string { return "/hub/v1/requests/" + id + "/result" }

// Limits of the request channel.
const (
	// RequestsMaxWait is the longest wait, in seconds, of GET /hub/v1/requests?wait_s=: the module holds the request
	// open that long when it has nothing to ask, then answers an empty list. The hub asks with this wait.
	RequestsMaxWait = 25
	// RequestsMaxBatch is the most requests in one answer; the hub takes the first ones and the module hands the rest
	// out again.
	RequestsMaxBatch = 16
	// RequestMaxArgs is the most bytes of one request's args.
	RequestMaxArgs = 64 << 10
	// RequestsMaxInFlight is the most requests of one module the hub works on at once.
	RequestsMaxInFlight = 32
	// RequestsPerSecond is the most requests of one module the hub takes a second (a bucket of as many); past it a
	// request is answered 429 rate_limited.
	RequestsPerSecond = 20
	// RequestTimeoutSeconds is how long a module waits for a result before it fails the call itself with
	// RequestUnavailable.
	RequestTimeoutSeconds = 60
	// RequestRememberSeconds is how long the hub remembers a request id: the same id again within that time gets the
	// stored result (or nothing while the first one is still being worked on), never a second run.
	RequestRememberSeconds = 600
	// RequestResultRetries is how many times the hub posts a result again after a failed post, with backoff, before
	// it drops it (the module's own timeout then fails the call).
	RequestResultRetries = 3
	// RequestResendSeconds is how long a module waits for a result before it hands the request out again (a poll
	// answer the hub never read), and how often, at most, the hub posts a remembered result again for a repeated id.
	RequestResendSeconds = 15
)

// RequestIDPattern is the form of a request id: "r-" and 16 lowercase hex digits, made by the module (random), unique
// per module.
var RequestIDPattern = regexp.MustCompile(`^r-[0-9a-f]{16}$`)

// Request is one request of a module.
type Request struct {
	ID string `json:"id"`
	// Op names the operation, e.g. OpLiveCreate; an op the hub does not know is answered 400 RequestUnknownOp.
	Op string `json:"op"`
	// Args are the op's arguments, a JSON object of at most RequestMaxArgs bytes (absent: none).
	Args json.RawMessage `json:"args,omitempty"`
}

// Requests is the answer of GET /hub/v1/requests: at most RequestsMaxBatch requests, oldest first, or an empty list
// when the wait ended with nothing to ask.
type Requests struct {
	Requests []Request `json:"requests"`
}

// RequestResult is the body of POST /hub/v1/requests/{id}/result: the HTTP status, error code and body the op's own
// definition gives (e.g. 201 and a LiveCreated for OpLiveCreate), the error code apart from the rest of the body.
// The module answers 2xx, also for an id it no longer knows (one it gave up on).
type RequestResult struct {
	Status int             `json:"status"`
	Error  string          `json:"error,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

// OK reports whether the result is a 2xx.
func (r RequestResult) OK() bool { return r.Status >= 200 && r.Status <= 299 }

// Errors the channel itself answers with (RequestResult.Error), besides the ones of each op.
const (
	RequestUnknownOp   = "unknown_op"   // 400: the hub has no such op
	RequestInvalid     = "invalid"      // 400: args that are not a JSON object, or longer than RequestMaxArgs
	RequestRateLimited = "rate_limited" // 429: past RequestsPerSecond or RequestsMaxInFlight
	RequestUnavailable = "unavailable"  // 503: the hub could not do it now; also a module's own timeout
	RequestInternal    = "internal"     // 500: the hub failed
)
