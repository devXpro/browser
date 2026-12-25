// Package vaultwire holds the formats of Vault's receiver API (vault docs/PROTOCOL.md §8) that the module's receivers
// speak: the signed body, the payload of every op, the events of a poll and the answers.
//
// It is a copy of github.com/devXpro/vault internal/wire at e181acd (vault branch vault-integration: sign-ups and the
// captcha outcome, v1.4; MIT, the same authors), which vault keeps internal. Nothing is changed but this comment: the
// v1.0 pairing (pair) and the re-pair types stay for completeness, the receivers here use pairing v2 in mode sealed and
// never re-pair. wire_test.go pins the JSON shapes as vault's own test does.
package vaultwire

import (
	"crypto/ecdsa"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/devXpro/family-hub/pkg/contract/confirm"
)

// Module is the hub module id of vault. Receiver key statements and envelopes are bound to it.
const Module = "vault"

// Label is the first line of the message every call signs.
const Label = "fh-vault/v1"

// Ops of the receiver API: POST <hub>/api/vault/public/v1/<op>.
const (
	OpPair   = "pair"
	OpPoll   = "poll"
	OpKey    = "key"
	OpReport = "report"
	OpRepair = "repair"
	OpUnpair = "unpair"
	// Pairing v2 (PROTOCOL §8.3, v1.1): the receiver starts, the person enters its code on the phone.
	OpPairStart = "pair_start"
	OpPairWait  = "pair_wait"
)

// Modes of a receiver (§8.10, §9.1): how it keeps its identity across a restart.
const (
	ModeKeychain = "keychain"
	ModeMemory   = "memory"
	// ModeSealed is a receiver on a server whose identity key, capability, pinned phone and instance id are sealed at
	// rest (the browser module's main process): it gets no re-pair ticket, never re-pairs, and sends one instance id
	// for good (§8.10).
	ModeSealed = "sealed"
)

// Backends a receiver may declare at pairing: the prefix of a target ("paseo:<agent>/<tab>").
const (
	BackendPaseo   = "paseo"
	BackendBrowser = "browser"
)

// Event types of a poll answer (§8.5).
const (
	EventKeyNeeded = "key_needed"
	EventEnvelope  = "envelope"
	EventCancel    = "cancel"
	EventRevoked   = "revoked"
)

// Error codes of the receiver API's refusals.
const (
	ErrDenied      = "denied"
	ErrRevoked     = "revoked"
	ErrInvalid     = "invalid"
	ErrRateLimited = "rate_limited"
	ErrNameTaken   = "name_taken"
)

// Outcomes a receiver reports (§9.7).
const (
	OutcomeDone               = "done"
	OutcomeNeedsCode          = "needs_code"
	OutcomeRejected           = "rejected"
	OutcomeWrongSite          = "wrong_site"
	OutcomeNoLoginForm        = "no_login_form"
	OutcomeTargetGone         = "target_gone"
	OutcomeBackendUnavailable = "backend_unavailable"
	OutcomeTimeout            = "timeout"
	OutcomeEnvelopeInvalid    = "envelope_invalid"
	// v1.1.1: the form did not take the values, so nothing was sent.
	OutcomeNotAccepted = "not_accepted"
	// v1.1.1: a login-only step was sent and the site did not go on to a password step; no password was sent.
	OutcomeLoginRejected = "login_rejected"
	// v1.1.1: a login-only step was sent and the site moved on without asking for a password or a code.
	OutcomeLoginSent = "login_sent"
	// v1.4: a login's step was sent and the site shows a challenge ("verify you are human") that waits for a person;
	// the receiver's tab is handed over as after login_sent.
	OutcomeCaptcha = "captcha"
	// v1.4: a sign-up's outcomes (§9.6 "Sign-up mode"): the form was sent and its password fields are gone; the form
	// was sent (or may have been) and is still there; no sign-up form a fill may take; the form's login field holds
	// another login; the password does not fit the field's minlength, maxlength or pattern.
	OutcomeSignedUp      = "signed_up"
	OutcomeSignupUnclear = "signup_unclear"
	OutcomeNoSignupForm  = "no_signup_form"
	OutcomeLoginMismatch = "login_mismatch"
	OutcomePasswordRules = "password_rules"
)

// ModeSignup is the mode of a sign-up request (v1.4, §8.5, §8.6): key_needed carries it, and a receiver that pre-checked
// the sign-up's tab echoes it in its key. A login has no mode.
const ModeSignup = "signup"

// Limits of Rules (§8.6): the lengths are the field's attributes as numbers, the texts at most MaxRuleText bytes of
// valid UTF-8.
const (
	MaxRuleLength = 4096
	MaxRuleText   = 512
)

// Limits.
const (
	MaxPayload = 4096 // bytes of a payload's JSON
	MaxWait    = 25   // seconds a poll or a repair is held
	MaxSkew    = 120  // seconds a call's ts may be off vault's clock
	MaxKeyLife = 300  // seconds a short-lived key may live (not_after - now)
)

// Syntax of ids, names and codes.
var (
	ReceiverID   = regexp.MustCompile(`^rcv_[A-Za-z0-9_-]{22}$`)
	RequestID    = regexp.MustCompile(`^lr_[A-Za-z0-9_-]{22}$`)
	ReceiverName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	DetailCode   = regexp.MustCompile(`^[a-z_]{1,32}$`)
	Capability   = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	NonceSyntax  = regexp.MustCompile(`^[A-Za-z0-9_-]{22}$`)
	InstanceID   = regexp.MustCompile(`^[A-Za-z0-9_-]{16,32}$`)
	// LabelSyntax: 1 to 48 characters without quotes, angle brackets, control or bidirectional formatting characters.
	LabelSyntax = regexp.MustCompile(`^[^\x00-\x1f\x7f-\x9f"<>\x{200e}\x{200f}\x{2028}-\x{202e}\x{2066}-\x{2069}\x{fffd}]{1,48}$`)
)

// Body is what every call POSTs: the payload's JSON bytes and the identity key's signature, both base64url.
type Body struct {
	P string `json:"p"`
	S string `json:"s"`
}

// Common are the fields every payload but pair and repair carries.
type Common struct {
	Rcv string `json:"rcv"`
	Cap string `json:"cap"`
	TS  int64  `json:"ts"`
	N   string `json:"n"`
	// Inst is the random id of the vaultd process that makes the call (InstanceID syntax), new at every start; a
	// receiver in ModeSealed keeps one for good, the same in every process (§8.10). vault keeps limits per instance, so
	// one copy of a receiver cannot spend another's, and two instances calling in turns trip the wire (§8.9 rule 5).
	// Absent from a receiver older than it.
	Inst string `json:"inst,omitempty"`
}

// Pair is the payload of pair, signed by the key in Pub.
type Pair struct {
	Code     string   `json:"code"`
	Name     string   `json:"name"`
	Pub      string   `json:"pub"`
	Backends []string `json:"backends"`
	Mode     string   `json:"mode"`
	TS       int64    `json:"ts"`
	N        string   `json:"n"`
}

// PairAnswer is pair's answer.
type PairAnswer struct {
	Rcv         string `json:"rcv"`
	Cap         string `json:"cap"`
	Name        string `json:"name"`
	Fingerprint string `json:"fingerprint"`
	Ticket      string `json:"ticket,omitempty"`
	// Hub is the hub's public URL ($HUB_ISSUER) exactly as key statements and envelopes bind it: the receiver
	// keeps this string, not the address typed at pairing.
	Hub string `json:"hub,omitempty"`
}

// Poll is the payload of poll.
type Poll struct {
	Common
	Wait int `json:"wait"`
}

// Event is one event of a poll answer.
type Event struct {
	Type     string `json:"type"`
	Req      string `json:"req,omitempty"`
	Round    int    `json:"round,omitempty"`
	NotAfter int64  `json:"not_after,omitempty"`
	Envelope string `json:"envelope,omitempty"`
	// Target is the request's target in key_needed (the receiver may name it on the confirmation: Key.Label).
	Target string `json:"target,omitempty"`
	// Mode, Site and Login (v1.4) are set in the key_needed of a sign-up only: ModeSignup, the origin the phone binds
	// into the new login (e.g. "https://example.com") and the login of the new account. They are vault's texts, not the
	// phone's: the receiver uses them for the pre-check only and checks the envelope again at fill.
	Mode  string `json:"mode,omitempty"`
	Site  string `json:"site,omitempty"`
	Login string `json:"login,omitempty"`
}

// PollAnswer is poll's answer.
type PollAnswer struct {
	Events []Event `json:"events"`
}

// Key is the payload of key: a short-lived key for a request and round. Kid is confirm.KID(Pub), Sig the identity
// key's signature over confirm.ReceiverKeyStatement(hub, Module, rcv, pub, NotAfter, Req).
type Key struct {
	Common
	Req      string `json:"req"`
	Round    int    `json:"round"`
	Kid      string `json:"kid"`
	Pub      string `json:"pub"`
	NotAfter int64  `json:"not_after"`
	Sig      string `json:"sig"`
	// Label names the target for the person (LabelSyntax), "" when the receiver knows no name for it: for a Paseo tab,
	// the title of the agent the vault_target tool made the target for. vault shows it on the confirmation.
	Label string `json:"label,omitempty"`
	// Mode (v1.4) echoes key_needed's mode: ModeSignup when the receiver pre-checked the sign-up's tab, absent for a
	// login. A receiver that publishes a sign-up's key without it predates sign-ups (receiver_outdated).
	Mode string `json:"mode,omitempty"`
	// Rules (v1.4, sign-up only) are the constraints of the sign-up form's new-password field. They are in the signed
	// body of the call, not in the key statement.
	Rules *Rules `json:"rules,omitempty"`
}

// Rules are the constraints the receiver read from the sign-up form's new-password field: never a value.
type Rules struct {
	MinLength     int    `json:"min_length,omitempty"`     // the field's minlength, 0 none
	MaxLength     int    `json:"max_length,omitempty"`     // the field's maxlength, 0 none
	Pattern       string `json:"pattern,omitempty"`        // the field's pattern attribute
	PasswordRules string `json:"password_rules,omitempty"` // the field's passwordrules attribute
}

// Valid reports whether the rules keep the limits of §8.6: lengths 0 to MaxRuleLength, texts at most MaxRuleText bytes
// of valid UTF-8.
func (r Rules) Valid() bool {
	return r.MinLength >= 0 && r.MinLength <= MaxRuleLength && r.MaxLength >= 0 && r.MaxLength <= MaxRuleLength &&
		len(r.Pattern) <= MaxRuleText && utf8.ValidString(r.Pattern) &&
		len(r.PasswordRules) <= MaxRuleText && utf8.ValidString(r.PasswordRules)
}

// Report is the payload of report.
type Report struct {
	Common
	Req     string `json:"req"`
	Outcome string `json:"outcome"`
	Detail  string `json:"detail,omitempty"`
	// Tab (v1.1, done and needs_code only; v1.1.1 also login_sent; v1.4 also captcha) is the receiver's own tab where
	// the site's session now continues, handed to the agent (TabSyntax), e.g. a Paseo browserId; vault passes it to the
	// assistant in vault_wait.
	Tab string `json:"tab,omitempty"`
}

// PairStart is the payload of pair_start, signed by the identity key in Pub: a receiver asks to be paired. vault keeps
// it pending under its code (PairCode of Pub) until a person enters that code on the phone, or 10 minutes pass.
type PairStart struct {
	Pub      string   `json:"pub"`
	Name     string   `json:"name"` // a suggestion (ReceiverName syntax); vault makes it unique for the person
	Backends []string `json:"backends"`
	Mode     string   `json:"mode"`
	TS       int64    `json:"ts"`
	N        string   `json:"n"`
	Inst     string   `json:"inst,omitempty"`
}

// PairStartAnswer is pair_start's answer: the code to show (PairCode of the key), when it lapses, and the hub's
// public URL (HUB_ISSUER).
type PairStartAnswer struct {
	Code      string `json:"code"`
	ExpiresAt int64  `json:"expires_at"`
	Hub       string `json:"hub"`
}

// PairWait is the payload of pair_wait, signed by the pending identity key in Pub; vault holds it up to Wait seconds.
type PairWait struct {
	Pub  string `json:"pub"`
	Wait int    `json:"wait"`
	TS   int64  `json:"ts"`
	N    string `json:"n"`
	Inst string `json:"inst,omitempty"`
}

// Statuses of pair_wait.
const (
	PairWaiting    = "waiting"    // nobody entered the code yet
	PairConfirming = "confirming" // a person entered it; the phone asks them to pair
	PairPaired     = "paired"     // approved: the fields below are set
	PairDenied     = "denied"     // denied on the phone, or the confirmation failed
	PairExpired    = "expired"    // the code or the confirmation lapsed
)

// PairWaitAnswer is pair_wait's answer. With PairPaired it carries the pairing, the same for 2 minutes or until the
// receiver's first poll: Device is the signing key of the phone that approved (base64url of the 65-byte point), the
// one key the receiver accepts envelopes from.
type PairWaitAnswer struct {
	Status      string `json:"status"`
	Name        string `json:"name,omitempty"`
	Rcv         string `json:"rcv,omitempty"`
	Cap         string `json:"cap,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
	Hub         string `json:"hub,omitempty"`
	Device      string `json:"device,omitempty"`
	Ticket      string `json:"ticket,omitempty"`
}

// PairCodeSyntax is a pairing code as sent: the 16 base32 characters of the identity key's fingerprint
// (confirm.Fingerprint) without spaces. People may type it with spaces, dashes, in lower case or with 0 and 1 for O
// and I: NormCode first.
var PairCodeSyntax = regexp.MustCompile(`^[A-Z2-7]{16}$`)

// TabSyntax is Report.Tab's syntax.
var TabSyntax = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,96}$`)

// Repair is the payload of repair, signed by the new identity key in Pub.
type Repair struct {
	Old    string `json:"old"`
	Ticket string `json:"ticket"`
	Name   string `json:"name"`
	Pub    string `json:"pub"`
	Wait   int    `json:"wait"`
	TS     int64  `json:"ts"`
	N      string `json:"n"`
}

// Unpair is the payload of unpair.
type Unpair struct {
	Common
}

// Repair statuses.
const (
	RepairPending  = "pending"
	RepairApproved = "approved"
)

// RepairAnswer is repair's answer.
type RepairAnswer struct {
	Status      string `json:"status"`
	Rcv         string `json:"rcv,omitempty"`
	Cap         string `json:"cap,omitempty"`
	Ticket      string `json:"ticket,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
	// Device (v1.1) is the signing key of the phone that approved the re-pair (base64url of the 65-byte point), as
	// PairWaitAnswer.Device: the receiver pins it in place of the old one. Absent: the pinned key stays.
	Device string `json:"device,omitempty"`
}

// ErrorAnswer is the body of a refusal.
type ErrorAnswer struct {
	Error string `json:"error"`
}

// Message is what the signature of a call covers: "fh-vault/v1\n<op>\n<p>".
func Message(op, p string) []byte {
	return []byte(Label + "\n" + op + "\n" + p)
}

// ErrBody is a body that is not {p, s} of the right encodings and sizes.
var ErrBody = errors.New("wire: not a signed body")

// Sign encodes payload and signs it for op with the identity key.
func Sign(priv *ecdsa.PrivateKey, op string, payload any) (Body, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return Body{}, err
	}
	if len(raw) > MaxPayload {
		return Body{}, errors.New("wire: payload too large")
	}
	p := base64.RawURLEncoding.EncodeToString(raw)
	sig, err := confirm.Sign(priv, Message(op, p))
	if err != nil {
		return Body{}, err
	}
	return Body{P: p, S: confirm.Encode(sig)}, nil
}

// Open decodes a body's payload and signature without checking the signature: the caller verifies it with the key
// the payload names (Verify).
func Open(b Body) (raw, sig []byte, err error) {
	if len(b.P) > base64.RawURLEncoding.EncodedLen(MaxPayload) {
		return nil, nil, ErrBody
	}
	raw, err = base64.RawURLEncoding.Strict().DecodeString(b.P)
	if err != nil || len(raw) == 0 {
		return nil, nil, ErrBody
	}
	sig, err = confirm.Decode(b.S)
	if err != nil || len(sig) != confirm.SigLen {
		return nil, nil, ErrBody
	}
	return raw, sig, nil
}

// Verify checks sig over the message of op and the body's p with a 65-byte public key.
func Verify(pub []byte, op, p string, sig []byte) error {
	return confirm.Verify(pub, Message(op, p), sig)
}

// Nonce is 16 random bytes, base64url.
func Nonce() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// VerifyBody checks the signature of a whole body for op with a 65-byte public key.
func VerifyBody(pub []byte, op string, b Body) error {
	_, sig, err := Open(b)
	if err != nil {
		return err
	}
	return Verify(pub, op, b.P, sig)
}

// PairCode is the pairing code of an identity key (65-byte point): its confirm.Fingerprint without spaces.
func PairCode(fingerprint string) string { return strings.ReplaceAll(fingerprint, " ", "") }

// NormCode normalises a code a person typed or scanned: spaces and dashes dropped, upper case, and the digits 0 and 1
// read as the letters O and I. A code is base32 (A-Z, 2-7), which has neither digit, and a person easily types one
// for the letter; a generated code never changes. The result may still fail PairCodeSyntax.
func NormCode(s string) string {
	s = strings.NewReplacer(" ", "", "-", "", "\t", "", "\n", "", "\r", "").Replace(s)
	return strings.NewReplacer("0", "O", "1", "I").Replace(strings.ToUpper(s))
}
