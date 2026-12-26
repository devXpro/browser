// Package contract is the public contract between the family hub and its modules (docs/CONTRACT.md).
//
// This file is frozen: it holds the wire types and names. Parsing, validation and the
// identity verifier live in the other files of this package.
package contract

// Version is the contract version a manifest declares in "contract".
const Version = 1

// ManifestFile is the manifest's file name at the module's path in its repo.
const ManifestFile = "hub-module.yaml"

// IdentityHeader carries the hub-signed identity JWT on every request the hub sends to a module.
const IdentityHeader = "X-Hub-Identity"

// PublicHeader carries the hub-signed token of a request to the public sub-path of a module's app API
// (<http.api>/public/...): no person, no account, only proof that the request came through the hub.
const PublicHeader = "X-Hub-Public"

// Scopes of a hub-signed request (claim "scp").
const (
	ScopeMCP    = "mcp"    // MCP traffic from an assistant
	ScopeStatus = "status" // GET /hub/v1/status
	ScopeSetup  = "setup"  // GET and PUT /hub/v1/setup
	ScopeDelete = "delete" // DELETE /hub/v1/account and DELETE /hub/v1/person/{person}
	ScopeApp    = "app"    // <http.api>/...: a native app with an OAuth token of the person
	ScopePublic = "public" // <http.api>/public/...: X-Hub-Public only, never in X-Hub-Identity
	// ScopeUsage is GET /hub/v1/usage of a module with Manifest.Usage (usage.go). Like ScopeOutbox it is about the
	// module as a whole: its identity has clt hub and no acc, sub, name, role or app.
	ScopeUsage = "usage"
)

// Clients a hub-signed request can come from (claim "clt").
const (
	ClientChatGPT = "chatgpt"
	ClientClaude  = "claude"
	ClientHub     = "hub" // the hub itself: status, setup and delete calls, and the public sub-path
	ClientApp     = "app" // a native app (claim "app" names it), at the app API
)

// The scope and the client of the REST calls that legacy_rest used to open; the hub no longer sends them.
const (
	// ScopeREST was the "scp" of such a call.
	//
	// Deprecated: ignored by the hub; kept so that old manifests parse.
	ScopeREST = "rest"
	// ClientSite was the "clt" of such a call.
	//
	// Deprecated: ignored by the hub; kept so that old manifests parse.
	ClientSite = "site"
)

// Paths every module serves besides its health and MCP paths.
const (
	PathStatus  = "/hub/v1/status"
	PathSetup   = "/hub/v1/setup"
	PathAccount = "/hub/v1/account"
	PathUsage   = "/hub/v1/usage" // a module with Manifest.Usage: contract.Usage
)

// PathPerson is DELETE /hub/v1/person/{person}, which a module with person_delete serves: the hub erases one person
// of an account who was removed or deactivated. As a pattern of net/http's ServeMux: mux.Handle("DELETE
// "+contract.PathPerson, ...), then r.PathValue("person"). PersonPath gives the path of one person.
const PathPerson = "/hub/v1/person/{person}"

// PersonPath is PathPerson for person p (an id the hub made, so it needs no escaping).
func PersonPath(p string) string { return "/hub/v1/person/" + p }

// Environment variables the deployer sets for a module. They name files and directories, never hold secrets.
//
//nolint:gosec // G101: these are variable names, not credentials
const (
	EnvModuleID   = "HUB_MODULE_ID"
	EnvIssuer     = "HUB_ISSUER"
	EnvJWKSFile   = "HUB_JWKS_FILE"   // /run/hub/identity.jwks
	EnvSecretsDir = "HUB_SECRETS_DIR" // /run/secrets: one file per manifest secret
	EnvDataDir    = "HUB_DATA_DIR"    // /data, when storage.volume is true
	EnvDBURLFile  = "HUB_DB_URL_FILE" // /run/secrets/HUB_DB_URL, when storage.database is set
	EnvKEKFile    = "HUB_KEK_FILE"    // /run/secrets/HUB_KEK: 32 random bytes, base64, for per-account envelope encryption
)

// Limits of the identity token and of request bodies.
const (
	IdentityTTLSeconds  = 60      // exp - iat at most
	IdentitySkewSeconds = 5       // allowed clock skew on iat and exp
	ReplayWindowSeconds = 120     // a jti must not repeat within this window
	MaxBodyBytes        = 1 << 20 // the hub refuses bigger request bodies with 413
	MaxPublicBodyBytes  = 8 << 10 // the same for the public sub-path of the app API
)

// Access values of a tool.
const (
	AccessRead  = "read"
	AccessWrite = "write"
)

// Database kinds the deployer can run for a module.
const (
	DatabaseMongo    = "mongo"
	DatabasePostgres = "postgres"
)

// Types of a setup field.
const (
	FieldText   = "text"
	FieldSecret = "secret"
	// FieldSealed is encrypted in the person's browser to a public key the module publishes (SetupState.Key), so the
	// hub, the tunnel and every log only ever carry ciphertext. Package sealed has the format and a Go helper.
	FieldSealed = "sealed"
	// FieldDatetime is a date and time the apps pick with a date-time picker in the person's time zone, sent as RFC
	// 3339 with the UTC offset, seconds optional (ParseDatetime). Only a form field may have it, never a setup field.
	FieldDatetime = "datetime"
	// The next four are for form fields only, like FieldDatetime (docs/CONTRACT.md, "New field types"). FieldTextarea
	// is a multi-line text, at most FormMaxTextarea characters. FieldEmoji is one emoji (ValidEmoji). FieldChoice is
	// one of the field's options, sent as its id. FieldPeople is any number of them, sent as the ids joined by ",".
	FieldTextarea = "textarea"
	FieldEmoji    = "emoji"
	FieldChoice   = "choice"
	FieldPeople   = "people"
)

// Scopes of a module's setup (Manifest.SetupScope).
const (
	SetupScopeAccount = "account" // one setup per account, set by its owner; the default, also when empty
	SetupScopePerson  = "person"  // one setup per person of the account, each set by that person only
)

// Manifest is the content of hub-module.yaml.
type Manifest struct {
	Contract    int                `yaml:"contract" json:"contract"`
	ID          string             `yaml:"id" json:"id"`
	Name        string             `yaml:"name" json:"name"`
	Description string             `yaml:"description" json:"description"`
	Version     string             `yaml:"version" json:"version"`
	HTTP        HTTP               `yaml:"http" json:"http"`
	Tools       []Tool             `yaml:"tools" json:"tools"`
	Processes   map[string]Process `yaml:"processes,omitempty" json:"processes,omitempty"`
	Storage     Storage            `yaml:"storage" json:"storage"`
	Egress      []string           `yaml:"egress,omitempty" json:"egress,omitempty"`
	Setup       []SetupField       `yaml:"setup,omitempty" json:"setup,omitempty"`
	// SetupScope is SetupScopeAccount (the default, also when empty) or SetupScopePerson. A person-scoped setup needs
	// PersonDelete: a person who leaves must be wiped.
	SetupScope string `yaml:"setup_scope,omitempty" json:"setup_scope,omitempty"`
	// SetupSteps splits the setup form into steps; the module says which one to show (SetupState.Step). When it is
	// declared, every setup field names one of its steps.
	SetupSteps []SetupStep `yaml:"setup_steps,omitempty" json:"setup_steps,omitempty"`
	// SetupErrors are the texts the hub shows for the module's setup error codes (SetupState.Error): code -> language
	// code ("ru", "en") -> text. A code without a text gets the hub's generic one.
	SetupErrors map[string]map[string]string `yaml:"setup_errors,omitempty" json:"setup_errors,omitempty"`
	Secrets     []string                     `yaml:"secrets,omitempty" json:"secrets,omitempty"`
	Limits      Limits                       `yaml:"limits,omitempty" json:"limits,omitzero"`
	// Tunnel is the module's default for when an admin of the hub routes it through a WireGuard tunnel
	// (docs/CONTRACT.md, "Tunnel"); nil declares nothing.
	Tunnel *Tunnel `yaml:"tunnel,omitempty" json:"tunnel,omitempty"`
	// LegacyREST used to open /api/v1/* of the module to a REST client.
	//
	// Deprecated: ignored by the hub; kept so that old manifests parse. Nothing is served for it.
	// Parse still accepts the field.
	LegacyREST bool `yaml:"legacy_rest,omitempty" json:"legacy_rest,omitempty"`
	// PersonDelete declares DELETE /hub/v1/person/{person} (PathPerson): the hub calls it when a person is removed or
	// deactivated, and conformance checks it. A module without it keeps a removed person's data until the account goes.
	PersonDelete bool `yaml:"person_delete,omitempty" json:"person_delete,omitempty"`
	// Notify lists what the module may send to people's devices, NotifyAlert and/or NotifyCall (notify.go): the module
	// serves the outbox, and the people get a switch per kind. Empty: the module sends nothing.
	Notify []string `yaml:"notify,omitempty" json:"notify,omitempty"`
	// Requests lets the module ask the hub for operations, such as a live session (live.go), over the request channel
	// (requests.go): the hub keeps a long poll open to GET /hub/v1/requests and posts each result back. Without it the
	// hub never polls the module.
	Requests bool `yaml:"requests,omitempty" json:"requests,omitempty"`
	// Usage declares GET /hub/v1/usage (PathUsage, scope ScopeUsage): the bytes the module keeps for each account and
	// the bytes that belong to no one (usage.go), for the superadmin's «Ресурсы» page. The hub asks at most every 10
	// minutes; without it the hub never asks, and the module is "not reporting" there. Needs storage.
	Usage bool `yaml:"usage,omitempty" json:"usage,omitempty"`
	// Tab gives the module a tab of its own in the hub's apps (tab.go): the module serves GET /hub/v1/tab.
	Tab *Tab `yaml:"tab,omitempty" json:"tab,omitempty"`
	// Forms are the module's own forms (form.go), form id -> form: an action of its tab names one (TabAction.Form) and
	// the hub's apps draw it natively; the module serves GET and POST /hub/v1/forms/{form}. Needs Tab.
	Forms map[string]Form `yaml:"forms,omitempty" json:"forms,omitempty"`
	// Exports say how bundles of the module's forms map to a credential an app outside the hub can take, export id ->
	// export: a tab action names one (TabAction.Export) and the iPhone app moves those credentials to another app on
	// the phone. Needs Tab and Forms; a hub that predates exports refuses the manifest.
	Exports map[string]Export `yaml:"exports,omitempty" json:"exports,omitempty"`
	// Workers are the module's on-demand worker containers (workers.go), kind -> worker: the module asks the hub for
	// one per person, and each runs the module's image without its secrets, /data or database.
	Workers map[string]Worker `yaml:"workers,omitempty" json:"workers,omitempty"`
	// Icon is the module's optional icon.png (IconFile, next to hub-module.yaml), never a field of the YAML: the
	// deployer reads the file, keeps it only when ValidateIcon passes, and the manifest carries the bytes to the hub.
	Icon []byte `yaml:"-" json:"icon,omitempty"`
}

// HTTP is where the module's main process listens.
type HTTP struct {
	Port   int    `yaml:"port" json:"port"`
	Health string `yaml:"health" json:"health"` // e.g. "/healthz": GET, no identity, 200 once ready
	MCP    string `yaml:"mcp" json:"mcp"`       // e.g. "/mcp": MCP Streamable HTTP
	// API is optional, e.g. "/api": the app API, reached at https://<hub>/api/<id>/... by native apps (scope app)
	// and, below <API>/public/, by anyone through the hub (X-Hub-Public).
	API string `yaml:"api,omitempty" json:"api,omitempty"`
}

// Tool is one MCP tool as the consent screen shows it. It must match the module's tools/list.
type Tool struct {
	Name        string `yaml:"name" json:"name"`
	Title       string `yaml:"title" json:"title"`
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
	Access      string `yaml:"access" json:"access"` // AccessRead or AccessWrite
}

// Process is an extra process run from the module's image, e.g. a background worker. It has no port.
type Process struct {
	Command []string `yaml:"command" json:"command"`
}

// Storage is what the deployer provides for the module's data.
type Storage struct {
	Volume   bool   `yaml:"volume" json:"volume"`                         // a writable /data
	Database string `yaml:"database,omitempty" json:"database,omitempty"` // "", DatabaseMongo or DatabasePostgres
}

// SetupField is one field of the setup form the hub renders, e.g. a portal login.
type SetupField struct {
	Key      string            `yaml:"key" json:"key"`
	Label    map[string]string `yaml:"label" json:"label"` // language code ("ru", "en") -> label
	Type     string            `yaml:"type" json:"type"`   // FieldText, FieldSecret or FieldSealed; the other types in a form only
	Required bool              `yaml:"required,omitempty" json:"required,omitempty"`
	Step     string            `yaml:"step,omitempty" json:"step,omitempty"` // the SetupStep.ID it belongs to, with setup_steps
	// Seal is where a FieldSealed value is sealed: SealModule (the default, also when empty) or SealDevice (the
	// person's own phone, confirm.go). Only a FieldSealed field may name one, and SealDevice only a field of a module
	// form (never a setup field: the web app fills the setup, and it cannot seal to a device).
	Seal string `yaml:"seal,omitempty" json:"seal,omitempty"`
	// Autocomplete is an optional autofill hint, one of the tokens of AutocompleteTokens (form.go), e.g. "username" or
	// "current-password": the web app sets it as the input's autocomplete, the iPhone app as its UITextContentType.
	Autocomplete string `yaml:"autocomplete,omitempty" json:"autocomplete,omitempty"`
	// Scan (a FieldText field of a module form only) is ScanQR: the iPhone app offers its camera next to the field and
	// puts a scanned QR code's text into it unchanged; other clients show the plain field.
	Scan string `yaml:"scan,omitempty" json:"scan,omitempty"`
	// Pins (a FieldText field of a module form only, at most one per form) is PinsReceiver: the value is the
	// fingerprint (confirm.Fingerprint) of a receiver the person is pairing. The phone that submits the form keeps it
	// for PinsKeepSeconds and checks the module's next confirmation with Trust against it.
	Pins string `yaml:"pins,omitempty" json:"pins,omitempty"`
	// Options (FieldChoice and FieldPeople of a module form only) are the static options, at most FormMaxOptions. A
	// FieldChoice needs them unless the module sends them per opening (FormState.Options), which replace these.
	Options []FieldOption `yaml:"options,omitempty" json:"options,omitempty"`
	// Help is an optional line of plain text the apps draw under the input (and use as its accessibility hint):
	// language code -> 1..FormMaxHelp characters, with an "en" entry when present.
	Help map[string]string `yaml:"help,omitempty" json:"help,omitempty"`
}

// FieldOption is one option of a FieldChoice or FieldPeople field of the manifest.
type FieldOption struct {
	ID    string            `yaml:"id" json:"id"`                           // the value sent; matches the id pattern of the tab
	Label map[string]string `yaml:"label" json:"label,omitempty"`           // language code -> label, "en" required
	Emoji string            `yaml:"emoji,omitempty" json:"emoji,omitempty"` // optional, before the label
}

// The values of SetupField.Scan and SetupField.Pins.
const (
	ScanQR          = "qr"
	PinsReceiver    = "receiver"
	PinsKeepSeconds = 600
)

// SetupStep is one step of a stepped setup form.
type SetupStep struct {
	ID   string            `yaml:"id" json:"id"`
	Note map[string]string `yaml:"note,omitempty" json:"note,omitempty"` // language code -> static text above the step's fields
}

// Limits are the module's resource requests; the deployer caps them.
type Limits struct {
	Memory string  `yaml:"memory,omitempty" json:"memory,omitempty"` // e.g. "512m", "1g"
	CPUs   float64 `yaml:"cpus,omitempty" json:"cpus,omitempty"`
	PIDs   int     `yaml:"pids,omitempty" json:"pids,omitempty"`
}

// Tunnel is what a module declares for a WireGuard tunnel the hub may route it through. KillSwitch is required: true
// keeps the module's traffic in the tunnel while the tunnel is down (it fails), false lets it fall back to the server's
// own line. A tunnel's own setting for the module still wins over it.
type Tunnel struct {
	KillSwitch *bool `yaml:"kill_switch" json:"kill_switch"`
}

// Export says how bundles of the module's forms map to a credential an app outside the hub can take
// (docs/CONTRACT.md, "Exports"). The iPhone app opens the bundles a tab action of kind export hands it (after one Face
// ID, on the phone that sealed them) and passes the mapped credentials to the system's export, to an app the person
// picks. The mapping always comes from the hub's copy of the manifest, never from the module's answer.
type Export struct {
	// Kind is ExportPassword.
	Kind string `yaml:"kind" json:"kind"`
	// Forms are 1..ExportMaxForms distinct forms of the manifest whose bundles the export takes.
	Forms []string `yaml:"forms" json:"forms"`
	// URL is a FieldText field of each of them: one or more addresses of the credential, split on spaces and commas.
	URL string `yaml:"url" json:"url"`
	// Username is optional: a FieldText field, or a FieldSealed field sealed to the device, of each of them; never
	// the URL's or the Password's field.
	Username string `yaml:"username,omitempty" json:"username,omitempty"`
	// Password is a FieldSealed field sealed to the device of each of them.
	Password string `yaml:"password" json:"password"`
}

// ExportPassword is the kind of an export of logins: an address, a user name and a password.
const ExportPassword = "password"

// Limits of the exports.
const (
	MaxExports     = 4 // Manifest.Exports
	ExportMaxForms = 4 // Export.Forms
)

// IdentityClaims are the claims of the identity JWT.
type IdentityClaims struct {
	Issuer    string `json:"iss"`
	Audience  string `json:"aud"`           // the module id
	Subject   string `json:"sub,omitempty"` // the person id; empty only in an X-Hub-Public, an outbox or a requests token
	Account   string `json:"acc,omitempty"` // the account id; empty only in an X-Hub-Public, an outbox or a requests token
	Name      string `json:"name"`          // the person's display name
	Role      string `json:"role"`          // "owner" or "member"
	Client    string `json:"clt"`           // ClientChatGPT, ClientClaude, ClientApp or ClientHub
	Scope     string `json:"scp"`
	IssuedAt  int64  `json:"iat"`
	ExpiresAt int64  `json:"exp"`
	ID        string `json:"jti"`
	Method    string `json:"htm"`
	Target    string `json:"htu"`           // the path and raw query exactly as the module receives them
	BodyHash  string `json:"bh"`            // base64url, no padding, of sha256(body); the hash of an empty body when there is none
	App       string `json:"app,omitempty"` // the native app's id (e.g. "memoapp") when clt is ClientApp, else absent
}

// Status is the answer of GET /hub/v1/status. Detail is short and never holds personal data.
type Status struct {
	Configured bool   `json:"configured"`
	Healthy    bool   `json:"healthy"`
	Detail     string `json:"detail,omitempty"`
}

// SetupState is the answer of GET and PUT /hub/v1/setup: which fields are set, never their values.
type SetupState struct {
	Fields     map[string]bool `json:"fields"`
	Configured bool            `json:"configured"`
	Error      string          `json:"error,omitempty"` // e.g. "invalid_credentials" after a failed check
	// Step is the id of the step to show now when the manifest declares setup_steps; empty means the first one.
	Step string `json:"step,omitempty"`
	// Key is the public key the current step's sealed fields are encrypted to; present while that step has one.
	Key *SealKey `json:"key,omitempty"`
}

// SealKey is a module's public key for sealed setup fields (FieldSealed).
type SealKey struct {
	KID  string `json:"kid"`  // 1-64 characters of [A-Za-z0-9_-]
	Alg  string `json:"alg"`  // "RSA-OAEP-256"
	SPKI string `json:"spki"` // base64 (standard, padded) of the DER SubjectPublicKeyInfo: RSA 3072, e = 65537
}

// SetupRequest is the body of PUT /hub/v1/setup.
type SetupRequest struct {
	Values map[string]string `json:"values"`
}
