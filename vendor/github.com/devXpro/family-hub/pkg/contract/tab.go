package contract

// Tabs (docs/CONTRACT.md, "Tabs"): a module that declares Manifest.Tab gets a tab of its own in the hub's web app and
// in the official iPhone app, before the hub's own tabs. The hub asks the module for a TabDocument for the person who
// opens the tab (GET /hub/v1/tab) and renders it with its own components; a row's action goes back to the module
// (POST /hub/v1/tab/action). The module describes, the hub draws: no HTML, no script, no images but emoji.
//
// This file holds the wire types and names only.

// ScopeTab is the scope of GET /hub/v1/tab and POST /hub/v1/tab/action: clt hub, acc, sub, name and role of the
// person who looks at the tab.
const ScopeTab = "tab"

// Paths a module with Manifest.Tab serves.
const (
	PathTab       = "/hub/v1/tab"
	PathTabAction = "/hub/v1/tab/action"
	// PathTabPage is GET /hub/v1/tab/page?section=<id>&row=<id>: the own page of a row that has TabRow.Page, scope
	// ScopeTab, answered with a TabPage, or 404 {"error":"gone","message":"..."} when the row is gone for the person.
	PathTabPage = "/hub/v1/tab/page"
)

// TabDocumentVersion is the only TabDocument.Version this contract knows.
const TabDocumentVersion = 1

// Limits of the tab. Text lengths count Unicode characters (code points); URL lengths bytes.
const (
	TabMaxTitle         = 20 // Tab.Title, per language
	TabMaxDocumentBytes = 256 << 10
	TabMaxSections      = 20
	TabMaxRows          = 500 // over all sections
	TabMaxActions       = 4   // per row
	TabMaxDocActions    = 2   // TabDocument.Actions: the buttons of the whole screen
	TabMaxIDLen         = 128 // section, row and action ids: ^[A-Za-z0-9._:-]{1,128}$
	TabMaxText          = 200 // TabDocument.Title, TabSection.Title, TabRow.Title, TabEmpty.Title
	TabMaxSubtitle      = 300 // TabRow.Subtitle, TabEmpty.Text
	TabMaxFooter        = 500 // TabSection.Footer
	TabMaxDetail        = 60  // TabRow.Detail
	TabMaxBadge         = 24  // TabBadge.Text
	TabMaxActionTitle   = 24  // TabAction.Title
	TabMaxConfirm       = 200 // TabAction.Confirm
	TabMaxToast         = 200 // TabActionResult.Toast
	TabMaxURLBytes      = 2048
	TabRefreshMin       = 15   // TabDocument.RefreshAfter bounds, seconds
	TabRefreshMax       = 3600 //
	TabMaxPeople        = 8    // TabRow.People and a BlockPeople block, each
	TabMaxPersonName    = 40   // TabPerson.Name
	TabMaxBlocks        = 12   // TabPage.Blocks
	TabMaxBlockText     = 4000 // a BlockText block's Text
	TabMaxFacts         = 20   // a BlockFacts block's Facts
	TabMaxFactLabel     = 60   // TabFact.Label
	TabMaxFactValue     = 200  // TabFact.Value
	TabMaxMonogram      = 2    // TabLead.Monogram, graphemes
	TabMaxLeadKey       = 128  // TabLead.Key
)

// Tab is the manifest's tab: its label and its icon.
type Tab struct {
	// Title is language code ("en", "ru", "pt-BR") -> the tab's label, at most TabMaxTitle characters. "en" is
	// required; the hub shows the person's language when present, else English.
	Title map[string]string `yaml:"title" json:"title"`
	// Icon names one of TabIcons. Tab bars draw symbols in the system's tint, so a module's colour icon.png does not
	// fit there; the module's tile keeps its icon.png everywhere else.
	Icon string `yaml:"icon" json:"icon"`
}

// TabIcon is how the web app (lucide) and the iPhone app (SF Symbols) draw a tab icon.
type TabIcon struct {
	SFSymbol string `json:"sf_symbol"`
	Lucide   string `json:"lucide"`
	// Status marks a status symbol (done, failed, ...): as a TabLead it is drawn bare, filled, in its tone, with no
	// tile. Every other icon is an object or a verb, drawn on the neutral tile.
	Status bool `json:"status,omitempty"`
}

// TabIcons are the icons a tab, an action and a TabLead may name. The web app and the iPhone app each map every name,
// and their tests check their maps against this one (docs/snippets/tab-icons.json, written from it).
var TabIcons = map[string]TabIcon{
	"airplane":   {SFSymbol: "airplane", Lucide: "Plane"},
	"alarm":      {SFSymbol: "alarm", Lucide: "AlarmClock"},
	"banknote":   {SFSymbol: "banknote", Lucide: "Banknote"},
	"bell":       {SFSymbol: "bell", Lucide: "Bell"},
	"bolt":       {SFSymbol: "bolt", Lucide: "Zap"},
	"book":       {SFSymbol: "book", Lucide: "BookOpen"},
	"calendar":   {SFSymbol: "calendar", Lucide: "Calendar"},
	"car":        {SFSymbol: "car", Lucide: "Car"},
	"cart":       {SFSymbol: "cart", Lucide: "ShoppingCart"},
	"chart":      {SFSymbol: "chart.bar", Lucide: "ChartColumn"},
	"checklist":  {SFSymbol: "checklist", Lucide: "ListChecks"},
	"clock":      {SFSymbol: "clock", Lucide: "Clock"},
	"creditcard": {SFSymbol: "creditcard", Lucide: "CreditCard"},
	"doc":        {SFSymbol: "doc.text", Lucide: "FileText"},
	"dumbbell":   {SFSymbol: "dumbbell", Lucide: "Dumbbell"},
	"folder":     {SFSymbol: "folder", Lucide: "Folder"},
	"fork":       {SFSymbol: "fork.knife", Lucide: "Utensils"},
	"gear":       {SFSymbol: "gearshape", Lucide: "Settings"},
	"heart":      {SFSymbol: "heart", Lucide: "Heart"},
	"house":      {SFSymbol: "house", Lucide: "House"},
	"leaf":       {SFSymbol: "leaf", Lucide: "Leaf"},
	"list":       {SFSymbol: "list.bullet", Lucide: "List"},
	"mail":       {SFSymbol: "envelope", Lucide: "Mail"},
	"map":        {SFSymbol: "map", Lucide: "Map"},
	"message":    {SFSymbol: "message", Lucide: "MessageSquare"},
	"pawprint":   {SFSymbol: "pawprint", Lucide: "PawPrint"},
	"people":     {SFSymbol: "person.2", Lucide: "Users"},
	"person":     {SFSymbol: "person", Lucide: "User"},
	"phone":      {SFSymbol: "phone", Lucide: "Phone"},
	"photo":      {SFSymbol: "photo", Lucide: "Image"},
	"pill":       {SFSymbol: "pills", Lucide: "Pill"},
	"plus":       {SFSymbol: "plus", Lucide: "Plus"},
	"school":     {SFSymbol: "graduationcap", Lucide: "GraduationCap"},
	"star":       {SFSymbol: "star", Lucide: "Star"},
	"wallet":     {SFSymbol: "wallet.bifold", Lucide: "Wallet"},

	// Status symbols.
	"done":      {SFSymbol: "checkmark.circle.fill", Lucide: "CircleCheck", Status: true},
	"failed":    {SFSymbol: "xmark.circle.fill", Lucide: "CircleX", Status: true},
	"skipped":   {SFSymbol: "minus.circle.fill", Lucide: "CircleMinus", Status: true},
	"attention": {SFSymbol: "exclamationmark.triangle.fill", Lucide: "TriangleAlert", Status: true},
	"waiting":   {SFSymbol: "hourglass.circle.fill", Lucide: "Hourglass", Status: true},

	// Objects and verbs, e.g. for leads and action icons.
	"laptop":     {SFSymbol: "laptopcomputer", Lucide: "Laptop"},
	"server":     {SFSymbol: "server.rack", Lucide: "Server"},
	"link":       {SFSymbol: "link", Lucide: "Link"},
	"key":        {SFSymbol: "key", Lucide: "KeyRound"},
	"faceid":     {SFSymbol: "faceid", Lucide: "ScanFace"},
	"pencil":     {SFSymbol: "pencil", Lucide: "Pencil"},
	"trash":      {SFSymbol: "trash", Lucide: "Trash2"},
	"eye":        {SFSymbol: "eye", Lucide: "Eye"},
	"checkmark":  {SFSymbol: "checkmark", Lucide: "Check"},
	"pause":      {SFSymbol: "pause", Lucide: "Pause"},
	"play":       {SFSymbol: "play", Lucide: "Play"},
	"pin":        {SFSymbol: "pin", Lucide: "Pin"},
	"qrcode":     {SFSymbol: "qrcode.viewfinder", Lucide: "ScanQrCode"},
	"reset":      {SFSymbol: "arrow.counterclockwise", Lucide: "RotateCcw"},
	"disconnect": {SFSymbol: "xmark.circle", Lucide: "CircleX"},
}

// Tones of a TabBadge.
const (
	ToneNeutral = "neutral"
	ToneAccent  = "accent"
	ToneSuccess = "success"
	ToneWarning = "warning"
	ToneDanger  = "danger"
)

// Styles of a TabAction.
const (
	ActionDefault     = "default"
	ActionDestructive = "destructive"
)

// TabDocument is the answer of GET /hub/v1/tab: what the tab shows to the person of the identity, in the language of
// the request's Accept-Language (one tag, the language the person reads the hub in). Every text is plain text: the
// hub never interprets markup in it. Unknown fields are ignored, so a module may send fields a newer hub knows.
type TabDocument struct {
	Version  int          `json:"version"`         // TabDocumentVersion
	Title    string       `json:"title,omitempty"` // the page's large title; empty: the tab's label
	Sections []TabSection `json:"sections"`
	// Empty is shown when no section has a row; without it the hub shows its own empty state.
	Empty *TabEmpty `json:"empty,omitempty"`
	// RefreshAfter asks the hub's apps to load the tab again after this many seconds while it is on screen
	// (TabRefreshMin..TabRefreshMax); 0: only when the person opens it or pulls to refresh.
	RefreshAfter int `json:"refresh_after,omitempty"`
	// Actions are the buttons of the whole screen (e.g. "Add"), drawn in its header; at most TabMaxDocActions. The hub
	// posts one with an empty section and row (TabActionRequest). Hubs and apps that predate them show none.
	Actions []TabAction `json:"actions,omitempty"`
}

// TabSection is a group of rows, drawn as a card of a grouped list.
type TabSection struct {
	ID     string   `json:"id"`
	Title  string   `json:"title,omitempty"`
	Footer string   `json:"footer,omitempty"`
	Rows   []TabRow `json:"rows"`
	// Preview, 0..TabMaxRows, asks the apps to draw only the first Preview rows and then a "Show all (N)" row that
	// opens the section's own page (all rows, with a local search), when the section has more than Preview+1 rows.
	// 0: every row, as before.
	Preview int `json:"preview,omitempty"`
}

// TabRow is one row of a section.
type TabRow struct {
	ID       string    `json:"id"`
	Title    string    `json:"title"`
	Subtitle string    `json:"subtitle,omitempty"` // a second line, e.g. "every day at 9:00"
	Detail   string    `json:"detail,omitempty"`   // short trailing text, e.g. "in 2 h"
	Emoji    string    `json:"emoji,omitempty"`    // one emoji (one grapheme) before the title
	Lead     *TabLead  `json:"lead,omitempty"`     // a symbol or monogram drawn instead of Emoji (old apps: Emoji)
	Badge    *TabBadge `json:"badge,omitempty"`
	// People are the people the row is about, at most TabMaxPeople, ids unique within the row; the apps draw them as
	// chips at the trailing edge of the row.
	People []TabPerson `json:"people,omitempty"`
	// Page says the row has a page of its own (GET /hub/v1/tab/page): a tap opens it. With both Page and URL, the page
	// wins.
	Page bool `json:"page,omitempty"`
	// URL is https only: a tap opens it, after the hub has shown its host and the person confirmed.
	URL string `json:"url,omitempty"`
	// Actions are what the person can do with the row (swipe and menu in the app, a menu on the web).
	Actions []TabAction `json:"actions,omitempty"`
	// Tap names one of Actions: a tap on the row runs it (its form opens, or its Confirm is asked first). Not with
	// Page or URL. A row whose lead has tone ToneAccent and that has Tap is an action row: its title is drawn in the
	// accent colour.
	Tap string `json:"tap,omitempty"`
}

// TabLead is drawn in a row's (and a page's) leading slot, in place of an emoji: a TabIcons symbol in a tone, or a
// monogram. Exactly one of Symbol and Monogram.
type TabLead struct {
	Symbol   string `json:"symbol,omitempty"`   // a TabIcons name; a TabIcon with Status is drawn bare, else on a tile
	Tone     string `json:"tone,omitempty"`     // a Tone*; empty: neutral
	Monogram string `json:"monogram,omitempty"` // 1..TabMaxMonogram graphemes, letters or digits; the apps upper-case it
	// Key is the monogram's colour key, at most TabMaxLeadKey characters: the colour is
	// PeoplePalette[PersonColorIndex(Key)]. Empty: the row's id (on a page, the page's row).
	Key string `json:"key,omitempty"`
}

// TabBadge is a short label in a tone, after the title.
type TabBadge struct {
	Text string `json:"text"`
	Tone string `json:"tone,omitempty"` // a Tone*; empty: ToneNeutral
}

// TabAction is one action of a row or of the whole document. Confirm, when set, is asked first (an action sheet with
// Style's button).
type TabAction struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Style   string `json:"style,omitempty"` // ActionDefault (also when empty) or ActionDestructive
	Confirm string `json:"confirm,omitempty"`
	// Form names one of the manifest's Forms. The hub's apps open that form instead of posting the action, and submit
	// it to POST /hub/v1/forms/{form} with this action's section, row and id. An action with a form has no Confirm.
	// A client that predates forms posts the action instead: refuse it with a message such as "Update the app".
	Form string `json:"form,omitempty"`
	// Icon names one of TabIcons. A document action (TabDocument.Actions) with an icon is drawn as a round icon button
	// in the header, its Title as the accessibility label; without one, as before.
	Icon string `json:"icon,omitempty"`
}

// TabEmpty is the empty state of the tab.
type TabEmpty struct {
	Title string `json:"title"`
	Text  string `json:"text,omitempty"`
}

// TabActionRequest is the body of POST /hub/v1/tab/action: the person of the identity chose an action of a row of the
// document they were shown, or, with Section and Row both empty, an action of the whole document
// (TabDocument.Actions). The module checks that the row and the action still exist for that person.
// ValidTabActionRequest is the shape the hub lets through.
type TabActionRequest struct {
	Section string `json:"section"`
	Row     string `json:"row"`
	Action  string `json:"action"`
}

// TabActionResult is the 200 answer of POST /hub/v1/tab/action and of POST /hub/v1/forms/{form}: the tab as it is now
// (the hub shows it in place of the old one; absent: the hub loads the tab again) and an optional short
// confirmation. A refusal of a tab action is a 4xx with
// {"error":"<code>","message":"<a sentence for the person>"}; the hub shows the message.
type TabActionResult struct {
	Document *TabDocument `json:"document,omitempty"`
	Toast    string       `json:"toast,omitempty"`
	// Confirm is the id (^[A-Za-z0-9._:-]{1,128}$) of a KindConfirm outbox item this action or form submission just
	// wrote for the same account and person. The hub passes it on to its apps only once it holds that open
	// confirmation for this module and person (it waits a few seconds for the outbox), else it drops it; the iPhone app
	// then opens the confirmation in place instead of showing Toast. Keep Toast for apps that predate it.
	Confirm string `json:"confirm,omitempty"`
}

// TabPerson is a person a row (or a page) is about, e.g. whom a reminder is for.
type TabPerson struct {
	ID      string `json:"id"`                // stable per person within the account (the module's own id); colours key on it
	Name    string `json:"name"`              // 1..TabMaxPersonName characters, e.g. "Alice" or the viewer's own word "You"
	Initial string `json:"initial,omitempty"` // one grapheme; empty: the first grapheme of Name, upper-cased
	Me      bool   `json:"me,omitempty"`      // the viewer: the apps may order it first
	// Color is set by the hub, never by the module (a module's value is dropped): the PeoplePalette index of the
	// person in the family's order (FamilyColorIndex). Absent for a person who is not in the family; the apps then use
	// PersonColorIndex(ID).
	Color *int `json:"color,omitempty"`
}

// TabPage is the answer of GET /hub/v1/tab/page: one row's own screen.
type TabPage struct {
	Version  int         `json:"version"`            // TabDocumentVersion
	Emoji    string      `json:"emoji,omitempty"`    // shown on a tile left of the title
	Lead     *TabLead    `json:"lead,omitempty"`     // as TabRow.Lead: drawn on the page's header tile instead of Emoji
	Title    string      `json:"title"`              // at most TabMaxText characters
	Subtitle string      `json:"subtitle,omitempty"` // under the title; at most TabMaxSubtitle
	Badge    *TabBadge   `json:"badge,omitempty"`    // before the subtitle
	Blocks   []TabBlock  `json:"blocks,omitempty"`   // at most TabMaxBlocks, drawn in order, each a titled card
	Actions  []TabAction `json:"actions,omitempty"`  // at most TabMaxActions; their ids differ from Edit's
	Edit     *TabAction  `json:"edit,omitempty"`     // shown as "Edit" at the top right; must have a Form
}

// TabBlock is one card of a TabPage.
type TabBlock struct {
	Type   string      `json:"type"`             // BlockText, BlockFacts or BlockPeople; an unknown type is skipped by the apps
	Title  string      `json:"title,omitempty"`  // the card's header
	Text   string      `json:"text,omitempty"`   // BlockText: 1..TabMaxBlockText characters, line breaks kept
	Facts  []TabFact   `json:"facts,omitempty"`  // BlockFacts: 1..TabMaxFacts
	People []TabPerson `json:"people,omitempty"` // BlockPeople: 1..TabMaxPeople
}

// TabFact is a label and its value, one line of a facts card.
type TabFact struct {
	Label string `json:"label"` // at most TabMaxFactLabel characters
	Value string `json:"value"` // at most TabMaxFactValue characters
}

// Types of a TabBlock.
const (
	BlockText   = "text"
	BlockFacts  = "facts"
	BlockPeople = "people"
)
