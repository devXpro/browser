package contract

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Rules of a TabDocument and a TabActionResult that a module's answer can break. TabError.Rule is one of these; the hub
// logs it (never the content of the answer) when it turns an answer into an error.
const (
	TabRuleSize         = "size"          // the answer is above TabMaxDocumentBytes
	TabRuleJSON         = "json"          // not one JSON value of the right shape
	TabRuleVersion      = "version"       // TabDocument.Version is not TabDocumentVersion
	TabRuleCount        = "count"         // too many sections, rows or actions
	TabRuleID           = "id"            // an id breaks ^[A-Za-z0-9._:-]{1,128}$
	TabRuleDuplicate    = "duplicate"     // an id repeats within its scope
	TabRuleLength       = "length"        // a text is too long, or empty where it is required
	TabRuleTone         = "tone"          // a badge's tone is not one of the Tone* values
	TabRuleStyle        = "style"         // an action's style is not one of the Action* values
	TabRuleURL          = "url"           // a URL is not https, too long or malformed
	TabRuleEmoji        = "emoji"         // an emoji is too long or holds ASCII
	TabRuleRefreshAfter = "refresh_after" // neither 0 nor TabRefreshMin..TabRefreshMax
	TabRuleForm         = "form"          // an action's form is no form id, comes with a confirm, or is not declared
	TabRuleIcon         = "icon"          // an action's icon is not one of TabIcons
	TabRulePerson       = "person"        // a person's initial is no single character, or a block lacks its content
	TabRuleLead         = "lead"          // a lead has neither or both of symbol and monogram, or a bad monogram
	TabRuleTap          = "tap"           // a row's tap names none of its actions, or comes with page or url
	TabRulePreview      = "preview"       // a section's preview is outside 0..TabMaxRows
	// TabRuleExport: an action's export is no export id or is not declared, or an item of an export's answer breaks a
	// rule of its bundle or expect.
	TabRuleExport = "export"
	// TabRuleKind: an action has more than one of form, copy, url, live and export, or a confirm with copy, url, live
	// or export; or a live session id (of an action or of an action's answer) breaks LiveSessionPattern.
	TabRuleKind = "kind"
)

// TabError is the first rule a module's tab answer breaks. It names the rule and where, and never repeats the content:
// it is safe to log.
type TabError struct {
	Rule string // a TabRule*
	Path string // e.g. "sections[1].rows[0].title"; empty for the whole answer
	Msg  string
}

func (e *TabError) Error() string {
	if e.Path == "" {
		return "tab: " + e.Rule + ": " + e.Msg
	}
	return "tab: " + e.Rule + ": " + e.Path + ": " + e.Msg
}

var reTabID = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// maxEmojiBytes is the longest emoji a row may carry: a family of four with skin tones and a flag still fit.
const maxEmojiBytes = 16

// ParseTabDocument parses and checks the answer of GET /hub/v1/tab against every rule of docs/CONTRACT.md ("Tabs").
// Unknown fields are ignored. Control and format characters other than "\n" are removed from every text (CleanTabText),
// so the returned document is the one to show, and lengths count the characters that remain. The error is a *TabError.
func ParseTabDocument(raw []byte) (TabDocument, error) {
	var doc TabDocument
	if err := decodeTab(raw, &doc); err != nil {
		return TabDocument{}, err
	}
	if err := checkTabDocument(&doc, ""); err != nil {
		return TabDocument{}, err
	}
	return doc, nil
}

// ParseTabActionResult parses and checks the 200 answer of POST /hub/v1/tab/action with the rules of ParseTabDocument;
// the toast is a text of at most TabMaxToast characters and the document, when there is one, follows every rule of a
// document.
func ParseTabActionResult(raw []byte) (TabActionResult, error) {
	var res TabActionResult
	if err := decodeTab(raw, &res); err != nil {
		return TabActionResult{}, err
	}
	var err error
	if res.Toast, err = tabText(res.Toast, "toast", TabMaxToast, false); err != nil {
		return TabActionResult{}, err
	}
	if res.Confirm != "" && !ValidTabID(res.Confirm) {
		return TabActionResult{}, &TabError{Rule: TabRuleID, Path: "confirm", Msg: "must match " + reTabID.String()}
	}
	if res.Live != "" && !LiveSessionPattern.MatchString(res.Live) {
		return TabActionResult{}, &TabError{Rule: TabRuleKind, Path: "live", Msg: "must match " + LiveSessionPattern.String()}
	}
	if res.Document != nil {
		if err := checkTabDocument(res.Document, "document."); err != nil {
			return TabActionResult{}, err
		}
	}
	return res, nil
}

// ParseTabPage parses and checks the answer of GET /hub/v1/tab/page with the rules of ParseTabDocument and ValidTabPage.
// The error is a *TabError.
func ParseTabPage(raw []byte) (TabPage, error) {
	var page TabPage
	if err := decodeTab(raw, &page); err != nil {
		return TabPage{}, err
	}
	if err := ValidTabPage(&page); err != nil {
		return TabPage{}, err
	}
	return page, nil
}

// ValidTabPage checks page against the rules of docs/CONTRACT.md ("Row pages") and replaces its texts by their cleaned
// form (CleanTabText). A block of an unknown type is kept, with the content a block of that type would have emptied: a
// newer module may send it, and the apps skip it. The error is a *TabError.
func ValidTabPage(page *TabPage) error {
	if page.Version != TabDocumentVersion {
		return &TabError{Rule: TabRuleVersion, Path: "version", Msg: fmt.Sprintf("must be %d", TabDocumentVersion)}
	}
	var err error
	if page.Title, err = tabText(page.Title, "title", TabMaxText, true); err != nil {
		return err
	}
	if page.Subtitle, err = tabText(page.Subtitle, "subtitle", TabMaxSubtitle, false); err != nil {
		return err
	}
	if err := tabEmoji(page.Emoji, "emoji"); err != nil {
		return err
	}
	if err := checkTabLead(page.Lead, "lead"); err != nil {
		return err
	}
	if err := checkTabBadge(page.Badge, "badge"); err != nil {
		return err
	}
	if len(page.Blocks) > TabMaxBlocks {
		return &TabError{Rule: TabRuleCount, Path: "blocks", Msg: fmt.Sprintf("at most %d blocks, got %d", TabMaxBlocks, len(page.Blocks))}
	}
	for i := range page.Blocks {
		if err := checkTabBlock(&page.Blocks[i], fmt.Sprintf("blocks[%d]", i)); err != nil {
			return err
		}
	}
	if err := checkTabActions(page.Actions, "actions", TabMaxActions); err != nil {
		return err
	}
	if e := page.Edit; e != nil {
		edit := []TabAction{*e}
		if err := checkTabActions(edit, "edit", 1); err != nil {
			if te, ok := errors.AsType[*TabError](err); ok {
				te.Path = strings.Replace(te.Path, "edit[0]", "edit", 1) // one action, not a list
			}
			return err
		}
		*e = edit[0]
		if e.Form == "" {
			return &TabError{Rule: TabRuleForm, Path: "edit.form", Msg: "the edit action must open a form"}
		}
		for _, a := range page.Actions {
			if a.ID == e.ID {
				return &TabError{Rule: TabRuleDuplicate, Path: "edit.id", Msg: "the id repeats within its scope"}
			}
		}
	}
	return nil
}

// checkTabBlock checks and cleans one block of a page by its type.
func checkTabBlock(b *TabBlock, path string) error {
	var err error
	if b.Title, err = tabText(b.Title, path+".title", TabMaxText, false); err != nil {
		return err
	}
	// Only the content of its own type stays.
	text, facts, people, caption, steps, phone := b.Text, b.Facts, b.People, b.Caption, b.Steps, b.Phone
	b.Text, b.Facts, b.People, b.Caption, b.Steps, b.Phone = "", nil, nil, "", nil, nil
	switch b.Type {
	case BlockText:
		if b.Text, err = tabText(text, path+".text", TabMaxBlockText, true); err != nil {
			return err
		}
	case BlockFacts:
		b.Facts = facts
		if n := len(b.Facts); n < 1 || n > TabMaxFacts {
			return &TabError{Rule: TabRuleCount, Path: path + ".facts", Msg: fmt.Sprintf("1 to %d facts, got %d", TabMaxFacts, n)}
		}
		for i := range b.Facts {
			f, fpath := &b.Facts[i], fmt.Sprintf("%s.facts[%d]", path, i)
			if f.Label, err = tabText(f.Label, fpath+".label", TabMaxFactLabel, true); err != nil {
				return err
			}
			if f.Value, err = tabText(f.Value, fpath+".value", TabMaxFactValue, false); err != nil {
				return err
			}
		}
	case BlockPeople:
		b.People = people
		if n := len(b.People); n < 1 {
			return &TabError{Rule: TabRuleCount, Path: path + ".people", Msg: "at least one person"}
		}
		if err := checkTabPeople(b.People, path+".people"); err != nil {
			return err
		}
	case BlockQR:
		if b.Text, b.Caption, err = checkTabQR(text, caption, path); err != nil {
			return err
		}
	case BlockSteps:
		if b.Steps, err = checkTabSteps(steps, path+".steps"); err != nil {
			return err
		}
		if phone != nil && phone.Steps != nil {
			s, err := checkTabSteps(phone.Steps, path+".phone.steps")
			if err != nil {
				return err
			}
			b.Phone = &TabBlockPhone{Steps: s}
		}
	}
	return nil
}

// checkTabQR checks and cleans the text and caption of a BlockQR block: a text of 1..TabMaxQRText bytes, a caption of
// at most TabMaxCaption characters.
func checkTabQR(text, caption, path string) (string, string, error) {
	text = CleanTabText(text)
	switch {
	case strings.TrimSpace(text) == "":
		return "", "", &TabError{Rule: TabRuleLength, Path: path + ".text", Msg: "must not be empty"}
	case len(text) > TabMaxQRText:
		return "", "", &TabError{Rule: TabRuleLength, Path: path + ".text",
			Msg: fmt.Sprintf("at most %d bytes, got %d", TabMaxQRText, len(text))}
	}
	caption, err := tabText(caption, path+".caption", TabMaxCaption, false)
	if err != nil {
		return "", "", err
	}
	return text, caption, nil
}

// checkTabSteps checks and cleans the steps of a BlockSteps block (or of its phone variant): 1..TabMaxSteps steps of
// 1..TabMaxStep characters.
func checkTabSteps(steps []string, path string) ([]string, error) {
	if n := len(steps); n < 1 || n > TabMaxSteps {
		return nil, &TabError{Rule: TabRuleCount, Path: path, Msg: fmt.Sprintf("1 to %d steps, got %d", TabMaxSteps, n)}
	}
	out := make([]string, len(steps))
	for i, s := range steps {
		var err error
		if out[i], err = tabText(s, fmt.Sprintf("%s[%d]", path, i), TabMaxStep, true); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func decodeTab(raw []byte, into any) error {
	if len(raw) > TabMaxDocumentBytes {
		return &TabError{Rule: TabRuleSize, Msg: fmt.Sprintf("must be at most %d bytes, got %d", TabMaxDocumentBytes, len(raw))}
	}
	if err := json.Unmarshal(raw, into); err != nil {
		// The text of a json.SyntaxError can quote a byte of the answer, so only the shape is reported.
		var typ *json.UnmarshalTypeError
		if errors.As(err, &typ) && typ.Field != "" {
			return &TabError{Rule: TabRuleJSON, Msg: "the field " + typ.Field + " has the wrong type"}
		}
		return &TabError{Rule: TabRuleJSON, Msg: "not a JSON object of the right shape"}
	}
	return nil
}

// checkTabDocument checks doc and replaces its texts by their cleaned form. prefix is put before every path.
func checkTabDocument(doc *TabDocument, prefix string) error {
	if doc.Version != TabDocumentVersion {
		return &TabError{Rule: TabRuleVersion, Path: prefix + "version", Msg: fmt.Sprintf("must be %d", TabDocumentVersion)}
	}
	if len(doc.Sections) > TabMaxSections {
		return &TabError{Rule: TabRuleCount, Path: prefix + "sections",
			Msg: fmt.Sprintf("at most %d sections, got %d", TabMaxSections, len(doc.Sections))}
	}
	var err error
	if doc.Title, err = tabText(doc.Title, prefix+"title", TabMaxText, false); err != nil {
		return err
	}
	if doc.RefreshAfter != 0 && (doc.RefreshAfter < TabRefreshMin || doc.RefreshAfter > TabRefreshMax) {
		return &TabError{Rule: TabRuleRefreshAfter, Path: prefix + "refresh_after",
			Msg: fmt.Sprintf("must be 0 or %d..%d", TabRefreshMin, TabRefreshMax)}
	}
	if err := checkTabActions(doc.Actions, prefix+"actions", TabMaxDocActions); err != nil {
		return err
	}
	if a := doc.Attention; a != nil {
		if err := checkTabAttention(a, prefix+"attention", doc.Actions); err != nil {
			return err
		}
	}
	if e := doc.Empty; e != nil {
		if e.Title, err = tabText(e.Title, prefix+"empty.title", TabMaxText, true); err != nil {
			return err
		}
		if e.Text, err = tabText(e.Text, prefix+"empty.text", TabMaxSubtitle, false); err != nil {
			return err
		}
	}
	rows := 0
	sections := make(map[string]bool, len(doc.Sections))
	for i := range doc.Sections {
		s := &doc.Sections[i]
		path := fmt.Sprintf("%ssections[%d]", prefix, i)
		if err := tabID(s.ID, path+".id", sections); err != nil {
			return err
		}
		if s.Title, err = tabText(s.Title, path+".title", TabMaxText, false); err != nil {
			return err
		}
		if s.Footer, err = tabText(s.Footer, path+".footer", TabMaxFooter, false); err != nil {
			return err
		}
		if s.Preview < 0 || s.Preview > TabMaxRows {
			return &TabError{Rule: TabRulePreview, Path: path + ".preview", Msg: fmt.Sprintf("must be 0..%d", TabMaxRows)}
		}
		if err := checkTabSectionExtras(s, path); err != nil {
			return err
		}
		if rows += len(s.Rows); rows > TabMaxRows {
			return &TabError{Rule: TabRuleCount, Path: path + ".rows", Msg: fmt.Sprintf("at most %d rows in all, got more", TabMaxRows)}
		}
		ids := make(map[string]bool, len(s.Rows))
		for j := range s.Rows {
			if err := checkTabRow(&s.Rows[j], fmt.Sprintf("%s.rows[%d]", path, j), ids); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkTabSectionExtras checks and cleans a section's search placeholder and phone variant. A blank placeholder is the
// hub's; a phone variant with nothing in it goes.
func checkTabSectionExtras(s *TabSection, path string) error {
	var err error
	if s.Search.Placeholder, err = tabText(s.Search.Placeholder, path+".search", TabMaxSearch, false); err != nil {
		return err
	}
	if strings.TrimSpace(s.Search.Placeholder) == "" {
		s.Search.Placeholder = ""
	}
	if p := s.Phone; p != nil {
		if p.Footer, err = tabText(p.Footer, path+".phone.footer", TabMaxFooter, false); err != nil {
			return err
		}
		if p.Footer == "" {
			s.Phone = nil
		}
	}
	return nil
}

// checkTabAttention checks and cleans the attention card of a document whose own actions are docActions: a title, a
// subtitle, a tone of ToneWarning or ToneDanger, and one action without a style whose id is none of docActions'.
func checkTabAttention(a *TabAttention, path string, docActions []TabAction) error {
	var err error
	if a.Title, err = tabText(a.Title, path+".title", TabMaxText, true); err != nil {
		return err
	}
	if a.Subtitle, err = tabText(a.Subtitle, path+".subtitle", TabMaxSubtitle, false); err != nil {
		return err
	}
	switch a.Tone {
	case "", ToneWarning, ToneDanger:
	default:
		return &TabError{Rule: TabRuleTone, Path: path + ".tone", Msg: "must be warning or danger"}
	}
	list := []TabAction{a.Action}
	if err := checkTabActions(list, path+".action", 1); err != nil {
		if te, ok := errors.AsType[*TabError](err); ok {
			te.Path = strings.Replace(te.Path, path+".action[0]", path+".action", 1) // one action, not a list
		}
		return err
	}
	a.Action = list[0]
	if a.Action.Style != "" && a.Action.Style != ActionDefault {
		return &TabError{Rule: TabRuleStyle, Path: path + ".action.style", Msg: "the attention's action has no style"}
	}
	if slices.ContainsFunc(docActions, func(d TabAction) bool { return d.ID == a.Action.ID }) {
		return &TabError{Rule: TabRuleDuplicate, Path: path + ".action.id", Msg: "the id repeats within its scope"}
	}
	return nil
}

func checkTabRow(r *TabRow, path string, ids map[string]bool) error {
	if err := tabID(r.ID, path+".id", ids); err != nil {
		return err
	}
	var err error
	if r.Title, err = tabText(r.Title, path+".title", TabMaxText, true); err != nil {
		return err
	}
	if r.Subtitle, err = tabText(r.Subtitle, path+".subtitle", TabMaxSubtitle, false); err != nil {
		return err
	}
	if r.Detail, err = tabText(r.Detail, path+".detail", TabMaxDetail, false); err != nil {
		return err
	}
	if err := tabEmoji(r.Emoji, path+".emoji"); err != nil {
		return err
	}
	if err := checkTabPeople(r.People, path+".people"); err != nil {
		return err
	}
	if err := checkTabBadge(r.Badge, path+".badge"); err != nil {
		return err
	}
	if r.URL != "" {
		if err := tabURL(r.URL, path+".url"); err != nil {
			return err
		}
	}
	if err := checkTabLead(r.Lead, path+".lead"); err != nil {
		return err
	}
	if err := checkTabActions(r.Actions, path+".actions", TabMaxActions); err != nil {
		return err
	}
	switch {
	case r.Tap == "":
	case r.Page || r.URL != "":
		return &TabError{Rule: TabRuleTap, Path: path + ".tap", Msg: "a row with a tap has no page and no url"}
	case !slices.ContainsFunc(r.Actions, func(a TabAction) bool { return a.ID == r.Tap }):
		return &TabError{Rule: TabRuleTap, Path: path + ".tap", Msg: "must name one of the row's actions"}
	}
	return nil
}

// maxMonogramBytes caps the bytes of a TabLead.Monogram: two letters with their combining marks.
const maxMonogramBytes = 32

// checkTabLead checks and cleans a lead; nil is fine. Exactly one of Symbol (a name of TabIcons) and Monogram
// (validMonogram); Tone one of the tones; Key a text of at most TabMaxLeadKey characters.
func checkTabLead(l *TabLead, path string) error {
	if l == nil {
		return nil
	}
	var err error
	if l.Key, err = tabText(l.Key, path+".key", TabMaxLeadKey, false); err != nil {
		return err
	}
	switch {
	case (l.Symbol == "") == (l.Monogram == ""):
		return &TabError{Rule: TabRuleLead, Path: path, Msg: "must have exactly one of symbol and monogram"}
	case l.Symbol != "":
		if _, ok := TabIcons[l.Symbol]; !ok {
			return &TabError{Rule: TabRuleIcon, Path: path + ".symbol", Msg: "not one of the names of TabIcons"}
		}
	case !validMonogram(l.Monogram):
		return &TabError{Rule: TabRuleLead, Path: path + ".monogram",
			Msg: fmt.Sprintf("must be 1 to %d letters or digits, without spaces", TabMaxMonogram)}
	}
	if !validTone(l.Tone) {
		return &TabError{Rule: TabRuleTone, Path: path + ".tone", Msg: "not one of the tones of the contract"}
	}
	return nil
}

// validMonogram reports whether s is 1..TabMaxMonogram letters or digits, each with its combining marks, and nothing
// else: no space, punctuation, symbol, emoji or control. A letter or digit with its marks is one grapheme.
func validMonogram(s string) bool {
	if s == "" || len(s) > maxMonogramBytes || !utf8.ValidString(s) {
		return false
	}
	bases := 0
	for i, r := range s {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			bases++
		case i > 0 && unicode.Is(unicode.M, r): // a combining mark of the letter before it
		default:
			return false
		}
	}
	return bases <= TabMaxMonogram
}

// validTone reports whether t is a tone of the contract, or empty (neutral).
func validTone(t string) bool {
	switch t {
	case "", ToneNeutral, ToneAccent, ToneSuccess, ToneWarning, ToneDanger:
		return true
	}
	return false
}

// tabEmoji checks the emoji of a row, a page or a form field: empty, or at most maxEmojiBytes of non-ASCII characters
// that are no control, replacement or bidirectional control character.
func tabEmoji(emoji, path string) error {
	if msg := emojiProblem(emoji); msg != "" {
		return &TabError{Rule: TabRuleEmoji, Path: path, Msg: msg}
	}
	return nil
}

// emojiProblem is what is wrong with emoji, or "".
func emojiProblem(emoji string) string {
	switch {
	case emoji == "":
	case len(emoji) > maxEmojiBytes:
		return fmt.Sprintf("at most %d bytes", maxEmojiBytes)
	case strings.IndexFunc(emoji, func(c rune) bool { return c < utf8.RuneSelf }) >= 0:
		return "must not hold ASCII characters"
	// C1 controls and the replacement character are not ASCII, but are not an emoji either.
	case strings.IndexFunc(emoji, func(c rune) bool { return unicode.IsControl(c) || c == utf8.RuneError }) >= 0:
		return "must not hold control or invalid characters"
	// A ZWJ or a tag belongs to an emoji sequence; a bidirectional control does not, and would reorder its neighbours.
	case strings.IndexFunc(emoji, isBidiControl) >= 0:
		return "must not hold bidirectional controls"
	}
	return ""
}

// ValidEmoji reports whether s may be sent for an emoji field of a form: "" or one that follows the rule of a row's
// emoji (at most 16 bytes, no ASCII, no control or bidirectional characters).
func ValidEmoji(s string) bool { return emojiProblem(s) == "" }

// checkTabBadge checks and cleans a badge; nil is fine.
func checkTabBadge(b *TabBadge, path string) error {
	if b == nil {
		return nil
	}
	var err error
	if b.Text, err = tabText(b.Text, path+".text", TabMaxBadge, true); err != nil {
		return err
	}
	if !validTone(b.Tone) {
		return &TabError{Rule: TabRuleTone, Path: path + ".tone", Msg: "not one of the tones of the contract"}
	}
	return nil
}

// checkTabPeople checks and cleans the people of a row or of a people block: at most TabMaxPeople, ids of the id
// pattern and unique, a name of 1..TabMaxPersonName characters, an initial of no more than one emoji's length.
func checkTabPeople(list []TabPerson, path string) error {
	if len(list) > TabMaxPeople {
		return &TabError{Rule: TabRuleCount, Path: path, Msg: fmt.Sprintf("at most %d people, got %d", TabMaxPeople, len(list))}
	}
	ids := make(map[string]bool, len(list))
	for i := range list {
		p, ppath := &list[i], fmt.Sprintf("%s[%d]", path, i)
		if err := tabID(p.ID, ppath+".id", ids); err != nil {
			return err
		}
		var err error
		if p.Name, err = tabText(p.Name, ppath+".name", TabMaxPersonName, true); err != nil {
			return err
		}
		if p.Initial, err = tabInitial(p.Initial, ppath+".initial"); err != nil {
			return err
		}
		p.Color = nil // the hub's, never the module's
	}
	return nil
}

// tabInitial cleans and checks the initial of a person or of a people option: empty, or one character (grapheme) of at
// most maxEmojiBytes bytes and no white space.
func tabInitial(s, path string) (string, error) {
	s, err := tabText(s, path, maxEmojiBytes, false)
	if err != nil {
		return "", err
	}
	if len(s) > maxEmojiBytes || strings.ContainsFunc(s, unicode.IsSpace) {
		return "", &TabError{Rule: TabRulePerson, Path: path, Msg: "must be one character (a grapheme), without white space"}
	}
	return s, nil
}

// checkTabActions checks the actions of a row or of the document (at most limit) and cleans their texts. path names
// the list, e.g. "sections[0].rows[1].actions".
func checkTabActions(list []TabAction, path string, limit int) error {
	if len(list) > limit {
		return &TabError{Rule: TabRuleCount, Path: path, Msg: fmt.Sprintf("at most %d actions, got %d", limit, len(list))}
	}
	ids := make(map[string]bool, len(list))
	for k := range list {
		a, apath := &list[k], fmt.Sprintf("%s[%d]", path, k)
		if err := tabID(a.ID, apath+".id", ids); err != nil {
			return err
		}
		var err error
		if a.Title, err = tabText(a.Title, apath+".title", TabMaxActionTitle, true); err != nil {
			return err
		}
		if a.Confirm, err = tabText(a.Confirm, apath+".confirm", TabMaxConfirm, false); err != nil {
			return err
		}
		switch a.Style {
		case "", ActionDefault, ActionDestructive:
		default:
			return &TabError{Rule: TabRuleStyle, Path: apath + ".style", Msg: "not one of the styles of the contract"}
		}
		if _, ok := TabIcons[a.Icon]; a.Icon != "" && !ok {
			return &TabError{Rule: TabRuleIcon, Path: apath + ".icon", Msg: "not one of the names of TabIcons"}
		}
		switch {
		case a.Form == "":
		case !reKey.MatchString(a.Form):
			return &TabError{Rule: TabRuleForm, Path: apath + ".form", Msg: "must match " + reKey.String()}
		case a.Confirm != "":
			return &TabError{Rule: TabRuleForm, Path: apath + ".confirm", Msg: "an action that opens a form asks nothing first"}
		}
		if err := checkTabActionKind(a, apath); err != nil {
			return err
		}
	}
	return nil
}

// checkTabActionKind checks and cleans the kinds the apps run themselves: a copy of 1..TabMaxCopy characters, an https
// url, a live session id, an export id; at most one of form, copy, url, live and export, and no confirm with the last
// four.
func checkTabActionKind(a *TabAction, apath string) error {
	kinds := 0
	for _, set := range []bool{a.Form != "", a.Copy != "", a.URL != "", a.Live != "", a.Export != ""} {
		if set {
			kinds++
		}
	}
	if kinds > 1 {
		return &TabError{Rule: TabRuleKind, Path: apath, Msg: "at most one of form, copy, url, live and export"}
	}
	if a.Form == "" && kinds == 1 && a.Confirm != "" {
		return &TabError{Rule: TabRuleKind, Path: apath + ".confirm",
			Msg: "an action with copy, url, live or export asks nothing first"}
	}
	var err error
	switch {
	case a.Copy != "":
		// Required once given: a copy that cleans to nothing must not turn into an action the module gets.
		a.Copy, err = tabText(a.Copy, apath+".copy", TabMaxCopy, true)
	case a.URL != "":
		err = tabURL(a.URL, apath+".url")
	case a.Live != "" && !LiveSessionPattern.MatchString(a.Live):
		err = &TabError{Rule: TabRuleKind, Path: apath + ".live", Msg: "must match " + LiveSessionPattern.String()}
	case a.Export != "" && !reKey.MatchString(a.Export):
		err = &TabError{Rule: TabRuleExport, Path: apath + ".export", Msg: "must match " + reKey.String()}
	}
	return err
}

// CheckTabForms checks that every action of doc that opens a form (TabAction.Form) names one of forms, the
// manifest's Forms; ParseTabDocument and ParseTabActionResult check only the shape of the name. The hub calls it
// after them, with the manifest of the module that answered. The error is a *TabError of TabRuleForm.
func CheckTabForms(doc TabDocument, forms map[string]Form) error {
	check := func(list []TabAction, path string) error {
		for k, a := range list {
			if _, ok := forms[a.Form]; a.Form != "" && !ok {
				return &TabError{Rule: TabRuleForm, Path: fmt.Sprintf("%s[%d].form", path, k),
					Msg: "names a form the manifest does not declare"}
			}
		}
		return nil
	}
	if err := check(doc.Actions, "actions"); err != nil {
		return err
	}
	if a := doc.Attention; a != nil {
		if _, ok := forms[a.Action.Form]; a.Action.Form != "" && !ok {
			return &TabError{Rule: TabRuleForm, Path: "attention.action.form", Msg: "names a form the manifest does not declare"}
		}
	}
	for i, s := range doc.Sections {
		for j, r := range s.Rows {
			if err := check(r.Actions, fmt.Sprintf("sections[%d].rows[%d].actions", i, j)); err != nil {
				return err
			}
		}
	}
	return nil
}

// CheckTabPageForms is CheckTabForms for a page: every action of page, and its Edit, that opens a form names one of
// forms. The error is a *TabError of TabRuleForm.
func CheckTabPageForms(page TabPage, forms map[string]Form) error {
	for k, a := range page.Actions {
		if _, ok := forms[a.Form]; a.Form != "" && !ok {
			return &TabError{Rule: TabRuleForm, Path: fmt.Sprintf("actions[%d].form", k),
				Msg: "names a form the manifest does not declare"}
		}
	}
	if e := page.Edit; e != nil {
		if _, ok := forms[e.Form]; !ok {
			return &TabError{Rule: TabRuleForm, Path: "edit.form", Msg: "names a form the manifest does not declare"}
		}
	}
	return nil
}

// CheckTabExports checks that every action of doc of kind export (TabAction.Export) names one of exports, the
// manifest's Exports; ParseTabDocument and ParseTabActionResult check only the shape of the name. The hub calls it
// where it calls CheckTabForms. The error is a *TabError of TabRuleExport.
func CheckTabExports(doc TabDocument, exports map[string]Export) error {
	if err := checkExportNames(doc.Actions, "actions", exports); err != nil {
		return err
	}
	if a := doc.Attention; a != nil {
		if err := checkExportNames([]TabAction{a.Action}, "attention.action", exports); err != nil {
			if te, ok := errors.AsType[*TabError](err); ok {
				te.Path = strings.Replace(te.Path, "attention.action[0]", "attention.action", 1)
			}
			return err
		}
	}
	for i, s := range doc.Sections {
		for j, r := range s.Rows {
			if err := checkExportNames(r.Actions, fmt.Sprintf("sections[%d].rows[%d].actions", i, j), exports); err != nil {
				return err
			}
		}
	}
	return nil
}

// CheckTabPageExports is CheckTabExports for a page: every action of page of kind export names one of exports. The
// error is a *TabError of TabRuleExport.
func CheckTabPageExports(page TabPage, exports map[string]Export) error {
	return checkExportNames(page.Actions, "actions", exports)
}

// checkExportNames checks the export names of the actions of list (path names it).
func checkExportNames(list []TabAction, path string, exports map[string]Export) error {
	for k, a := range list {
		if _, ok := exports[a.Export]; a.Export != "" && !ok {
			return &TabError{Rule: TabRuleExport, Path: fmt.Sprintf("%s[%d].export", path, k),
				Msg: "names an export the manifest does not declare"}
		}
	}
	return nil
}

// ValidTabExportRequest reports whether req has the shape the hub passes on to POST /hub/v1/tab/export: the ids of a
// tab action (ValidTabActionRequest), an export id, and IDs absent or 1..TabMaxExportIDs unique ids of the form of a
// row's (ValidTabID).
func ValidTabExportRequest(req TabExportRequest) bool {
	if !ValidTabActionRequest(TabActionRequest{Section: req.Section, Row: req.Row, Action: req.Action}) ||
		!reKey.MatchString(req.Export) {
		return false
	}
	if req.IDs == nil {
		return true
	}
	if len(req.IDs) < 1 || len(req.IDs) > TabMaxExportIDs {
		return false
	}
	seen := make(map[string]bool, len(req.IDs))
	for _, id := range req.IDs {
		if !ValidTabID(id) || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}

// ParseTabExportList parses and checks the answer of POST /hub/v1/tab/export without ids (TabExportList): at most
// TabMaxDocumentBytes, 1..TabMaxExportItems items, ids unique of a row's form, a title of 1..TabMaxText characters and
// a subtitle of at most TabMaxSubtitle, cleaned (CleanTabText). The error is a *TabError.
func ParseTabExportList(raw []byte) (TabExportList, error) {
	var list TabExportList
	if err := decodeTab(raw, &list); err != nil {
		return TabExportList{}, err
	}
	if n := len(list.Items); n < 1 || n > TabMaxExportItems {
		return TabExportList{}, &TabError{Rule: TabRuleCount, Path: "items",
			Msg: fmt.Sprintf("1 to %d items, got %d", TabMaxExportItems, n)}
	}
	ids := make(map[string]bool, len(list.Items))
	for i := range list.Items {
		e, path := &list.Items[i], fmt.Sprintf("items[%d]", i)
		if err := tabID(e.ID, path+".id", ids); err != nil {
			return TabExportList{}, err
		}
		var err error
		if e.Title, err = tabText(e.Title, path+".title", TabMaxText, true); err != nil {
			return TabExportList{}, err
		}
		if e.Subtitle, err = tabText(e.Subtitle, path+".subtitle", TabMaxSubtitle, false); err != nil {
			return TabExportList{}, err
		}
	}
	return list, nil
}

// ParseTabExportBundles parses and checks the answer of POST /hub/v1/tab/export with ids (TabExportBundles): at most
// TabMaxDocumentBytes, at most TabMaxExportIDs items, ids unique of a row's form, a title of 1..TabMaxText characters
// and a note of at most TabMaxExportNote, cleaned (CleanTabText), a bundle with a form id and a value, and an expect
// of a confirmation's shape (at most ConfirmMaxExpect entries, keys of a form field's form, values of at most
// ConfirmMaxExpectValue bytes of clean text, refused rather than cleaned: the phone compares them exactly). Whether
// the ids are the request's, and each bundle's form, shape and key, are the caller's to check. The error is a
// *TabError.
func ParseTabExportBundles(raw []byte) (TabExportBundles, error) {
	var b TabExportBundles
	if err := decodeTab(raw, &b); err != nil {
		return TabExportBundles{}, err
	}
	if b.Items == nil {
		return TabExportBundles{}, &TabError{Rule: TabRuleJSON, Path: "items", Msg: "must be a list"}
	}
	if n := len(b.Items); n > TabMaxExportIDs {
		return TabExportBundles{}, &TabError{Rule: TabRuleCount, Path: "items",
			Msg: fmt.Sprintf("at most %d items, got %d", TabMaxExportIDs, n)}
	}
	ids := make(map[string]bool, len(b.Items))
	for i := range b.Items {
		e, path := &b.Items[i], fmt.Sprintf("items[%d]", i)
		if err := tabID(e.ID, path+".id", ids); err != nil {
			return TabExportBundles{}, err
		}
		var err error
		if e.Title, err = tabText(e.Title, path+".title", TabMaxText, true); err != nil {
			return TabExportBundles{}, err
		}
		if e.Note, err = tabText(e.Note, path+".note", TabMaxExportNote, false); err != nil {
			return TabExportBundles{}, err
		}
		if !reKey.MatchString(e.Bundle.Form) {
			return TabExportBundles{}, &TabError{Rule: TabRuleExport, Path: path + ".bundle.form",
				Msg: "must match " + reKey.String()}
		}
		if e.Bundle.Value == "" {
			return TabExportBundles{}, &TabError{Rule: TabRuleExport, Path: path + ".bundle.value", Msg: "must not be empty"}
		}
		if err := checkExportExpect(e.Expect, path+".expect"); err != nil {
			return TabExportBundles{}, err
		}
	}
	return b, nil
}

// checkExportExpect checks an export item's expect: a confirmation's shape, values clean as written.
func checkExportExpect(expect map[string]string, path string) error {
	if len(expect) > ConfirmMaxExpect {
		return &TabError{Rule: TabRuleCount, Path: path, Msg: fmt.Sprintf("at most %d entries", ConfirmMaxExpect)}
	}
	for _, k := range slices.Sorted(maps.Keys(expect)) {
		v := expect[k]
		if !reKey.MatchString(k) {
			return &TabError{Rule: TabRuleExport, Path: path, Msg: "a key does not match " + reKey.String()}
		}
		if len(v) > ConfirmMaxExpectValue || !utf8.ValidString(v) || CleanTabText(v) != v ||
			strings.ContainsAny(v, "\n\u2028\u2029") {
			return &TabError{Rule: TabRuleLength, Path: path + "." + k,
				Msg: fmt.Sprintf("at most %d bytes of text without control or format characters", ConfirmMaxExpectValue)}
		}
	}
	return nil
}

// ValidTabActionRequest reports whether req has the shape the hub passes on to POST /hub/v1/tab/action: Action is an
// id, and Section and Row are both ids (an action of a row) or both empty (an action of the whole document).
func ValidTabActionRequest(req TabActionRequest) bool {
	if !ValidTabID(req.Action) {
		return false
	}
	if req.Section == "" && req.Row == "" {
		return true
	}
	return ValidTabID(req.Section) && ValidTabID(req.Row)
}

// tabID checks an id against the contract's pattern and records it in seen, which holds the ids of its scope.
func tabID(id, path string, seen map[string]bool) error {
	if !reTabID.MatchString(id) {
		return &TabError{Rule: TabRuleID, Path: path, Msg: "must match " + reTabID.String()}
	}
	if seen[id] {
		return &TabError{Rule: TabRuleDuplicate, Path: path, Msg: "the id repeats within its scope"}
	}
	seen[id] = true
	return nil
}

// CleanTabText removes the control characters (Unicode Cc) of s but "\n", and the format characters (Cf: bidirectional
// controls, invisible operators, soft hyphens, tags, BOM) but the two joiners: what the hub does to every text of a
// module's tab. The bidi controls can reorder what a person reads, and the invisible ones make one text look like
// another. ZWJ (U+200D) and ZWNJ (U+200C) stay: they join emoji (a family, a profession) and Persian and Indic letters,
// and change no order and hide no text.
func CleanTabText(s string) string {
	return strings.Map(func(r rune) rune {
		if r == zwj || r == zwnj {
			return r
		}
		if r != '\n' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r)) {
			return -1
		}
		return r
	}, s)
}

// The joiners CleanTabText keeps.
const (
	zwnj = '\u200C'
	zwj  = '\u200D'
)

// isBidiControl reports whether c is a Unicode bidirectional formatting character: LRM, RLM, ALM, the embeddings,
// overrides and isolates.
func isBidiControl(c rune) bool {
	return c == 0x061C || c == 0x200E || c == 0x200F || 0x202A <= c && c <= 0x202E || 0x2066 <= c && c <= 0x2069
}

// ValidTabID reports whether id is a section, row or action id the contract allows: ^[A-Za-z0-9._:-]{1,128}$.
func ValidTabID(id string) bool { return reTabID.MatchString(id) }

// tabText cleans s (CleanTabText) and checks its length in characters. A required text must have something besides
// white space left.
func tabText(s, path string, limit int, required bool) (string, error) {
	s = CleanTabText(s)
	switch n := utf8.RuneCountInString(s); {
	case n > limit:
		return "", &TabError{Rule: TabRuleLength, Path: path, Msg: fmt.Sprintf("at most %d characters, got %d", limit, n)}
	case required && strings.TrimSpace(s) == "":
		return "", &TabError{Rule: TabRuleLength, Path: path, Msg: "must not be empty"}
	}
	return s, nil
}

// tabURL accepts an absolute https URL with a host and no credentials, up to TabMaxURLBytes. The hub shows its host
// before opening it, and a user name in front of the host would pass for it. The host must be ASCII, so that an
// internationalized name arrives as punycode and a look-alike (a Cyrillic letter in a Latin name) is shown as it is.
func tabURL(raw, path string) error {
	if len(raw) > TabMaxURLBytes {
		return &TabError{Rule: TabRuleURL, Path: path, Msg: fmt.Sprintf("at most %d bytes", TabMaxURLBytes)}
	}
	if strings.IndexFunc(raw, func(c rune) bool { return c <= ' ' || c == 0x7f }) >= 0 {
		return &TabError{Rule: TabRuleURL, Path: path, Msg: "must not hold spaces or control characters"}
	}
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return &TabError{Rule: TabRuleURL, Path: path, Msg: "not a valid URL"}
	case u.Scheme != "https" || u.Opaque != "":
		return &TabError{Rule: TabRuleURL, Path: path, Msg: "must be an https URL"}
	case u.Hostname() == "":
		return &TabError{Rule: TabRuleURL, Path: path, Msg: "must have a host"}
	case u.User != nil:
		return &TabError{Rule: TabRuleURL, Path: path, Msg: "must not carry a user name or a password"}
	case strings.IndexFunc(u.Hostname(), func(c rune) bool { return c >= utf8.RuneSelf }) >= 0:
		// url.Parse also decodes a percent-encoded host, so this covers "https://%C3%A9xample.com" too.
		return &TabError{Rule: TabRuleURL, Path: path, Msg: "the host must be ASCII: write an internationalized name as punycode (xn--...)"}
	}
	return nil
}
