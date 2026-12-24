package confirm

import (
	"bytes"
	"crypto/ecdh"
	"errors"
	"slices"

	"github.com/devXpro/family-hub/pkg/contract"
)

// The sealed prefill (docs/CONTRACT.md, "Sealed prefill"): a module may offer, with a form's state, the bundle it
// stores for the row being edited (contract.FormState.Bundle). The hub checks its shape only (PrefillProblem) and passes
// it to the app's session; the phone that sealed it verifies, opens and checks it (Prefill) and fills the form's fields
// sealed to the device, next to exactly the text they were sealed with. This file is the reference of both: the hub
// and the conformance suite call PrefillProblem, the vector (docs/snippets/prefill-vector.json) and Go clients use
// Prefill. No server path opens a bundle.

// ErrMismatch is PrefillValues' refusal of a bundle whose bound text differs from the form's.
var ErrMismatch = errors.New("confirm: the bundle's bound text differs from the form's")

// Outcomes of Prefill, the phone's decision on an offered bundle.
const (
	PrefillNone     = "none"     // the form takes no prefill (A2): the bundle is ignored, the form is drawn as before
	PrefillFill     = "fill"     // opened and checked: the fields sealed to the device are filled
	PrefillOther    = "other"    // sealed to another of the person's iPhones (A4): no Face ID
	PrefillGone     = "gone"     // sealed to a key no device of the person holds now (A4): no Face ID
	PrefillFail     = "fail"     // malformed, forged, foreign, or it does not open (A3, A5, C1, C2)
	PrefillMismatch = "mismatch" // its bound text differs from the form's (C3, C4)
)

// The rules of PrefillProblem; the hub logs the rule, never the bundle.
const (
	PrefillRuleOpened = "opened_form" // the opened form has no field sealed to the device, or has a pins field
	PrefillRuleForm   = "bundle_form" // bundle.form is no form of the manifest, or one without a field sealed to the device
	PrefillRuleShape  = "shape"       // bundle.value is no bundle string (ValidBundle)
	PrefillRuleHolds  = "holds"       // the bundle has no room for the text the state prefills (BundleHolds)
)

// sealsToDevice reports whether f is a field sealed to the device: type sealed with seal device. A field of any other
// type that names seal device is no such field (and makes its form take no prefill, takesPrefill).
func sealsToDevice(f contract.SetupField) bool {
	return f.Type == contract.FieldSealed && f.Seal == contract.SealDevice
}

// takesPrefill reports whether form f may carry a prefill (A2): every field key is of the key form
// (^[a-z][a-z0-9_]{0,31}$, ASCII, so byte equality and canonical equivalence agree) and no two fields share one, it has
// a field sealed to the device, no field of another type names seal device, and it has no pins field. With a key two
// fields share, a secret opened into one would be sent under the other in the clear.
func takesPrefill(f contract.Form) bool {
	seen := make(map[string]bool, len(f.Fields))
	device := false
	for _, x := range f.Fields {
		if !reKey.MatchString(x.Key) || seen[x.Key] || x.Pins != "" ||
			(x.Seal == contract.SealDevice && !sealsToDevice(x)) {
			return false
		}
		seen[x.Key] = true
		device = device || sealsToDevice(x)
	}
	return device
}

// PrefillBound is the text a bundle offered with values must hold bound in: every non-empty value of a FieldText field
// of form (the text fields the app binds into a bundle at submission).
func PrefillBound(form contract.Form, values map[string]string) map[string]string {
	bound := make(map[string]string)
	for _, f := range form.Fields {
		if v := values[f.Key]; f.Type == contract.FieldText && v != "" {
			bound[f.Key] = v
		}
	}
	return bound
}

// PrefillProblem is what the hub checks of a bundle offered with the state of opened, a form of the manifest whose
// forms are forms, prefilled with values (the state's values as the hub passes them on): the rule it breaks, or "".
// The hub cannot open a bundle, so this is its shape only: the opened form takes a prefill (a field sealed to the
// device, no pins field), bundle.form is a form of the manifest with a field sealed to the device, the value is a
// bundle string, and it has room for the text the state prefills. Only the phone checks the text itself (Prefill).
func PrefillProblem(forms map[string]contract.Form, opened contract.Form, values map[string]string,
	b contract.FormBundle) string {
	sealedForm, ok := forms[b.Form]
	switch {
	case !takesPrefill(opened):
		return PrefillRuleOpened
	case !ok || !slices.ContainsFunc(sealedForm.Fields, sealsToDevice):
		return PrefillRuleForm
	case !ValidBundle(b.Value):
		return PrefillRuleShape
	case !BundleHolds(b.Value, PrefillBound(opened, values)):
		return PrefillRuleHolds
	}
	return ""
}

// PrefillPreflight is what the phone checks before Face ID (A2 to A5), with its own state only: opened is the form it
// read, b the offered bundle, own its agree key's id, agree the key ids of the person's iPhones the hub listed
// (the form's device.agree), bundleKey its own bundle key (65 bytes), and hub, module, account and person its own
// session's. "" means: ask for Face ID and open it; otherwise the outcome, decided without Face ID.
func PrefillPreflight(opened contract.Form, b contract.FormBundle, own string, agree []string, bundleKey []byte,
	hub, module, account, person string) string {
	if !takesPrefill(opened) {
		return PrefillNone // A2
	}
	if !reKey.MatchString(b.Form) {
		return PrefillFail // A3
	}
	kid, _, _, err := ParseBundle(b.Value)
	switch {
	case err != nil:
		return PrefillFail // A3
	case kid != own && slices.Contains(agree, kid):
		return PrefillOther // A4
	case kid != own:
		return PrefillGone // A4
	}
	if VerifyBundle(bundleKey, b.Value, hub, module, account, person, b.Form) != nil {
		return PrefillFail // A5: not signed by this phone for this binding
	}
	return ""
}

// PrefillValues is what the phone checks of an opened bundle (C2 to C4) before it fills anything: the opened form
// takes a prefill (its keys unique and of the key form, else ErrFormat), every sealed value is for a field sealed to
// the device of the opened form (type sealed with seal device; C2, else ErrFormat), every bound key is a FieldText
// field of it (C3, else ErrMismatch), and for every FieldText field the state's value equals the bound text byte for
// byte, an absent one as "" (C4, else ErrMismatch). It returns the value of every field sealed to the device ("" for
// one the bundle does not hold).
func PrefillValues(opened contract.Form, values map[string]string, b Bundle) (map[string]string, error) {
	if !takesPrefill(opened) {
		return nil, ErrFormat // its keys are unique, so a field is found by its key alone
	}
	fields := make(map[string]contract.SetupField, len(opened.Fields))
	for _, f := range opened.Fields {
		fields[f.Key] = f
	}
	for k := range b.Values {
		if f, ok := fields[k]; !ok || !sealsToDevice(f) {
			return nil, ErrFormat // C2: a secret never lands in a field sealed elsewhere or sent in the clear
		}
	}
	for k := range b.Bound {
		if f, ok := fields[k]; !ok || f.Type != contract.FieldText {
			return nil, ErrMismatch // C3
		}
	}
	fill := make(map[string]string)
	for _, f := range opened.Fields {
		switch {
		case f.Type == contract.FieldText && !bytes.Equal([]byte(values[f.Key]), []byte(b.Bound[f.Key])):
			return nil, ErrMismatch // C4: compared as bytes, never as canonically equivalent text
		case sealsToDevice(f):
			fill[f.Key] = b.Values[f.Key]
		}
	}
	return fill, nil
}

// Prefill is the phone's whole decision on a bundle b offered with the state of form opened, prefilled with values:
// PrefillPreflight, then (where the phone asks for Face ID) OpenBundle with its agree key priv and PrefillValues. It
// returns the outcome and, for PrefillFill, the values to fill. For the vector and Go clients.
func Prefill(priv *ecdh.PrivateKey, bundleKey []byte, agree []string, opened contract.Form, values map[string]string,
	b contract.FormBundle, hub, module, account, person string) (string, map[string]string) {
	own := KID(priv.PublicKey().Bytes())
	if out := PrefillPreflight(opened, b, own, agree, bundleKey, hub, module, account, person); out != "" {
		return out, nil
	}
	ob, err := OpenBundle(priv, bundleKey, b.Value, hub, module, account, person, b.Form)
	if err != nil {
		return PrefillFail, nil // C1
	}
	fill, err := PrefillValues(opened, values, ob)
	switch {
	case errors.Is(err, ErrMismatch):
		return PrefillMismatch, nil
	case err != nil:
		return PrefillFail, nil
	}
	return PrefillFill, fill
}
