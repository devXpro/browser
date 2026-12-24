package contract

import (
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Forms (docs/CONTRACT.md, "Forms"): a module declares forms in its manifest (Manifest.Forms), and an action of its tab
// names one (TabAction.Form). The hub's apps then draw that form natively, with the fields of the manifest (the
// setup form's own field types, sealed ones included, a date-time, and autofill hints), ask the module what the form needs now
// (GET /hub/v1/forms/{form}) and send it the values (POST /hub/v1/forms/{form}). The module describes, the hub draws.
//
// This file holds the wire types and names, and the parser of a date-time field's value.

// ScopeForm is the scope of GET and POST /hub/v1/forms/{form}: clt hub, acc, sub, name and role of the person who
// fills the form in, as for ScopeTab.
const ScopeForm = "form"

// PathForm is GET and POST /hub/v1/forms/{form}, which a module with Manifest.Forms serves for each of its forms. As a
// pattern of net/http's ServeMux: mux.Handle("GET "+contract.PathForm, ...), then r.PathValue("form"). FormPath gives
// the path of one form.
const PathForm = "/hub/v1/forms/{form}"

// FormPath is PathForm for form id (a manifest form id, ^[a-z][a-z0-9_]{0,31}$, which needs no escaping).
func FormPath(id string) string { return "/hub/v1/forms/" + id }

// Limits of the forms. Text lengths count Unicode characters (code points); values bytes.
const (
	FormMaxForms       = 20       // Manifest.Forms
	FormMaxFields      = 20       // Form.Fields, at least 1
	FormMaxTitle       = 40       // Form.Title, per language
	FormMaxDescription = 300      // Form.Description, per language
	FormMaxSubmit      = 24       // Form.Submit, per language, like TabMaxActionTitle
	FormMaxLabel       = 60       // a form field's Label, per language
	FormMaxNotice      = 300      // FormState.Notice
	FormMaxValueBytes  = 4 << 10  // a value of a form field, prefilled (FormState.Values) or sent (FormRequest.Values)
	FormMaxStateBytes  = 64 << 10 // the answer of GET /hub/v1/forms/{form}
	FormMaxMessage     = 200      // FormRefusal.Message, as the hub passes it on
	// FormMaxTextarea is the most characters of a FieldTextarea value. Its bytes are capped at FormMaxTextareaBytes
	// instead of FormMaxValueBytes, so that 4000 characters of any script fit.
	FormMaxTextarea      = 4000
	FormMaxTextareaBytes = 4 * FormMaxTextarea
	FormMaxOptions       = 20 // options of a choice or people field, static or per opening
	// FormMaxHelp is the most characters of a field's Help line, per language.
	FormMaxHelp = 120
)

// Form is one form of the manifest.
type Form struct {
	// Title is language code -> the form's title, 1..FormMaxTitle characters; "en" is required.
	Title map[string]string `yaml:"title" json:"title"`
	// Description is an optional static text above the fields, language code -> at most FormMaxDescription
	// characters, with an "en" entry when present.
	Description map[string]string `yaml:"description,omitempty" json:"description,omitempty"`
	// Submit is the label of the submit button, language code -> 1..FormMaxSubmit characters, with an "en" entry when
	// present. Absent: the hub's own "Save", in the person's language.
	Submit map[string]string `yaml:"submit,omitempty" json:"submit,omitempty"`
	// Fields are 1..FormMaxFields fields of the setup form's own kind: FieldText, FieldSecret, FieldSealed or (in a
	// form only) FieldDatetime, FieldTextarea, FieldEmoji, FieldChoice or FieldPeople, with labels of at most FormMaxLabel characters, an optional Autocomplete hint (none on
	// a FieldDatetime, FieldEmoji, FieldChoice or FieldPeople) and no Step.
	Fields []SetupField `yaml:"fields" json:"fields"`
}

// FormState is the answer of GET /hub/v1/forms/{form}: what the form needs now. Every part is optional; {} is a
// fine answer. The query carries the action that opened the form: section, row and action, as in FormRequest.
type FormState struct {
	// Key is the module's public key for the form's sealed fields (sealed.KeyPair.Public); required while the form
	// has a field sealed to the module (SealModule, the default). A value is sealed to it with the form label
	// (sealed.FormLabel), never the setup label. A form whose sealed fields are all sealed to the device (SealDevice)
	// needs no key: the phone seals them to its own.
	Key *SealKey `json:"key,omitempty"`
	// Values prefill fields of type FieldText, FieldDatetime, FieldTextarea, FieldEmoji, FieldChoice or FieldPeople
	// only, e.g. the row being edited: key -> value, at most FormMaxValueBytes each (FormMaxTextareaBytes for a
	// FieldTextarea), a FieldDatetime value one that ParseDatetime takes, the others as ValidFormValue says, a choice or
	// people value naming options offered. A value for a secret or sealed
	// field, or for a key the form does not have, is refused. A module never prefills a field that has Pins: the hub
	// drops such a value (and logs it), and the conformance suite fails a module that sends one.
	Values map[string]string `json:"values,omitempty"`
	// Notice is a short plain text shown above the fields (at most FormMaxNotice characters), in the language of
	// Accept-Language.
	Notice string `json:"notice,omitempty"`
	// Options are options per opening, field key -> options, for FieldChoice and FieldPeople fields (e.g. the family's
	// people): at most FormMaxOptions each. They replace the manifest's options of that field.
	Options map[string][]FormOption `json:"options,omitempty"`
	// Bundle is an optional stored bundle the person's own iPhone may open, after one Face ID, to prefill the form's
	// fields sealed to the device (docs/CONTRACT.md, "Sealed prefill"): the bundle the module stores for the row the
	// opener names. Only for a form with a field sealed to the device and no pins field, and only when Values holds,
	// for every FieldText field, exactly the text bound in that bundle. Offering it promises keep-when-empty: a
	// submission of the form without a bundle keeps the stored one. The hub checks its shape only and passes it to the
	// app's session alone.
	Bundle *FormBundle `json:"bundle,omitempty"`
}

// FormBundle is a stored bundle offered with a form's state (FormState.Bundle): the shape of ConfirmBundle's first two
// fields.
type FormBundle struct {
	// Form is the manifest form whose submission the bundle is (the form id it was sealed and signed for, e.g. an "add"
	// form's bundle offered in an "edit" form).
	Form string `json:"form"`
	// Value is the bundle string (confirm.ValidBundle), byte for byte as the module got it in FormRequest.Bundle.
	Value string `json:"value"`
}

// FormOption is an option sent with the form's state, already in the request's language.
type FormOption struct {
	ID      string `json:"id"`
	Label   string `json:"label"`             // 1..FormMaxLabel characters
	Emoji   string `json:"emoji,omitempty"`   // optional, before the label
	Initial string `json:"initial,omitempty"` // people fields: as TabPerson.Initial
	Me      bool   `json:"me,omitempty"`      // people fields: the viewer
	// Color (people fields) is set by the hub, as TabPerson.Color; a module's value is dropped.
	Color *int `json:"color,omitempty"`
}

// FormRequest is the body of POST /hub/v1/forms/{form}: the values the person sent, and the action that opened the
// form (Section and Row empty for an action of the whole document). Check, as for a tab action, that the action
// still exists for the person and opens this form.
type FormRequest struct {
	// Values are key -> value for keys of the form only: a sealed field's value is "" or sealed (sealed.Valid),
	// never a plaintext; the hub refuses anything else before it calls the module. A field left out was not sent.
	// A field sealed to the device (SealDevice) is never in Values: it travels in Bundle.
	Values  map[string]string `json:"values"`
	Section string            `json:"section"`
	Row     string            `json:"row"`
	Action  string            `json:"action"`
	// Bundle holds the submission's fields sealed to the device (SealDevice), "" when the form has none or the person
	// filled none of them: one bundle string (confirm.ValidBundle) that the iPhone app sealed to its own key and signed
	// with its own bundle key, with every text field of Values bound in. The hub refuses a bundle that is not valid
	// (an unsigned one included), one for a form without such a field, one with no room for the text fields it binds
	// (confirm.BundleHolds), and one whose key id (confirm.BundleKID) is not the agree key of a device of the person; it
	// takes such a form from its app only. It cannot verify the signature or compare the bound values with Values: the
	// phone does both, at a confirmation. The module cannot open it: it stores the string byte for byte (never through
	// a struct that re-encodes it) and names it in a confirmation (ConfirmBundle).
	Bundle string `json:"bundle,omitempty"`
}

// The answer of POST /hub/v1/forms/{form} is a TabActionResult on success (the tab as it is now and a toast), or a
// 4xx (not 401) with a FormRefusal.

// FormRefusal is the body of a module's 4xx answer to GET or POST /hub/v1/forms/{form}: Message is a sentence for
// the person (required), Error a code (^[a-z][a-z0-9_]{0,63}$), Field the key of the field it is about, if any.
// FormErrorKeyExpired asks the person to send the form again with a fresh key.
type FormRefusal struct {
	Error   string `json:"error"`
	Message string `json:"message"`
	Field   string `json:"field,omitempty"`
}

// FormErrorKeyExpired is the FormRefusal.Error of a sealed value sealed to a key the module no longer holds
// (sealed.ErrUnknownKey): the app reads the form again for a fresh key, keeps what the person typed in the other
// fields, empties the sealed ones and shows the message.
const FormErrorKeyExpired = "key_expired"

// reDatetime is the shape of a FieldDatetime value: an RFC 3339 date-time with a UTC offset ("Z" or ±hh:mm), the
// seconds optional and no fraction of a second.
var reDatetime = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}(:[0-9]{2})?(Z|[+-][0-9]{2}:[0-9]{2})$`)

// ParseDatetime parses the value of a FieldDatetime field, e.g. "2026-12-12T09:00:00+01:00" or "2026-12-12T09:00Z":
// an RFC 3339 date-time with its UTC offset, the seconds optional, no fraction of a second, and every part in range.
// The offset is the one the person's device had for that moment; the returned time keeps it.
func ParseDatetime(s string) (time.Time, error) {
	if !reDatetime.MatchString(s) {
		return time.Time{}, errors.New("contract: not an RFC 3339 date-time with a UTC offset")
	}
	layout := "2006-01-02T15:04:05Z07:00"
	if len(s) > 16 && s[16] != ':' { // no seconds: "2006-01-02T15:04" and the offset
		layout = "2006-01-02T15:04Z07:00"
	}
	t, err := time.Parse(layout, s)
	if err != nil {
		return time.Time{}, errors.New("contract: a date-time out of range")
	}
	return t, nil
}

// ValidDatetime reports whether s may be sent for a FieldDatetime field: "" (no value, as for every field) or a
// value ParseDatetime takes.
func ValidDatetime(s string) bool {
	if s == "" {
		return true
	}
	_, err := ParseDatetime(s)
	return err == nil
}

// Autofill hints of a setup or form field (SetupField.Autocomplete).
const (
	AutocompleteName            = "name"
	AutocompleteGivenName       = "given-name"
	AutocompleteFamilyName      = "family-name"
	AutocompleteEmail           = "email"
	AutocompleteTel             = "tel"
	AutocompleteURL             = "url"
	AutocompleteUsername        = "username"
	AutocompleteCurrentPassword = "current-password"
	AutocompleteNewPassword     = "new-password"
	AutocompleteOneTimeCode     = "one-time-code"
	AutocompleteOrganization    = "organization"
	AutocompleteStreetAddress   = "street-address"
	AutocompleteCity            = "address-level2"
	AutocompletePostalCode      = "postal-code"
	AutocompleteCountryName     = "country-name"
	AutocompleteBirthday        = "bday"
)

// AutocompleteTokens maps each autofill hint a field may carry, a WHATWG autofill field name that the web app sets as
// the input's autocomplete as it is, to the UITextContentType the iPhone app sets (the name of the Swift static
// member, e.g. "password" for UITextContentType.password). The web app and the iPhone app each check their own map
// against this one (docs/snippets/autocomplete.json, written from it).
var AutocompleteTokens = map[string]string{
	AutocompleteName:            "name",
	AutocompleteGivenName:       "givenName",
	AutocompleteFamilyName:      "familyName",
	AutocompleteEmail:           "emailAddress",
	AutocompleteTel:             "telephoneNumber",
	AutocompleteURL:             "URL",
	AutocompleteUsername:        "username",
	AutocompleteCurrentPassword: "password",
	AutocompleteNewPassword:     "newPassword",
	AutocompleteOneTimeCode:     "oneTimeCode",
	AutocompleteOrganization:    "organizationName",
	AutocompleteStreetAddress:   "fullStreetAddress",
	AutocompleteCity:            "addressCity",
	AutocompletePostalCode:      "postalCode",
	AutocompleteCountryName:     "countryName",
	AutocompleteBirthday:        "birthdate",
}

// PasswordAutocomplete reports whether token names a password, which only a FieldSecret or FieldSealed field may
// carry: a text field shows what is typed.
func PasswordAutocomplete(token string) bool {
	return token == AutocompleteCurrentPassword || token == AutocompleteNewPassword
}

// NoAutocomplete reports whether a field of type typ takes no autofill hint: the apps fill it with a picker.
func NoAutocomplete(typ string) bool {
	return typ == FieldDatetime || typ == FieldEmoji || typ == FieldChoice || typ == FieldPeople
}

// ValidFormValue reports whether v may be sent for field f of a module form when the field is one of the types
// below; any other type is true here (its own checks are elsewhere). "" is always fine (no value).
//
//   - FieldDatetime: ValidDatetime.
//   - FieldTextarea: valid UTF-8, at most FormMaxTextarea characters and FormMaxTextareaBytes.
//   - FieldEmoji: ValidEmoji.
//   - FieldChoice: one option id: the id pattern of the tab.
//   - FieldPeople: option ids joined by ",", at most FormMaxOptions, no repeats.
//
// offered, when not nil, are the ids the field offers: every id must be one of them.
func ValidFormValue(f SetupField, v string, offered []string) bool {
	if v == "" {
		return true
	}
	switch f.Type {
	case FieldDatetime:
		return ValidDatetime(v)
	case FieldTextarea:
		return utf8.ValidString(v) && len(v) <= FormMaxTextareaBytes && utf8.RuneCountInString(v) <= FormMaxTextarea
	case FieldEmoji:
		return utf8.ValidString(v) && ValidEmoji(v)
	case FieldChoice:
		return validOptionIDs([]string{v}, offered)
	case FieldPeople:
		return validOptionIDs(strings.Split(v, ","), offered)
	}
	return true
}

// validOptionIDs reports whether ids are ids of the tab's pattern, at most FormMaxOptions, with no repeats, and, when
// offered is not nil, all among offered.
func validOptionIDs(ids, offered []string) bool {
	if len(ids) > FormMaxOptions {
		return false
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if !ValidTabID(id) || seen[id] || offered != nil && !slices.Contains(offered, id) {
			return false
		}
		seen[id] = true
	}
	return true
}

// StaticOptionIDs are the ids of f's manifest options; nil when it has none, which ValidFormValue takes as no
// restriction.
func StaticOptionIDs(f SetupField) []string {
	if len(f.Options) == 0 {
		return nil
	}
	ids := make([]string, len(f.Options))
	for i, o := range f.Options {
		ids[i] = o.ID
	}
	return ids
}
