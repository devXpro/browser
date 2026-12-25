package contract

// Notifications (docs/CONTRACT.md, "Notifications"): a module that declares Manifest.Notify asks the hub to send
// alerts and calls to the devices of the people it serves. The module never calls the hub: it keeps the requests in an
// outbox, the hub pulls them (GET /hub/v1/outbox, POST /hub/v1/outbox/ack), delivers them through the official app
// and reports what became of each one (POST /hub/v1/notify/result).
//
// This file holds the wire types and names only.

// Kinds of a notification: the values of Manifest.Notify and OutboxItem.Kind.
const (
	// NotifyAlert is an ordinary notification: a banner with a title and a text, optionally a link that a tap opens.
	NotifyAlert = "alert"
	// NotifyCall rings the person's phone and watch like a phone call; answering reads the text aloud.
	NotifyCall = "call"
)

// Scopes of the notification endpoints.
const (
	// ScopeOutbox is the scope of GET /hub/v1/outbox and POST /hub/v1/outbox/ack. These calls are about the module as
	// a whole: their identity has clt hub and no acc, sub, name, role or app.
	ScopeOutbox = "outbox"
	// ScopeNotify is the scope of POST /hub/v1/notify/result: clt hub, acc and sub the item's account and person.
	ScopeNotify = "notify"
)

// Paths a module with Manifest.Notify serves.
const (
	PathOutbox       = "/hub/v1/outbox"
	PathOutboxAck    = "/hub/v1/outbox/ack"
	PathNotifyResult = "/hub/v1/notify/result"
)

// Limits of the outbox and of an item. Text lengths count Unicode characters (code points); URL lengths bytes.
const (
	OutboxMaxItems   = 100 // items in one answer of GET /hub/v1/outbox
	OutboxMaxWait    = 25  // seconds GET /hub/v1/outbox may hold the request open when nothing is waiting
	OutboxMaxAck     = 100 // ids in one POST /hub/v1/outbox/ack
	ItemMaxTitle     = 100 // OutboxItem.Title, required
	ItemMaxSubtitle  = 100 // OutboxItem.Subtitle
	ItemMaxBody      = 500 // OutboxItem.Body; the hub may shorten it to fit Apple's push size, ending it with "…"
	ItemMaxSpeech    = 500 // OutboxItem.Speech
	ItemMaxURLBytes  = 1024
	ItemRingDefault  = 45  // seconds a call rings when RingFor is 0
	ItemRingMin      = 15  // RingFor bounds, seconds
	ItemRingMax      = 60  //
	ItemCallLateMax  = 600 // seconds: a call taken later than this after CreatedAt (and no ExpiresAt) ends as expired
	ItemAlertLifeMax = 86400
)

// OutboxItem is one request of a module to notify one person. The module keeps it until the hub acknowledges its id.
//
// ID is the module's idempotency key, ^[A-Za-z0-9._:-]{1,128}$, unique per module for at least 7 days: derive it from
// the module's own state (e.g. the reminder, its run and the attempt), so that a retry after a crash writes the same
// item again; the hub drops an id it has already taken.
type OutboxItem struct {
	ID      string `json:"id"`
	Account string `json:"acc"`    // the account of the person, as in the identities the module received
	Person  string `json:"person"` // the person to notify (an identity's sub)
	Kind    string `json:"kind"`   // NotifyAlert or NotifyCall; must be one of the manifest's Notify
	// Title is the banner's title, or what the ringing screen shows as the caller (the module's name under it). Required.
	Title    string `json:"title"`
	Subtitle string `json:"subtitle,omitempty"` // e.g. who sent a link
	Body     string `json:"body,omitempty"`     // an alert's text; for a call, the default of Speech
	// Speech is what the phone reads aloud when a call is answered (calls only); empty: Title, then Body.
	Speech string `json:"speech,omitempty"`
	// URL is https only (alerts only): a tap on the notification opens it. Without one, a tap opens the module's tab
	// when the module has one, else the app.
	URL string `json:"url,omitempty"`
	// Live names a live session of the module for the same person (alerts only, never with URL; live.go): a tap opens
	// its viewer. The hub checks the id's form; the viewer checks the session when it opens.
	Live *LiveRef `json:"live,omitempty"`
	// Urgent asks for a time-sensitive alert, which breaks through Focus (alerts only).
	Urgent bool `json:"urgent,omitempty"`
	// RingFor is how long a call rings, ItemRingMin..ItemRingMax seconds; 0 means ItemRingDefault (calls only).
	RingFor int `json:"ring_for,omitempty"`
	// ExpiresAt (RFC 3339) is when the item stops being worth delivering. Absent: an alert lives a day, a call
	// ItemCallLateMax seconds after CreatedAt. A call's ExpiresAt bounds when it may start ringing.
	ExpiresAt string `json:"expires_at,omitempty"`
	// CreatedAt (RFC 3339) is when the module made the item; the hub keeps the module's order by it.
	CreatedAt string `json:"created_at"`

	// The fields of a confirmation (Kind NotifyConfirm, confirm.go) only; a confirmation has no Subtitle, Body,
	// Speech, URL, Urgent or RingFor, and its ExpiresAt is required (ConfirmLifeMin..ConfirmLifeMax seconds after
	// CreatedAt). The hub refuses a confirmation whose texts are not clean rather than cleaning them, because the
	// phone signs a hash of exactly what the module wrote (confirm.RequestHash).
	//
	// Lines are the details under the title, 0..ConfirmMaxLines lines of 1..ConfirmMaxLine characters each.
	Lines []string `json:"lines,omitempty"`
	// Code is a short code, ^[A-Z0-9]{4,8}$, that the module also shows where the request was made (the assistant's
	// chat), so the person can tell this confirmation from another. Required.
	Code string `json:"code,omitempty"`
	// Requires is RequiresDevice or RequiresAny. Required.
	Requires string `json:"requires,omitempty"`
	// Bundle is optional: a bundle sealed to the person's device to open after the approval; it needs RequiresDevice.
	Bundle *ConfirmBundle `json:"bundle,omitempty"`
	// Trust is optional: a receiver's identity key for the phone to pin, with no values (a pairing, ConfirmTrust). It
	// needs RequiresDevice and no Bundle.
	Trust *ConfirmTrust `json:"trust,omitempty"`
	// Mint is optional: values for the phone to create and seal as a new bundle (ConfirmMint). It needs
	// RequiresDevice, no Bundle and no Trust.
	Mint *ConfirmMint `json:"mint,omitempty"`
}

// Outbox is the answer of GET /hub/v1/outbox: the items the hub has not acknowledged yet, oldest first, at most
// OutboxMaxItems.
type Outbox struct {
	Items []OutboxItem `json:"items"`
}

// OutboxAck is the body of POST /hub/v1/outbox/ack: ids the hub has stored. The module may forget them.
type OutboxAck struct {
	IDs []string `json:"ids"`
}

// What became of an item (NotifyResult.State). Every state is final; one item gets exactly one result.
const (
	ResultDelivered = "delivered"  // an alert: Apple accepted it for at least one device of the person
	ResultAnswered  = "answered"   // a call: answered on a device (Device names which)
	ResultDeclined  = "declined"   // a call: declined on a device
	ResultMissed    = "missed"     // a call: rang RingFor and nobody answered
	ResultNoDevices = "no_devices" // the person has no device that takes this kind (no app, calls off on all devices)
	ResultOff       = "off"        // the person turned this kind off for the module
	ResultExpired   = "expired"    // the item expired before it could be delivered
	ResultFailed    = "failed"     // every attempt to deliver failed (Apple or the relay refused, or unreachable)
	ResultRefused   = "refused"    // the hub refused the item (Reason says why); it was never sent
)

// Reasons of ResultRefused. A confirmation's ResultFailed and ResultNoDevices have reasons of their own (confirm.go).
const (
	RefusedInvalid     = "invalid"      // the item breaks a rule of OutboxItem
	RefusedKind        = "kind"         // the manifest does not declare the item's kind
	RefusedNotEnabled  = "not_enabled"  // the module is off for the account, or hidden from it
	RefusedPerson      = "person"       // no such active person in the account
	RefusedNoAccess    = "no_access"    // the person may not use the module: the account's owner left them out
	RefusedRateLimited = "rate_limited" // too many items for the person, or for the module
	RefusedDisabled    = "disabled"     // the hub sends no notifications at all (no relay configured)
)

// NotifyResult is the body of POST /hub/v1/notify/result, which the hub sends once per item, with the identity of
// the item's account and person, until the module answers 2xx. Answer 2xx for an id you do not know as well.
type NotifyResult struct {
	ID     string `json:"id"`
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"` // with ResultRefused, and a confirmation's ResultDenied, ResultFailed and ResultNoDevices
	// Device is the kind of device a call was answered or declined on, "iPhone" or "Apple Watch"; never its owner's
	// name for it.
	Device string `json:"device,omitempty"`
	At     string `json:"at"` // RFC 3339: when the state was reached
	// Confirm is the decision of a confirmation: with ResultApproved, ResultDenied, and a ResultFailed the phone
	// reported. Absent for every other kind and state.
	Confirm *ConfirmAnswer `json:"confirm,omitempty"`
}
