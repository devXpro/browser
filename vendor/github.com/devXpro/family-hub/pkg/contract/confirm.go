package contract

// Confirmations (docs/CONTRACT.md, "Confirmations"): a module that declares NotifyConfirm in Manifest.Notify asks a
// person to approve something on their phone. It leaves an OutboxItem of kind NotifyConfirm in its outbox, the hub
// pushes it to the person's phone, the phone shows a confirmation sheet and signs the person's decision with a Secure
// Enclave key (after Face ID), and the hub reports the decision with POST /hub/v1/notify/result (NotifyResult.Confirm).
//
// A confirmation may name a bundle (ConfirmBundle): the values of one form submission that the person's phone sealed
// to its own key (SealDevice, package confirm). After the approval the phone opens it and either seals its values
// again, with the module's Context, to a receiver's short-lived key (only the receiver opens that envelope), or shows
// them on its own screen for a few seconds and returns nothing.
//
// A confirmation may instead ask the phone to create a bundle (ConfirmMint): after the approval the phone generates
// some values itself, seals them as a new bundle of a module form, returns that bundle in the result and, with a
// receiver, seals the same values in an envelope.
//
// This file holds the wire types and names only; package confirm has the formats, the checks and the crypto.

// NotifyConfirm is the kind of a confirmation: a value of Manifest.Notify and OutboxItem.Kind. A confirmation is
// always something the person (or their assistant) just asked for, so the person's switch for it never turns one
// away: it only decides whether the phone's lock screen is told (docs/PUSH.md, "Confirmations").
const NotifyConfirm = "confirm"

// Who may approve a confirmation (OutboxItem.Requires).
const (
	// RequiresDevice: only a phone of the person that registered its device keys (docs/PUSH.md, "Device keys"),
	// with Face ID. Required with a bundle.
	RequiresDevice = "device"
	// RequiresAny: such a phone, or the hub's web app with a passkey (a fresh step-up).
	RequiresAny = "any"
)

// Where a sealed field is sealed (SetupField.Seal).
const (
	// SealModule (the default, also when SetupField.Seal is empty): to the module's own key (package sealed); the
	// module opens the value.
	SealModule = "module"
	// SealDevice: to the Secure Enclave key of the person's own phone that fills the form (package confirm). Only a
	// field of a module form may be sealed to the device, and only the iPhone app fills such a form: it seals every
	// such field of one submission, with the submission's text fields bound in, as one bundle. The module stores a
	// bundle it cannot open and names it in a confirmation (ConfirmBundle).
	SealDevice = "device"
)

// States of a confirmation's result (NotifyResult.State), besides ResultNoDevices, ResultExpired, ResultFailed and
// ResultRefused.
const (
	ResultApproved = "approved" // the person approved it (NotifyResult.Confirm says how)
	ResultDenied   = "denied"   // the person denied it
)

// Reasons of a confirmation's ResultDenied, ResultFailed and ResultNoDevices (NotifyResult.Reason).
const (
	// ReasonUntrusted (with ResultDenied): the person declined to trust a receiver the phone did not know yet.
	ReasonUntrusted = "untrusted"
	// ReasonReceiverChanged: the phone has pinned another identity key for this receiver id; it refused (TOFU).
	ReasonReceiverChanged = "receiver_changed"
	// ReasonReceiverKey: the receiver's short-lived key is expired, too long-lived, or not signed by its identity key.
	ReasonReceiverKey = "receiver_key"
	// ReasonOpen: the bundle did not open on the phone (sealed for another module, account, person, form or device
	// key, or damaged).
	ReasonOpen = "open"
	// ReasonMismatch: a value of ConfirmBundle.Expect is not the bundle's bound value; the phone sealed nothing.
	ReasonMismatch = "mismatch"
	// ReasonTooLarge: the envelope would be larger than confirm.EnvelopeMaxPlain.
	ReasonTooLarge = "too_large"
	// ReasonKeyGone (with ResultNoDevices): no device of the person holds the key the bundle is sealed to any more
	// (the phone was removed or reset, or Face ID was enrolled again). The bundle is lost: ask the person to fill the
	// form again.
	ReasonKeyGone = "key_gone"
	// ReasonNoKeys (with ResultNoDevices): the person has no phone that can confirm (no app, or an app too old to
	// register device keys), and the item requires one.
	ReasonNoKeys = "no_keys"
)

// How a decision was made (ConfirmAnswer.Via).
const (
	ViaDevice  = "device"  // a phone, after Face ID; an approval is signed with its device signing key
	ViaPasskey = "passkey" // the web app, with a fresh passkey step-up (RequiresAny only)
	ViaSession = "session" // a denial from any signed-in session of the person (never an approval)
)

// Limits of a confirmation. Text lengths count Unicode characters (code points); the others bytes.
const (
	ConfirmMaxLines        = 6    // OutboxItem.Lines
	ConfirmMaxLine         = 120  // each line, 1..120 characters
	ConfirmLifeMin         = 30   // seconds: ExpiresAt - CreatedAt at least
	ConfirmLifeMax         = 900  // seconds: ExpiresAt - CreatedAt at most
	ConfirmMaxContext      = 1024 // ConfirmBundle.Context, printable ASCII
	ConfirmMaxExpect       = 8    // ConfirmBundle.Expect entries
	ConfirmMaxExpectValue  = 512  // bytes of each Expect value
	ConfirmMaxReceiverName = 40   // ConfirmReceiver.Name, 1..40 characters
	ConfirmMaxShow         = 30   // ConfirmBundle.Show, seconds
	ConfirmMaxPending      = 5    // confirmations open at once per person and module; the next is refused rate_limited
	ConfirmMaxPer10Min     = 6    // confirmations per person and module in 10 minutes; the next is refused rate_limited
	ConfirmUrgentPerHour   = 3    // confirmations per person and module in an hour that break through Focus; the rest are ordinary
	ConfirmAnswerGrace     = 15   // seconds after ExpiresAt the hub still takes an answer decided before ExpiresAt
	ConfirmClockSkew       = 60   // seconds CreatedAt may be ahead of the hub's clock, and ExpiresAt ahead of ConfirmLifeMax
)

// ConfirmBundle names a bundle in a confirmation: what the phone opens after the approval, and what it does with it.
// It needs RequiresDevice; exactly one of Receiver and Show is set. Every string is hashed into the request exactly as
// written (confirm.RequestHash).
type ConfirmBundle struct {
	// Form is the id of the module form whose submission the bundle is.
	Form string `json:"form"`
	// Value is the bundle exactly as the module got it: "dsealed.v2.<kid>.<ciphertext>.<signature>". The hub pushes the
	// confirmation only to the phone that holds the key kid names; the phone verifies the signature with its own bundle
	// key before it opens anything, so keep the string byte for byte (never re-encode it).
	Value string `json:"value"`
	// Expect is optional: text values the bundle must carry bound in, exactly (form field key -> value). On a
	// mismatch the phone opens nothing further and the result is ResultFailed with ReasonMismatch; the sheet shows
	// them as checked.
	Expect map[string]string `json:"expect,omitempty"`
	// Receiver gets the bundle's values in an envelope sealed to its short-lived key.
	Receiver *ConfirmReceiver `json:"receiver,omitempty"`
	// Context is the module's own, with Receiver only: at most ConfirmMaxContext bytes of printable ASCII (0x20-0x7E),
	// e.g. its request id, a target and an expiry. The phone copies it into the envelope unchanged.
	Context string `json:"context,omitempty"`
	// Show, instead of Receiver, is 1..ConfirmMaxShow seconds: the phone shows the opened values on its own screen
	// for that long and returns nothing but the decision.
	Show int `json:"show,omitempty"`
}

// ConfirmReceiver names the receiver of an envelope: a component of the module's own (e.g. a daemon on the person's
// computer) that holds a long-term identity key and makes a short-lived key for each use. Keys are base64url without
// padding of an uncompressed P-256 point (65 bytes, X9.63).
type ConfirmReceiver struct {
	// ID is the module's own id of the receiver, ^[A-Za-z0-9._:-]{1,64}$. The phone pins Identity per (hub, module,
	// ID) the first time the person trusts it; a later different Identity for the same ID is refused. A module that
	// pairs a receiver again with a new identity key gives it a new ID.
	ID string `json:"id"`
	// Name is what the phone shows, 1..ConfirmMaxReceiverName characters, e.g. "Mac (Paseo)".
	Name string `json:"name"`
	// Identity is the receiver's long-term ECDSA P-256 public key.
	Identity string `json:"identity"`
	// Key is the receiver's short-lived P-256 key agreement key, the HPKE recipient of the envelope.
	Key string `json:"key"`
	// KeyExp is when Key expires (its not-after), Unix seconds; the phone refuses an expired key and one valid for
	// more than confirm.MaxReceiverKeyLife from now.
	KeyExp int64 `json:"key_exp"`
	// KeyNonce is optional, ^[A-Za-z0-9._:-]{0,64}$: chosen by the module for this key (e.g. its request id), signed
	// with it, so that the receiver can tell which request a key was made for.
	KeyNonce string `json:"key_nonce,omitempty"`
	// KeySig is Identity's ECDSA P-256 SHA-256 signature, r||s (64 bytes) in base64url without padding, over
	// confirm.ReceiverKeyStatement(hub, module, ID, Key, KeyExp, KeyNonce).
	KeySig string `json:"key_sig"`
}

// ConfirmTrust asks the phone to pin a receiver's identity key, with no values: the module pairs one of its
// receivers. On approval the phone pins Identity per (hub, module, ID), exactly as for a ConfirmReceiver it trusts, so
// a later bundle for that receiver needs no trust step; the answer carries no envelope. A phone that kept the value of
// a form field marked PinsReceiver checks Identity's fingerprint against it (docs/CONTRACT.md, "Pairing a receiver").
// Only phones that registered ConfirmFeatureTrust get such a confirmation.
type ConfirmTrust struct {
	// ID, Name and Identity follow ConfirmReceiver's rules.
	ID       string `json:"id"`
	Name     string `json:"name"`
	Identity string `json:"identity"`
}

// ConfirmFeatureTrust is the feature a phone lists in its device registration ("confirm_features") when it can
// approve a confirmation with Trust.
const ConfirmFeatureTrust = "trust"

// ConfirmFeatureMint is the feature a phone lists in its device registration ("confirm_features") when it can approve
// a confirmation with Mint. Only phones that registered it get such a confirmation.
const ConfirmFeatureMint = "mint"

// ReasonRules (with ResultFailed): the phone cannot make a value under the item's generate rules (the floor, min, max
// or pattern), or the mint breaks the phone's own checks. Nothing was made or sent.
const ReasonRules = "rules"

// ConfirmMint asks the phone to create a bundle of Form instead of opening one: after the approval the phone makes
// every Generate value itself, seals them with Values and Bound bound in as a new bundle of Form, exactly as if the
// person had submitted that form on it, returns the bundle in the result (ConfirmAnswer.Bundle) and, with a Receiver,
// seals the same values in an envelope as for a ConfirmBundle. It needs RequiresDevice, no Bundle and no Trust. Every
// string is hashed into the request exactly as written (confirm.RequestHash). Nothing in it is specific to a module.
type ConfirmMint struct {
	// Form is a manifest form with a field sealed to the device; the new bundle is a bundle of that form.
	Form string `json:"form"`
	// Values are given values of fields of Form sealed to the device, key -> 1..ConfirmMaxMintValue bytes of clean
	// text, at most ConfirmMaxMintValues entries. Never a password (a field whose autocomplete is current-password or
	// new-password): a password is only ever generated. The phone shows each in full.
	Values map[string]string `json:"values,omitempty"`
	// Generate are the fields of Form sealed to the device that the phone makes, key -> how, 1..ConfirmMaxGenerate
	// entries. The phone never shows a generated value.
	Generate map[string]GenerateRule `json:"generate"`
	// Bound are text fields of Form bound into the bundle, key -> 1..ConfirmMaxMintValue bytes of clean text, at most
	// ConfirmMaxMintBound entries.
	Bound map[string]string `json:"bound,omitempty"`
	// Receiver and Context are as ConfirmBundle's: the receiver gets the values in an envelope.
	Receiver *ConfirmReceiver `json:"receiver,omitempty"`
	Context  string           `json:"context,omitempty"`
}

// GenerateRule is how the phone makes one value (confirm.Generate): Length characters of the alphabet Symbols names,
// within the site's Min and Max, with no run of one character longer than MaxConsecutive, matching Pattern. The phone
// never makes fewer than GenerateFloor characters unless Max is lower, and never fewer than GenerateMinLength.
type GenerateRule struct {
	// Length is the length asked for, GenerateMinLength..GenerateMaxLength.
	Length int `json:"length"`
	// Symbols is SymbolsNone, SymbolsBasic or SymbolsExtended.
	Symbols string `json:"symbols"`
	// Min is 0, or 1..GenerateMaxLength: the site's least length.
	Min int `json:"min,omitempty"`
	// Max is 0 (none), or GenerateMinLength..GenerateMaxLength: the site's greatest length; at least Min.
	Max int `json:"max,omitempty"`
	// MaxConsecutive is 0 (none), or 1..9: the longest run of one character the site takes.
	MaxConsecutive int `json:"max_consecutive,omitempty"`
	// Pattern is "", or the site's HTML pattern attribute, at most GenerateMaxPattern bytes of printable ASCII. The
	// phone keeps only candidates that match it whole; it never builds a value from it.
	Pattern string `json:"pattern,omitempty"`
}

// The alphabets of GenerateRule.Symbols (confirm.Generate).
const (
	// SymbolsNone: lower and upper case letters and digits.
	SymbolsNone = "none"
	// SymbolsBasic: as SymbolsNone, with a dash after every six characters ("abcdef-GHijkl-mn0pqr").
	SymbolsBasic = "basic"
	// SymbolsExtended: letters, digits and the symbols !#$%&*+-=?@^_.
	SymbolsExtended = "extended"
)

// Limits of a mint.
const (
	ConfirmMaxMintValues = 8    // ConfirmMint.Values entries
	ConfirmMaxMintBound  = 8    // ConfirmMint.Bound entries
	ConfirmMaxMintValue  = 512  // bytes of each ConfirmMint.Values and Bound value
	ConfirmMaxGenerate   = 2    // ConfirmMint.Generate entries (at least 1)
	GenerateMinLength    = 8    // GenerateRule.Length at least, and the least Max
	GenerateMaxLength    = 64   // GenerateRule.Length, Min and Max at most
	GenerateMaxPattern   = 512  // bytes of GenerateRule.Pattern
	GenerateFloor        = 12   // the phone's least length, unless Max is lower
	GenerateMaxConsec    = 9    // GenerateRule.MaxConsecutive at most
	GenerateMaxTries     = 1000 // candidates the phone draws before it gives up (ReasonRules)
)

// ConfirmAnswer is the decision of a confirmation in its result (NotifyResult.Confirm): with ResultApproved,
// ResultDenied, and a ResultFailed the phone reported. confirm.VerifyAnswer checks a device's signature.
type ConfirmAnswer struct {
	// Via is ViaDevice, ViaPasskey or ViaSession.
	Via string `json:"via"`
	// DecidedAt is when the person decided, Unix milliseconds (the phone's clock for ViaDevice, the hub's otherwise).
	DecidedAt int64 `json:"decided_at"`
	// The rest is for ViaDevice only, and always there on an approval.
	//
	// DeviceKey is the key id (confirm.KID) of the signing key, DevicePub that key (base64url of the 65-byte point).
	// A module that wants to may pin it per person on first sight.
	DeviceKey string `json:"device_key,omitempty"`
	DevicePub string `json:"device_pub,omitempty"`
	// Request is the request hash (confirm.RequestHash) the phone signed, base64url without padding.
	Request string `json:"request,omitempty"`
	// Sig is the signature, r||s in base64url without padding, over confirm.Decision.Statement.
	Sig string `json:"sig,omitempty"`
	// Envelope is the envelope ("fhenv.v1.<kid>.<ciphertext>"), only with ResultApproved and a bundle or a mint with a
	// Receiver. Hand it to the receiver; the module cannot open it.
	Envelope string `json:"envelope,omitempty"`
	// Bundle is the bundle the phone made ("dsealed.v2.…"), only with ResultApproved of an item with Mint: sealed to
	// the approving phone's own key, exactly as a submission of ConfirmMint.Form. Store it as a form's bundle; the
	// signed decision covers it (confirm.Decision).
	Bundle string `json:"bundle,omitempty"`
}
