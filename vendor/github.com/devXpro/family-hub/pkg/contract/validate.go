package contract

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Problem is one rule a manifest or a Dockerfile breaks. Code is stable and machine-readable (docs/CONTRACT.md
// lists them); Field points at the offending value, e.g. "tools[2].name"; Message is for people.
type Problem struct {
	Code    string `json:"code"`
	Field   string `json:"field,omitempty"`
	Message string `json:"message"`
}

func (p Problem) String() string {
	if p.Field == "" {
		return p.Code + ": " + p.Message
	}
	return p.Code + ": " + p.Field + ": " + p.Message
}

// Runtime defaults and caps of a module's resources.
const (
	DefaultMemoryBytes = 512 << 20
	MaxMemoryBytes     = 2 << 30
	DefaultCPUs        = 1.0
	MaxCPUs            = 2.0
	DefaultPIDs        = 256
	MaxPIDs            = 1024
)

// Secret names the deployer reserves for itself.
//
//nolint:gosec // G101: these are file names, not credentials
const (
	SecretKEK   = "HUB_KEK"
	SecretDBURL = "HUB_DB_URL"
)

var (
	reID      = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}$`)
	reTool    = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	reProcess = regexp.MustCompile(`^[a-z][a-z0-9-]{0,20}$`)
	reKey     = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	reCode    = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`) // a setup error code, as the hub passes it on
	reSecret  = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)
	reLabel   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	reMemory  = regexp.MustCompile(`^([0-9]{1,12})([kmgKMG]?)$`)
)

// Validate checks m against the manifest rules of the contract and returns every problem it
// finds, or nil. Unknown fields are caught earlier, by Parse.
func Validate(m Manifest) []Problem {
	var ps problems
	if m.Contract != Version {
		ps.add("contract", "contract", "must be %d, got %d", Version, m.Contract)
	}
	switch {
	case !reID.MatchString(m.ID):
		ps.add("id", "id", "must match %s", reID)
	case strings.HasSuffix(m.ID, "-db"):
		ps.add("id", "id", "must not end in -db: that suffix is reserved for the database network of a module")
	case m.ID == BundleID:
		ps.add("id", "id", "must not be %q: that id is the hub's bundle, the one connector for every module", BundleID)
	}
	if n := utf8.RuneCountInString(m.Name); strings.TrimSpace(m.Name) == "" || n > 40 {
		ps.add("name", "name", "must have 1-40 characters")
	}
	if utf8.RuneCountInString(m.Description) > 200 {
		ps.add("description", "description", "must have at most 200 characters")
	}
	validateHTTP(&ps, m.HTTP)
	validateAPI(&ps, m)
	validateTools(&ps, m.Tools)
	validateBundle(&ps, m)
	for _, name := range slices.Sorted(maps.Keys(m.Processes)) {
		p, field := m.Processes[name], "processes."+name
		if !reProcess.MatchString(name) {
			ps.add("process.name", field, "the name must match %s", reProcess)
		}
		if len(p.Command) == 0 || p.Command[0] == "" {
			ps.add("process.command", field+".command", "must not be empty")
		}
	}
	switch m.Storage.Database {
	case "", DatabaseMongo, DatabasePostgres:
	default:
		ps.add("storage.database", "storage.database", "must be empty, %q or %q", DatabaseMongo, DatabasePostgres)
	}
	for i, h := range m.Egress {
		if !validEgressHost(h) {
			ps.add("egress", fmt.Sprintf("egress[%d]", i), "%q is not a host name or *.host name", h)
		}
	}
	validateTunnel(&ps, m.Tunnel)
	validateSetup(&ps, m)
	validateSecrets(&ps, m.Secrets)
	validateLimits(&ps, m.Limits)
	validateNotify(&ps, m.Notify)
	validateTab(&ps, m.Tab)
	validateForms(&ps, m)
	validateExports(&ps, m)
	validateWorkers(&ps, m)
	validateWorkersRequests(&ps, m)
	return ps.list
}

func validateHTTP(ps *problems, h HTTP) {
	if h.Port < 1024 || h.Port > 65535 {
		ps.add("http.port", "http.port", "must be 1024-65535, got %d", h.Port)
	}
	for _, f := range []struct{ field, path string }{{"http.health", h.Health}, {"http.mcp", h.MCP}} {
		switch {
		case !validPath(f.path):
			ps.add(f.field, f.field, "must be an absolute path without query, fragment, dot segments or empty segments")
		case f.path == "/hub" || strings.HasPrefix(f.path, "/hub/"):
			ps.add(f.field, f.field, "must not be under /hub/, which the contract reserves")
		}
	}
	if h.Health != "" && h.Health == h.MCP {
		ps.add("http.mcp", "http.mcp", "must differ from http.health")
	}
}

// hubAPINames are the first segments of the hub's own routes under /api (its sign-in, account, admin and OAuth
// consent API, and the public call API of notifications). A module with http.api is reached at /api/<id>/..., so its
// id must not be one of them.
var hubAPINames = []string{"account", "admin", "auth", "me", "notify", "oauth"}

// IsHubAPIName reports whether id is the first segment of one of the hub's own routes under /api, which no module
// with http.api may have as its id.
func IsHubAPIName(id string) bool { return slices.Contains(hubAPINames, id) }

// validateAPI checks the optional http.api: a path of its own, not the module's MCP or health paths nor above or
// below them, so that an app token never reaches another door's handler and no other door reaches the app API.
// legacy_rest plays no part: the hub serves nothing for it.
func validateAPI(ps *problems, m Manifest) {
	api := m.HTTP.API
	if api == "" {
		return
	}
	const field = "http.api"
	switch {
	case !validPath(api) || api == "/" || strings.HasSuffix(api, "/"):
		ps.add(field, field, "must be an absolute path below / without query, fragment, dot segments, empty segments or a trailing slash")
		return
	case api == "/hub" || strings.HasPrefix(api, "/hub/"):
		ps.add(field, field, "must not be under /hub/, which the contract reserves")
		return
	}
	// The MCP path is a prefix like the API; health is one path, which only must not lie in the API's tree.
	if m.HTTP.MCP != "" && pathsOverlap(api, m.HTTP.MCP) {
		ps.add(field, field, "must not be http.mcp, nor above or below it")
	}
	if h := m.HTTP.Health; h != "" && (h == api || strings.HasPrefix(h, api+"/")) {
		ps.add(field, field, "must not be http.health, nor above it")
	}
	if IsHubAPIName(m.ID) {
		ps.add(field, "id", "a module with http.api must not have the id %q: the hub's own /api/%s routes come first",
			m.ID, m.ID)
	}
}

// pathsOverlap reports whether a and b are the same path or one is below the other, by whole segments ("/" is
// above every path).
func pathsOverlap(a, b string) bool {
	a, b = strings.TrimSuffix(a, "/"), strings.TrimSuffix(b, "/")
	return a == b || a == "" || b == "" || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func validateTools(ps *problems, tools []Tool) {
	if len(tools) < 1 || len(tools) > 200 {
		ps.add("tools", "tools", "must have 1-200 entries, got %d", len(tools))
	}
	seen := make(map[string]bool, len(tools))
	for i, t := range tools {
		field := fmt.Sprintf("tools[%d]", i)
		switch {
		case !reTool.MatchString(t.Name):
			ps.add("tool.name", field+".name", "must match %s", reTool)
		case seen[t.Name]:
			ps.add("tool.duplicate", field+".name", "%q appears more than once", t.Name)
		}
		seen[t.Name] = true
		if t.Access != AccessRead && t.Access != AccessWrite {
			ps.add("tool.access", field+".access", "must be %q or %q", AccessRead, AccessWrite)
		}
	}
}

// validateBundle checks that every tool's name in the hub's bundle (BundleName) fits MCP's limit.
func validateBundle(ps *problems, m Manifest) {
	for i, t := range m.Tools {
		if !reTool.MatchString(t.Name) {
			continue // tool.name says so
		}
		if n := m.BundleName(t.Name); len(n) > MaxToolNameBytes {
			ps.add("tool.bundle_name", fmt.Sprintf("tools[%d].name", i),
				"is %q in the hub's bundle, %d characters; at most %d fit (shorten the name)",
				n, len(n), MaxToolNameBytes)
		}
	}
}

// MaxSetupTextRunes caps a step note and a setup error text, per language.
const MaxSetupTextRunes = 300

func validateSetup(ps *problems, m Manifest) {
	switch m.SetupScope {
	case "", SetupScopeAccount:
	case SetupScopePerson:
		if !m.PersonDelete {
			ps.add("setup.person_delete", "person_delete", "must be true with setup_scope %q: a person who leaves must be wiped",
				SetupScopePerson)
		}
	default:
		ps.add("setup.scope", "setup_scope", "must be empty, %q or %q", SetupScopeAccount, SetupScopePerson)
	}
	steps := make(map[string]bool, len(m.SetupSteps))
	for i, s := range m.SetupSteps {
		field := fmt.Sprintf("setup_steps[%d]", i)
		switch {
		case !reKey.MatchString(s.ID):
			ps.add("setup.steps", field+".id", "must match %s", reKey)
		case steps[s.ID]:
			ps.add("setup.steps", field+".id", "%q appears more than once", s.ID)
		}
		steps[s.ID] = true
		if len(s.Note) > 0 {
			validateSetupTexts(ps, "setup.steps", field+".note", s.Note)
		}
	}
	seen := make(map[string]bool, len(m.Setup))
	for i, f := range m.Setup {
		field := fmt.Sprintf("setup[%d]", i)
		switch {
		case !reKey.MatchString(f.Key):
			ps.add("setup.key", field+".key", "must match %s", reKey)
		case seen[f.Key]:
			ps.add("setup.duplicate", field+".key", "%q appears more than once", f.Key)
		}
		seen[f.Key] = true
		switch {
		case f.Type == FieldDatetime || f.Type == FieldTextarea || f.Type == FieldEmoji || f.Type == FieldChoice ||
			f.Type == FieldPeople:
			// Setup sheets older than forms draw a type they do not know as a text input or not at all, so these
			// types stay in forms, which only clients that know the rule for unknown types ever draw.
			ps.add("setup.type", field+".type", "%q is for form fields only; a setup field must be %q, %q or %q",
				f.Type, FieldText, FieldSecret, FieldSealed)
		case f.Type != FieldText && f.Type != FieldSecret && f.Type != FieldSealed:
			ps.add("setup.type", field+".type", "must be %q, %q or %q", FieldText, FieldSecret, FieldSealed)
		}
		if strings.TrimSpace(f.Label["en"]) == "" {
			ps.add("setup.label", field+".label", "must have an \"en\" entry")
		}
		validateFieldHelp(ps, "setup.help", field+".help", f)
		validateSeal(ps, "setup.seal", field, f)
		if f.Seal == SealDevice && f.Type == FieldSealed {
			ps.add("setup.seal", field+".seal", "only a field of a module form may be sealed to the device: the web "+
				"app fills the setup, and it cannot")
		}
		validateAutocomplete(ps, "setup.autocomplete", field+".autocomplete", f)
		if f.Scan != "" || f.Pins != "" || len(f.Options) > 0 {
			ps.add("setup.field", field, "scan, pins and options belong to the fields of a module form only")
		}
		switch {
		case len(m.SetupSteps) == 0 && f.Step != "":
			ps.add("setup.step", field+".step", "names a step, but the manifest declares no setup_steps")
		case len(m.SetupSteps) > 0 && !steps[f.Step]:
			ps.add("setup.step", field+".step", "must name one of setup_steps")
		}
	}
	for _, code := range slices.Sorted(maps.Keys(m.SetupErrors)) {
		field := "setup_errors." + code
		if !reCode.MatchString(code) {
			ps.add("setup.errors", field, "the code must match %s", reCode)
		}
		validateSetupTexts(ps, "setup.errors", field, m.SetupErrors[code])
	}
}

// validateSeal checks a field's seal target (SetupField.Seal): empty, SealModule or SealDevice, and only on a
// FieldSealed field. A form field (Form.Fields) follows the same rule under its own code; only the setup refuses
// SealDevice on top (validateSetup).
func validateSeal(ps *problems, code, field string, f SetupField) {
	switch {
	case f.Seal == "":
	case f.Seal != SealModule && f.Seal != SealDevice:
		ps.add(code, field+".seal", "must be %q or %q", SealModule, SealDevice)
	case f.Type != FieldSealed:
		ps.add(code, field+".seal", "only a field of type %q may name where it is sealed", FieldSealed)
	}
}

// validateSetupTexts checks the static texts of a step note or an error code: an "en" entry, and at most
// MaxSetupTextRunes characters in every language.
func validateSetupTexts(ps *problems, code, field string, texts map[string]string) {
	if strings.TrimSpace(texts["en"]) == "" {
		ps.add(code, field, "must have an \"en\" entry")
	}
	for _, lang := range slices.Sorted(maps.Keys(texts)) {
		if utf8.RuneCountInString(texts[lang]) > MaxSetupTextRunes {
			ps.add(code, field+"."+lang, "must have at most %d characters", MaxSetupTextRunes)
		}
	}
}

func validateSecrets(ps *problems, secrets []string) {
	seen := make(map[string]bool, len(secrets))
	for i, s := range secrets {
		field := fmt.Sprintf("secrets[%d]", i)
		switch {
		case !reSecret.MatchString(s):
			ps.add("secret.name", field, "must match %s", reSecret)
		case s == SecretKEK || s == SecretDBURL:
			ps.add("secret.reserved", field, "%s is reserved for the deployer", s)
		case seen[s]:
			ps.add("secret.duplicate", field, "%q appears more than once", s)
		}
		seen[s] = true
	}
}

func validateLimits(ps *problems, l Limits) {
	if l.Memory != "" {
		n, err := MemoryBytes(l.Memory)
		switch {
		case err != nil:
			ps.add("limits.memory", "limits.memory", "%v", err)
		case n <= 0 || n > MaxMemoryBytes:
			ps.add("limits.memory", "limits.memory", "must be above 0 and at most 2g")
		}
	}
	if l.CPUs < 0 || l.CPUs > MaxCPUs {
		ps.add("limits.cpus", "limits.cpus", "must be 0 (the default of %g) up to %g", DefaultCPUs, MaxCPUs)
	}
	if l.PIDs < 0 || l.PIDs > MaxPIDs {
		ps.add("limits.pids", "limits.pids", "must be 0 (the default of %d) up to %d", DefaultPIDs, MaxPIDs)
	}
}

// MemoryBytes parses a memory size such as "512m", "1g", "65536k" or "1048576" (bytes).
func MemoryBytes(s string) (int64, error) {
	g := reMemory.FindStringSubmatch(s)
	if g == nil {
		return 0, fmt.Errorf("%q is not a size like 512m or 1g", s)
	}
	n, err := strconv.ParseInt(g[1], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%q: %w", s, err)
	}
	switch strings.ToLower(g[2]) {
	case "k":
		n <<= 10
	case "m":
		n <<= 20
	case "g":
		n <<= 30
	}
	return n, nil
}

func validPath(p string) bool {
	if !strings.HasPrefix(p, "/") || strings.ContainsAny(p, "?#\\") || strings.Contains(p, "//") {
		return false
	}
	for _, r := range p {
		if r <= ' ' || r == 0x7f {
			return false
		}
	}
	for seg := range strings.SplitSeq(p[1:], "/") {
		if seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func validEgressHost(h string) bool {
	h = strings.TrimPrefix(h, "*.")
	if h == "" || len(h) > 253 {
		return false
	}
	labels := strings.Split(h, ".")
	for _, l := range labels {
		if !reLabel.MatchString(l) {
			return false
		}
	}
	// A numeric last label means an IP address, which is not a host name.
	_, err := strconv.Atoi(labels[len(labels)-1])
	return err != nil
}

// validateExports checks the manifest's exports: only with a tab and forms, 1..MaxExports of them, ids like form ids,
// kind ExportPassword, url, username and password three different fields, 1..ExportMaxForms distinct forms of the
// manifest, and in each of them the url a text field, the username (when given) a text field or one sealed to the
// device, the password a field sealed to the device.
func validateExports(ps *problems, m Manifest) {
	if m.Exports == nil {
		return
	}
	switch {
	case len(m.Exports) == 0:
		ps.add("exports", "exports", "must not be empty: declare an export, or leave the field out")
	case len(m.Exports) > MaxExports:
		ps.add("exports", "exports", "must have at most %d exports, got %d", MaxExports, len(m.Exports))
	}
	if m.Tab == nil || len(m.Forms) == 0 {
		ps.add("exports", "exports", "needs tab and forms: an action of the module's tab exports bundles of its forms")
	}
	for _, id := range slices.Sorted(maps.Keys(m.Exports)) {
		e, field := m.Exports[id], "exports."+id
		if !reKey.MatchString(id) {
			ps.add("export.id", field, "the id must match %s", reKey)
		}
		if e.Kind != ExportPassword {
			ps.add("export.kind", field+".kind", "must be %q", ExportPassword)
		}
		// Three different fields: a username or url that names the password would move it into a field that is not
		// secret (the app refuses such a mapping too).
		if e.Username != "" && (e.Username == e.URL || e.Username == e.Password) {
			ps.add("export.field", field+".username", "must name a field other than url and password")
		}
		if e.URL != "" && e.URL == e.Password {
			ps.add("export.field", field+".url", "must name a field other than password")
		}
		if len(e.Forms) < 1 || len(e.Forms) > ExportMaxForms {
			ps.add("export.forms", field+".forms", "must name 1-%d forms, got %d", ExportMaxForms, len(e.Forms))
		}
		seen := make(map[string]bool, len(e.Forms))
		for i, name := range e.Forms {
			fpath := fmt.Sprintf("%s.forms[%d]", field, i)
			form, ok := m.Forms[name]
			switch {
			case seen[name]:
				ps.add("export.forms", fpath, "%q appears more than once", name)
				continue
			case !ok:
				ps.add("export.forms", fpath, "%q is not a form of the manifest", name)
				continue
			}
			seen[name] = true
			validateExportFields(ps, field, name, e, form)
		}
	}
}

// validateExportFields checks the fields an export maps in one of its forms.
func validateExportFields(ps *problems, field, name string, e Export, form Form) {
	types := make(map[string]SetupField, len(form.Fields))
	for _, f := range form.Fields {
		types[f.Key] = f
	}
	device := func(key string) bool {
		f, ok := types[key]
		return ok && f.Type == FieldSealed && f.Seal == SealDevice
	}
	text := func(key string) bool {
		f, ok := types[key]
		return ok && f.Type == FieldText
	}
	if !text(e.URL) {
		ps.add("export.field", field+".url", "must be a %q field of form %q", FieldText, name)
	}
	if e.Username != "" && !text(e.Username) && !device(e.Username) {
		ps.add("export.field", field+".username", "must be a %q field, or one sealed to the device, of form %q",
			FieldText, name)
	}
	if !device(e.Password) {
		ps.add("export.field", field+".password", "must be a field of form %q sealed to the device", name)
	}
}

// validateTunnel checks the optional tunnel section: once declared, it says what the kill switch defaults to.
func validateTunnel(ps *problems, t *Tunnel) {
	if t != nil && t.KillSwitch == nil {
		ps.add("tunnel.kill_switch", "tunnel.kill_switch", "must be true or false when tunnel is declared")
	}
}

type problems struct{ list []Problem }

func (ps *problems) add(code, field, format string, args ...any) {
	ps.list = append(ps.list, Problem{Code: code, Field: field, Message: fmt.Sprintf(format, args...)})
}
