package contract

import "regexp"

// Live sessions (docs/CONTRACT.md, "Live sessions"): a module streams a screen, one JPEG frame after another, to one
// person's viewer, and gets that person's pointer, keys and text back. The module asks for a session with the request
// OpLiveCreate (requests.go), bound to one person of one account; the person's viewer opens it at the hub; the hub then
// opens a WebSocket to the module's GET /hub/v1/live/{session} (ScopeLive, the viewer's identity) and relays every
// message both ways, unchanged, within the limits below. One viewer at a time: a new one replaces the old.
//
// This file holds the wire types and names only. Of the module's messages the hub checks only their shape: a text
// message must be exactly one JSON object not of the hub's own type (LiveMsgSession), a frame a JPEG within
// LiveMaxFrameSide; they are the module's and the viewer's, typed here for both.
// The hub's one message to the viewer, LiveSessionInfo, comes first.

// ScopeLive is the scope of the WebSocket GET /hub/v1/live/{session}: clt hub, acc and sub the session's account and
// person (the viewer), name and role the viewer's.
const ScopeLive = "live"

// The ops of a live session (Request.Op).
const (
	// OpLiveCreate starts a session: args LiveCreate; 201 LiveCreated, or 400 LiveErrInvalid, 403 LiveErrNoAccess,
	// 429 LiveErrTooMany with a LiveLimit, 503 LiveErrUnavailable.
	OpLiveCreate = "live.create"
	// OpLiveDelete ends a session: args LiveDelete; 204, also for a session that is unknown or already over. Its
	// viewer, if any, is closed with LiveCloseEnded.
	OpLiveDelete = "live.delete"
)

// PathLive is the WebSocket a module with live sessions serves, as a pattern of net/http's ServeMux:
// mux.Handle("GET "+contract.PathLive, v.Middleware(contract.ScopeLive)(h)), then r.PathValue("session").
const PathLive = "/hub/v1/live/{session}"

// LivePath is PathLive for session id (of the LiveSessionPattern form, so it needs no escaping).
func LivePath(session string) string { return "/hub/v1/live/" + session }

// LiveViewerPath is the hub-relative address of a session's viewer (LiveCreated.Path); the hub's web page and the app's
// deep link map it.
func LiveViewerPath(module, session string) string { return "/live/" + module + "/" + session }

// LiveSessionPattern is the form of a session id: "l-" and 16 lowercase hex digits, made by the hub.
var LiveSessionPattern = regexp.MustCompile(`^l-[0-9a-f]{16}$`)

// Limits of a session and of its messages, enforced by the hub.
const (
	LiveMaxTTL     = 3600 // seconds a session may live, LiveCreate.TTL
	LiveDefaultTTL = 900  // seconds, when LiveCreate.TTL is 0
	LiveMaxTitle   = 100  // characters of LiveCreate.Title
	LivePerPerson  = 4    // open sessions of one module for one person
	LivePerModule  = 64   // open sessions of one module

	LiveMaxBinary    = 512 << 10 // bytes of one binary message (a frame: its type byte and the JPEG)
	LiveMaxText      = 8 << 10   // bytes of one text message, either way
	LiveMaxTextInput = 4 << 10   // bytes of LiveText.Text: the module's to enforce, inside LiveMaxText
	// LiveMaxFrameSide is the widest and tallest a frame's JPEG may say it is, in pixels; the hub drops a frame past it
	// (or one that is no JPEG) before any viewer decodes it.
	LiveMaxFrameSide = 4096

	LiveMaxFPS             = 20      // module to viewer: frames a second
	LiveMaxBytesPerSecond  = 2 << 20 // module to viewer: bytes a second, averaged over LiveBytesWindowSeconds
	LiveBytesWindowSeconds = 5
	LiveMaxTextPerSecond   = 50 // module to viewer: text messages a second, averaged over LiveBytesWindowSeconds
	LiveMaxInputPerSecond  = 60 // viewer to module: messages a second

	LiveIdleSeconds = 120 // no frame and no input this long closes the viewer (LiveCloseLimits, reason "idle")
	LivePingSeconds = 25  // the hub pings the viewer this often
)

// Close codes of a viewer's WebSocket. LiveCloseEnded is also a viewer of the person's own session that came after its
// OpLiveDelete (the hub remembers it until its expires_at); LiveCloseUnknown never means someone else's to a viewer.
const (
	LiveCloseEnded       = 4000 // ended by the module (OpLiveDelete, or a normal close of the module's WebSocket)
	LiveCloseExpired     = 4001 // the session reached its expires_at
	LiveCloseReplaced    = 4002 // another viewer opened the session
	LiveCloseAccess      = 4003 // the person may no longer use the module, or their sign-in ended
	LiveCloseUnknown     = 4004 // no such session for this person
	LiveCloseLimits      = 4008 // a limit was broken: a message too big, a flood, or idle (reason "idle")
	LiveCloseUnavailable = 4009 // the module cannot be reached, or dropped its WebSocket
)

// Errors of OpLiveCreate (RequestResult.Error).
const (
	LiveErrInvalid     = "invalid"     // 400: args that break a rule of LiveCreate
	LiveErrNoAccess    = "no_access"   // 403: the module is off for the account, or the person may not use it
	LiveErrTooMany     = "too_many"    // 429: LivePerPerson or LivePerModule open sessions already (LiveLimit says which)
	LiveErrUnavailable = "unavailable" // 503: the hub could not store the session now
)

// LiveCreate is the args of OpLiveCreate.
type LiveCreate struct {
	Account string `json:"account"` // the account of the person, as in the identities the module received
	Person  string `json:"person"`  // the person the session is for (an identity's sub): its only viewer
	// TTL is the session's life in seconds, 1..LiveMaxTTL; 0 means LiveDefaultTTL.
	TTL int `json:"ttl_s,omitempty"`
	// Title says what the session is for, at most LiveMaxTitle characters (the hub cleans control characters out).
	Title string `json:"title,omitempty"`
}

// LiveCreated is the result of OpLiveCreate.
type LiveCreated struct {
	Session   string `json:"session"`    // the id, LiveSessionPattern
	ExpiresAt string `json:"expires_at"` // RFC 3339, UTC: the hard end
	Path      string `json:"path"`       // LiveViewerPath: where the person opens it
}

// LiveDelete is the args of OpLiveDelete.
type LiveDelete struct {
	Session string `json:"session"`
}

// LiveLimit is the result of a 429 LiveErrTooMany: the limit that was reached, LivePerPerson or LivePerModule.
type LiveLimit struct {
	Limit int `json:"limit"`
}

// LiveRef is the live field of an alert item (OutboxItem.Live): a tap opens that session of the item's module.
type LiveRef struct {
	Session string `json:"session"`
}

// LiveFrame is the type byte of a binary message from the module: one full JPEG frame follows it.
const LiveFrame byte = 0x01

// The "t" of a text message (LiveMessage.T). meta, state and focus go from the module to the viewer, session from the
// hub to the viewer, the others from the viewer to the module.
const (
	LiveMsgMeta    = "meta"
	LiveMsgState   = "state"
	LiveMsgFocus   = "focus" // optional: the page's focused field, so a phone raises its keyboard (LiveFocus)
	LiveMsgPointer = "pointer"
	LiveMsgWheel   = "wheel"
	LiveMsgKey     = "key"
	LiveMsgText    = "text"
	LiveMsgDone    = "done"
	LiveMsgTake    = "take" // the person wants control of a screen in watch (LiveStateWatching)
	LiveMsgHello   = "hello"
	// LiveMsgSession is the hub's own: the first message a viewer gets (LiveSessionInfo). The hub drops a message of
	// the module with this type.
	LiveMsgSession = "session"
)

// The values of LiveState.State.
const (
	LiveStateLive    = "live"    // frames are coming
	LiveStateWaiting = "waiting" // nothing to show yet (the page loads)
	// LiveStateWatching is watch: the person only looks, the viewer sends no input and offers LiveMsgTake. The module
	// re-sends its latest frame at least every 60 s meanwhile, within LiveIdleSeconds.
	LiveStateWatching = "watching"
	LiveStateDone     = "done"  // the module has what it needed; the viewer may close
	LiveStateEnded    = "ended" // the module ends the session
)

// The values of LiveState.Reason the viewers know: tokens, never shown as they are. Any other is shown as none.
const (
	LiveReasonIdle    = "idle"    // of LiveStateEnded: the module ended the screen because nobody used it
	LiveReasonHandoff = "handoff" // of LiveStateLive: the module switched a screen in watch to control (a hand-off)
	// LiveReasonMemory and LiveReasonCrash, of LiveStateLive, LiveStateWaiting or LiveStateWatching: what is behind the
	// screen restarted, because a page used too much memory or after a crash, and the screen goes on. The viewers
	// show a line of their own until the person acts or the next state comes.
	LiveReasonMemory = "memory"
	LiveReasonCrash  = "crash"
)

// LiveMessage is the part every text message has: read it first to know which type the rest is.
type LiveMessage struct {
	T string `json:"t"`
}

// LiveSessionInfo (hub to viewer) is the first message of every viewer's connection: Title is the session's
// LiveCreate.Title as the hub stored it, cleaned ("" when there is none). The viewer draws it as plain text in its
// words card, with no words of its own around it: the module writes whose words they are into the title.
type LiveSessionInfo struct {
	T     string `json:"t"` // LiveMsgSession
	Title string `json:"title"`
}

// LiveMeta (module to viewer) is sent on connect and on every change: the frame's size in pixels, a title and the
// page's address.
type LiveMeta struct {
	T     string `json:"t"` // LiveMsgMeta
	W     int    `json:"w"`
	H     int    `json:"h"`
	Title string `json:"title,omitempty"`
	URL   string `json:"url,omitempty"`
}

// LiveState (module to viewer) is the session's state, LiveStateLive, LiveStateWaiting, LiveStateWatching,
// LiveStateDone or LiveStateEnded, with an optional reason (a token: LiveReasonIdle, LiveReasonHandoff,
// LiveReasonMemory, LiveReasonCrash).
type LiveState struct {
	T      string `json:"t"` // LiveMsgState
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

// The values of LiveFocus.Kind. A viewer takes any other kind as LiveFocusOther.
const (
	LiveFocusText     = "text"
	LiveFocusEmail    = "email"
	LiveFocusPassword = "password"
	LiveFocusNumber   = "number"
	LiveFocusTel      = "tel"
	LiveFocusURL      = "url"
	LiveFocusSearch   = "search"
	LiveFocusTextarea = "textarea"
	LiveFocusOther    = "other" // contenteditable, a custom widget
)

// LiveFocus (module to viewer, optional) is the page's focused field, sent on a change only, never in watch: a phone's
// viewer raises its keyboard with matching traits while Editable, and lowers it on {"t":"focus","editable":false}.
// Kind is a LiveFocus… value; Mode the field's inputmode, Enter its enterkeyhint, OTP an autocomplete="one-time-code";
// X, Y, W and H its rectangle normalised 0..1 over the frame, so the viewer keeps it above the keyboard. Never the
// field's value nor its length.
type LiveFocus struct {
	T        string  `json:"t"` // LiveMsgFocus
	Editable bool    `json:"editable"`
	Kind     string  `json:"kind,omitempty"`
	Mode     string  `json:"mode,omitempty"`
	Enter    string  `json:"enter,omitempty"`
	OTP      bool    `json:"otp,omitempty"`
	X        float64 `json:"x,omitempty"`
	Y        float64 `json:"y,omitempty"`
	W        float64 `json:"w,omitempty"`
	H        float64 `json:"h,omitempty"`
}

// LivePointer (viewer to module) is a pointer event: phase "down", "move" or "up", at X and Y normalised 0..1 over the
// frame, with button "left" or "right".
type LivePointer struct {
	T      string  `json:"t"` // LiveMsgPointer
	Phase  string  `json:"phase"`
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Button string  `json:"button,omitempty"`
}

// LiveWheelNotch is the wheel delta of one notch of a real mouse wheel, in pixels: a viewer's scroll control sends one
// LiveWheel per notch (DX or DY ±LiveWheelNotch) at a human cadence, tens of milliseconds apart, never a burst.
const LiveWheelNotch = 100

// LiveWheel (viewer to module) scrolls by DX and DY pixels at X and Y (0..1).
type LiveWheel struct {
	T  string  `json:"t"` // LiveMsgWheel
	X  float64 `json:"x"`
	Y  float64 `json:"y"`
	DX float64 `json:"dx"`
	DY float64 `json:"dy"`
}

// LiveKey (viewer to module) is a key going "down" or "up": Key and Code as a browser's KeyboardEvent names them, with
// the modifiers held ("shift", "ctrl", "alt", "meta").
type LiveKey struct {
	T     string   `json:"t"` // LiveMsgKey
	Phase string   `json:"phase"`
	Key   string   `json:"key"`
	Code  string   `json:"code,omitempty"`
	Mods  []string `json:"mods,omitempty"`
}

// LiveText (viewer to module) is text to type as it is, at most LiveMaxTextInput bytes.
type LiveText struct {
	T    string `json:"t"` // LiveMsgText
	Text string `json:"text"`
}

// LiveDone (viewer to module): the person is finished (the captcha is solved, the code typed, the payment made).
type LiveDone struct {
	T string `json:"t"` // LiveMsgDone
}

// LiveTake (viewer to module): the person wants control of a screen in watch. A module that supports it pauses its own
// work on the page and sends LiveStateLive; one that doesn't ignores it.
type LiveTake struct {
	T string `json:"t"` // LiveMsgTake
}

// LiveHello (viewer to module, optional) is the viewer's size and pixel scale, so the module may adapt its frames.
type LiveHello struct {
	T     string  `json:"t"` // LiveMsgHello
	W     int     `json:"w"`
	H     int     `json:"h"`
	Scale float64 `json:"scale,omitempty"`
}
