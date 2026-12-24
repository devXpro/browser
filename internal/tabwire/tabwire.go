// Package tabwire holds the tab's wire types as Family Hub v1.18.0 defines them (family-hub docs/CONTRACT.md,
// "Tabs"): the attention card, section search, phone variants, the qr and steps blocks, mono facts, and the copy, url
// and live action kinds. The vendored pkg/contract (v1.16.0) does not have them yet; once the module requires the hub
// that does, these types give way to contract's, field for field. Unchanged types are contract's own.
package tabwire

import (
	"regexp"

	"github.com/devXpro/family-hub/pkg/contract"
)

// Limits added in v1.18.0. Text lengths count characters (code points) unless bytes are said.
const (
	TabMaxSearch  = 40   // TabSection.Search's placeholder
	TabMaxCopy    = 2048 // TabAction.Copy
	TabMaxQRText  = 256  // a qr block's Text, bytes of UTF-8
	TabMaxCaption = 64   // a qr block's Caption
	TabMaxSteps   = 10   // a steps block's Steps
	TabMaxStep    = 300  // one step
)

// Types of a TabBlock added in v1.18.0.
const (
	BlockQR    = "qr"
	BlockSteps = "steps"
)

// LivePattern is a live session id, the only value TabAction.Live and TabActionResult.Live take.
var LivePattern = regexp.MustCompile(`^l-[0-9a-f]{16}$`)

// TabDocument is contract.TabDocument with Attention, and sections and actions of v1.18.0.
type TabDocument struct {
	Version      int                `json:"version"`
	Title        string             `json:"title,omitempty"`
	Attention    *TabAttention      `json:"attention,omitempty"`
	Sections     []TabSection       `json:"sections"`
	Empty        *contract.TabEmpty `json:"empty,omitempty"`
	RefreshAfter int                `json:"refresh_after,omitempty"`
	Actions      []TabAction        `json:"actions,omitempty"`
}

// TabAttention is the one card drawn above the sections under the hub's «Ждёт вас». When its title quotes words that
// are not the module's own, the subtitle says whose they are.
type TabAttention struct {
	Title    string    `json:"title"`
	Subtitle string    `json:"subtitle,omitempty"`
	Tone     string    `json:"tone,omitempty"` // warning (also empty) or danger
	Action   TabAction `json:"action"`
}

// TabSection is contract.TabSection with Search and Phone.
type TabSection struct {
	ID      string   `json:"id"`
	Title   string   `json:"title,omitempty"`
	Footer  string   `json:"footer,omitempty"`
	Rows    []TabRow `json:"rows"`
	Preview int      `json:"preview,omitempty"`
	// Search is the section search's placeholder; empty: no search. (The hub also takes true, which this module
	// never sends.)
	Search string           `json:"search,omitempty"`
	Phone  *TabSectionPhone `json:"phone,omitempty"`
}

// TabSectionPhone is what a phone shows instead.
type TabSectionPhone struct {
	Footer string `json:"footer,omitempty"`
}

// TabRow is contract.TabRow with v1.18.0's actions.
type TabRow struct {
	ID       string               `json:"id"`
	Title    string               `json:"title"`
	Subtitle string               `json:"subtitle,omitempty"`
	Detail   string               `json:"detail,omitempty"`
	Emoji    string               `json:"emoji,omitempty"`
	Lead     *contract.TabLead    `json:"lead,omitempty"`
	Badge    *contract.TabBadge   `json:"badge,omitempty"`
	People   []contract.TabPerson `json:"people,omitempty"`
	Page     bool                 `json:"page,omitempty"`
	URL      string               `json:"url,omitempty"`
	Actions  []TabAction          `json:"actions,omitempty"`
	Tap      string               `json:"tap,omitempty"`
}

// TabAction is contract.TabAction with the kinds Copy, URL and Live: at most one of Form, Copy, URL and Live, and
// none of the three with Confirm. The hub's apps handle the three without a request to the module.
type TabAction struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Style   string `json:"style,omitempty"`
	Confirm string `json:"confirm,omitempty"`
	Form    string `json:"form,omitempty"`
	Icon    string `json:"icon,omitempty"`
	Copy    string `json:"copy,omitempty"` // copied to the clipboard
	URL     string `json:"url,omitempty"`  // opened (https)
	Live    string `json:"live,omitempty"` // this module's live session, opened in the hub's viewer
}

// Plain reports whether a tap posts the action to the module (no form, copy, url or live).
func (a TabAction) Plain() bool { return a.Form == "" && a.Copy == "" && a.URL == "" && a.Live == "" }

// TabActionResult is contract.TabActionResult with Live: the app opens that live session's viewer instead of
// showing Toast.
type TabActionResult struct {
	Document *TabDocument `json:"document,omitempty"`
	Toast    string       `json:"toast,omitempty"`
	Confirm  string       `json:"confirm,omitempty"`
	Live     string       `json:"live,omitempty"`
}

// TabPage is contract.TabPage with v1.18.0's blocks and actions.
type TabPage struct {
	Version  int                `json:"version"`
	Emoji    string             `json:"emoji,omitempty"`
	Lead     *contract.TabLead  `json:"lead,omitempty"`
	Title    string             `json:"title"`
	Subtitle string             `json:"subtitle,omitempty"`
	Badge    *contract.TabBadge `json:"badge,omitempty"`
	Blocks   []TabBlock         `json:"blocks,omitempty"`
	Actions  []TabAction        `json:"actions,omitempty"`
	Edit     *TabAction         `json:"edit,omitempty"`
}

// TabBlock is contract.TabBlock with the qr and steps blocks and mono facts.
type TabBlock struct {
	Type    string               `json:"type"`
	Title   string               `json:"title,omitempty"`
	Text    string               `json:"text,omitempty"`
	Facts   []TabFact            `json:"facts,omitempty"`
	People  []contract.TabPerson `json:"people,omitempty"`
	Caption string               `json:"caption,omitempty"` // qr: the code a person reads, in mono
	Steps   []string             `json:"steps,omitempty"`
	Phone   *TabBlockPhone       `json:"phone,omitempty"`
}

// TabBlockPhone is what a phone shows instead.
type TabBlockPhone struct {
	Steps []string `json:"steps,omitempty"`
}

// TabFact is contract.TabFact with Mono.
type TabFact struct {
	Label string `json:"label"`
	Value string `json:"value"`
	Mono  bool   `json:"mono,omitempty"`
}
