// Package worker is main's side of the main ↔ worker protocol (design §2): the worker dials main's WebSocket, main
// sends requests and the worker answers them, sends events and streams binary frames.
//
// This file is main's reading of design §2 in one place. The design fixes the frames, the kinds and the ops; where it
// leaves a detail open, the choice is marked "open in the design" here and in the report, so it can be settled with
// the worker branch in one edit:
//
//   - requests (text)   {"id": 17, "op": "page.click", "args": {...}}; ids count up from 1 (0 is a live frame's)
//   - answers (text)    {"id": 17, "ok": true, "result": {...}} or {"id": 17, "ok": false, "error": {"code", "message"}}
//   - events (text)     {"ev": "page_changed", ...}
//   - binary            [1 byte kind][4 bytes request id, big-endian][payload]
//   - a stream from the worker (profile.get, downloads.get, page.screenshot): main sends the request, the worker sends
//     the chunks under its id, then its answer, whose result carries "size" and "sha256" (hex) of the whole stream
//   - a stream to the worker (profile.put, upload), open in the design: main sends the request first, its args carry
//     "size" and "sha256" (hex) of what follows, then the chunks under its id (KindProfile, or KindFile for upload);
//     the worker answers once it has them all, and may echo "size" and "sha256", which main then checks
package worker

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"time"
)

// Kinds of a binary frame.
const (
	KindLive       byte = 0x01 // a live JPEG frame, request id 0
	KindProfile    byte = 0x02 // a chunk of a profile archive
	KindFile       byte = 0x03 // a chunk of a download (worker → main) or of an upload (main → worker)
	KindScreenshot byte = 0x04 // a screenshot
)

// Ops main sends (design §2).
const (
	OpProfilePut    = "profile.put"
	OpProfileGet    = "profile.get"
	OpSiteClear     = "site.clear"
	OpBrowserLaunch = "browser.launch"
	OpBrowserClose  = "browser.close"
	OpNavigate      = "page.navigate"
	OpBack          = "page.back"
	OpForward       = "page.forward"
	OpReload        = "page.reload"
	OpSnapshot      = "page.snapshot"
	OpScreenshot    = "page.screenshot"
	OpClick         = "page.click"
	OpHover         = "page.hover"
	OpDrag          = "page.drag"
	OpType          = "page.type"
	OpFill          = "page.fill"
	OpSelect        = "page.select"
	OpPress         = "page.press"
	OpScroll        = "page.scroll"
	OpFind          = "page.find"
	OpWait          = "page.wait"
	OpDialog        = "page.dialog"
	OpTabsList      = "tabs.list"
	OpTabsOpen      = "tabs.open"
	OpTabsSelect    = "tabs.select"
	OpTabsClose     = "tabs.close"
	OpDownloadsList = "downloads.list"
	OpDownloadsGet  = "downloads.get"
	OpUpload        = "upload"
	OpLiveStart     = "live.start"
	OpLiveStop      = "live.stop"
	OpLiveKeepalive = "live.keepalive"
	OpInputPointer  = "input.pointer"
	OpInputWheel    = "input.wheel"
	OpInputKey      = "input.key"
	OpInputText     = "input.text"
	OpInputPaste    = "input.paste" // a part of the person's paste in the live view, inserted at once at the caret
	// The fill engine's operations (main's own Vault fills only, never an assistant's tool): Paseo's seven browser
	// calls on the session's tabs, the fill's window and the values' hand-over to the worker's guards. Their answers
	// are not masked by the worker (SR-B L4): nothing of them may reach a tool, a log or an event.
	EnginePrefix     = "engine."
	OpEngineTabs     = "engine.tabs"
	OpEngineNewTab   = "engine.new_tab"
	OpEngineCloseTab = "engine.close_tab"
	OpEngineEvaluate = "engine.evaluate"
	OpEngineReload   = "engine.reload"
	OpEngineSnapshot = "engine.snapshot"
	OpEngineUpload   = "engine.upload"
	OpEngineBegin    = "engine.begin"
	OpEngineEnd      = "engine.end"
	OpEngineProtect  = "engine.protect"
	EventReady       = "ready"
	EventPageChanged = "page_changed"
	EventDialog      = "dialog_opened"
	EventDownStarted = "download_started"
	EventDownDone    = "download_done"
	EventCrashed     = "crashed"
	EventRestarted   = "restarted" // the worker restarted its browser (memory, a crash) and reopened the tabs
	EventStopped     = "stopped"   // the worker closed its browser cleanly (memory): the session ends, saved
	EventFrameRate   = "live_frame_rate"
	EventFocus       = "focus" // the focused field while the person controls the live view (JK)
	EventTap         = "tap"   // where the agent clicked, while the live stream runs: x and y, 0..1 of the frame
)

// Timeouts main enforces (design §2: every op has one, 30 s by default, navigation 45 s).
const (
	DefaultTimeout  = 30 * time.Second
	NavigateTimeout = 45 * time.Second
	StreamTimeout   = 120 * time.Second // a profile or a download, both ways
	MaxWait         = 30 * time.Second  // page.wait's timeout_ms
)

// Timeout is the time main gives op.
func Timeout(op string) time.Duration {
	switch op {
	case OpNavigate, OpBack, OpForward, OpReload, OpTabsOpen, OpBrowserLaunch:
		return NavigateTimeout
	case OpProfilePut, OpProfileGet, OpDownloadsGet, OpUpload:
		return StreamTimeout
	case OpWait:
		return MaxWait + 5*time.Second
	}
	return DefaultTimeout
}

// Sizes (SR2 L6): what main reads from a worker is capped per message, so that a worker that went bad cannot make
// main, which serves every family, hold a lot of memory.
const (
	ChunkSize  = 256 << 10 // the chunks main sends, and the most a stream chunk from the worker may carry
	MaxMessage = 1 << 20   // the largest message main reads: a snapshot's answer, a live frame, a chunk
	MaxEvent   = 64 << 10  // the largest event main takes
	MaxFrame   = 512 << 10 // the largest live frame (P3)
	MaxSpooled = 768 << 20 // the most one worker's streams may hold in their spools at once
	headerSize = 5
)

// Request is a text frame main sends.
type Request struct {
	ID   uint32 `json:"id"`
	Op   string `json:"op"`
	Args any    `json:"args,omitempty"`
}

// Error is a worker's refusal of a request. Its Message may hold page text (a site's error, a URL): never show it to
// an assistant unwrapped, and never log it.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Error is the code only.
func (e *Error) Error() string { return "worker refused the request: " + e.Code }

// CodeCredentialVisible is the worker's refusal of page.screenshot while a value Vault filled shows in the tab: a
// picture would carry it (the snapshot masks it).
const CodeCredentialVisible = "credential_visible" //nolint:gosec // G101: an error code, no credential

// inbound is any text frame of the worker.
type inbound struct {
	ID     *uint32         `json:"id"`
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result"`
	Error  *Error          `json:"error"`
}

// Event is one event of the worker: its name and the whole frame.
type Event struct {
	Name string
	Raw  json.RawMessage
}

// Decode reads the event's fields into v.
func (e Event) Decode(v any) error { return json.Unmarshal(e.Raw, v) }

// PageChanged is a page_changed event as main reads it: every field optional (open in the design).
type PageChanged struct {
	URL   string `json:"url"`
	Title string `json:"title"`
	Tab   *int   `json:"tab"`
}

// Focus is a focus event: the kind of field that has the focus in the live view and its box (0..1 of the frame), or
// Editable false. Never a value nor its length.
type Focus struct {
	Editable bool     `json:"editable"`
	Kind     string   `json:"kind"`
	Mode     string   `json:"mode"`
	Enter    string   `json:"enter"`
	OTP      bool     `json:"otp"`
	X        *float64 `json:"x"`
	Y        *float64 `json:"y"`
	W        *float64 `json:"w"`
	H        *float64 `json:"h"`
}

// Tap is a tap event: where the agent clicked, as fractions of the live frame.
type Tap struct {
	X *float64 `json:"x"`
	Y *float64 `json:"y"`
}

// Pasted is the answer of OpInputPaste: whether an editable field had the focus, the characters it gained, and the
// characters of the part as a field keeps them (line breaks as \n).
type Pasted struct {
	Focused  bool `json:"focused"`
	Inserted int  `json:"inserted"`
	Sent     int  `json:"sent"`
}

// Download is a download as the worker names it in its events and in downloads.list (open in the design).
type Download struct {
	ID    json.RawMessage `json:"id"`
	Name  string          `json:"name"`
	Mime  string          `json:"mime"`
	Size  int64           `json:"size"`
	State string          `json:"state"`
}

// Key is the download's id as a string, whatever JSON type the worker used.
func (d Download) Key() string {
	var s string
	if json.Unmarshal(d.ID, &s) == nil {
		return s
	}
	return string(d.ID)
}

// Frame builds a binary frame.
func Frame(kind byte, id uint32, payload []byte) []byte {
	b := make([]byte, headerSize+len(payload))
	b[0] = kind
	binary.BigEndian.PutUint32(b[1:5], id)
	copy(b[headerSize:], payload)
	return b
}

// ErrFrame is a binary frame shorter than its header.
var ErrFrame = errors.New("worker: a binary frame without its header")

// ParseFrame splits a binary frame.
func ParseFrame(b []byte) (kind byte, id uint32, payload []byte, err error) {
	if len(b) < headerSize {
		return 0, 0, nil, ErrFrame
	}
	return b[0], binary.BigEndian.Uint32(b[1:5]), b[headerSize:], nil
}

// StreamInfo is the size and SHA-256 a stream's answer (or request) carries.
type StreamInfo struct {
	Size   *int64 `json:"size"`
	SHA256 string `json:"sha256"`
}
