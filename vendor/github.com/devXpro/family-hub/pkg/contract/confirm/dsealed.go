package confirm

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/hpke"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Bundles (contract.SealDevice): a module form whose fields are sealed to the device is filled in the iPhone app
// only. For one submission the app seals every such field that has a value, together with every text field of the
// submission (bound in), as one Bundle to its own key agreement key, never to a key it got from the network, signs
// the ciphertext with its bundle key, and sends
// DevicePrefix + KID(agree key) + "." + base64url(enc || ciphertext) + "." + base64url(sig).
//
// The HPKE info (DeviceInfo) binds the bundle to the hub, the module, the account, the person, the form and the key,
// so the values of two submissions, two forms, two people or two modules cannot be mixed. HPKE base mode does not
// say who sealed: anyone with the public agree key could seal a bundle of their own. The signature does: the bundle
// key is a third P-256 key of the phone's, in its Secure Enclave without biometry, made with the device keys, never
// registered with the hub and never leaving the phone, so only that phone can make a signature it accepts. It signs
// BundleStatement, the binding and the SHA-256 of the ciphertext, never a plaintext value: whoever holds a bundle
// cannot test guesses of its values against the signature. The phone verifies it with its own bundle key before it
// opens anything, and refuses a bundle it did not make (failed/open).
//
// The hub passes nothing else for such a form (ValidBundle, the shape of the signature included, and the key id must
// be the agree key of a device of that person); the module stores the bundle string as it came and cannot open it;
// the phone opens it again only for the same module, account and person, after Face ID: for a confirmation
// (docs/CONTRACT.md, "Confirmations") or to prefill a form of that module the person opened, next to exactly the text
// it binds (docs/CONTRACT.md, "Sealed prefill"; Prefill).
const (
	DevicePrefix      = "dsealed.v2."
	BundleVersion     = 1
	BundleMaxPlain    = 2048 // bytes of the bundle's JSON before padding
	BundlePad         = 256  // the JSON is padded with zero bytes to a multiple of it, hiding the values' lengths
	DeviceMaxValueLen = 3072 // the longest bundle string: prefix, key id, a padded BundleMaxPlain and the signature
)

// The ids of the HPKE suite, as RFC 9180 numbers them.
const (
	KEMID  = 0x0010 // DHKEM(P-256, HKDF-SHA256)
	KDFID  = 0x0001 // HKDF-SHA256
	AEADID = 0x0002 // AES-256-GCM
)

// encLen is the size of the encapsulated key of DHKEM(P-256), tagLen of the AES-GCM tag.
const (
	encLen = 65
	tagLen = 16
)

// reKey is a form or form field id (the manifest's ^[a-z][a-z0-9_]{0,31}$).
var reKey = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// Bundle is the plaintext of a bundle: UTF-8 JSON, then zero bytes up to the next multiple of BundlePad.
type Bundle struct {
	V int `json:"v"` // BundleVersion
	// Values are the fields sealed to the device that the person filled in, form field key -> value; at least one.
	Values map[string]string `json:"values"`
	// Bound are the submission's text fields as they were sent to the module, key -> value (empty ones left out).
	Bound map[string]string `json:"bound,omitempty"`
}

// check reports whether b may be sealed: the version, at least one value, keys of the form of a field key, valid
// UTF-8 without NUL.
func (b Bundle) check() error {
	if b.V != BundleVersion || len(b.Values) == 0 {
		return ErrFormat
	}
	for _, m := range []map[string]string{b.Values, b.Bound} {
		for k, v := range m {
			if !reKey.MatchString(k) || !utf8.ValidString(v) || bytes.IndexByte([]byte(v), 0) >= 0 {
				return ErrFormat
			}
		}
	}
	return nil
}

// DeviceInfo is the HPKE info of a bundle sealed to the device key kid for form of person in account, at module on
// hub (the hub's public URL, as the identity's iss).
func DeviceInfo(hub, module, account, person, form, kid string) []byte {
	return strs(LabelDeviceSeal, hub, module, account, person, form, kid)
}

// BundleStatement is what a bundle's signature signs: a Tuple of LabelBundleSig, the hub, the module, the account, the
// person, the form, the agree key's id and the SHA-256 of the ciphertext (enc || AEAD output, 32 raw bytes).
func BundleStatement(hub, module, account, person, form, kid string, ciphertext []byte) []byte {
	sum := sha256.Sum256(ciphertext)
	return Tuple([]byte(LabelBundleSig), []byte(hub), []byte(module), []byte(account), []byte(person), []byte(form),
		[]byte(kid), sum[:])
}

// ParseBundle splits a bundle string into the key id, the ciphertext (enc || AEAD output) and the signature (r || s).
// It checks the form and the sizes only: a bundle without a signature, or with one that is not 64 bytes, is
// ErrFormat; whether the signature verifies is VerifyBundle's.
func ParseBundle(value string) (kid string, ciphertext, sig []byte, err error) {
	rest, enc, ok := cutLast(value, ".")
	if !ok || len(value) > DeviceMaxValueLen {
		return "", nil, nil, ErrFormat
	}
	if sig, err = Decode(enc); err != nil || len(sig) != SigLen {
		return "", nil, nil, ErrFormat
	}
	kid, ciphertext, err = cut(rest, DevicePrefix, DeviceMaxValueLen)
	if err != nil {
		return "", nil, nil, err
	}
	body := len(ciphertext) - encLen - tagLen
	if body < BundlePad || body%BundlePad != 0 || body > BundleMaxPlain {
		return "", nil, nil, ErrFormat
	}
	return kid, ciphertext, sig, nil
}

// cutLast splits s around the last sep.
func cutLast(s, sep string) (before, after string, ok bool) {
	i := strings.LastIndex(s, sep)
	if i < 0 {
		return s, "", false
	}
	return s[:i], s[i+len(sep):], true
}

// ValidBundle reports whether value is a bundle string, its signature's shape included (the hub cannot verify it:
// only the phone holds the bundle key). Nothing else may stand for a form's fields sealed to the device: a plaintext,
// a value sealed to the module, an unsigned bundle, an empty string.
func ValidBundle(value string) bool {
	_, _, _, err := ParseBundle(value)
	return err == nil
}

// BundleKID is the key id of the device key a bundle is sealed to, "" for no bundle: the hub pushes a confirmation of
// the bundle only to the device that holds that key, and a module may keep it to show which phone holds a record.
func BundleKID(value string) string {
	kid, _, _, err := ParseBundle(value)
	if err != nil {
		return ""
	}
	return kid
}

// VerifyBundle does what the phone does before it opens a bundle: value is a bundle string whose signature, by the
// bundle key bundleKey (65 bytes, the phone's own), verifies over BundleStatement for form of person in account, at
// module on hub. A bundle signed by another key, or for another binding, is ErrSignature.
func VerifyBundle(bundleKey []byte, value, hub, module, account, person, form string) error {
	kid, ct, sig, err := ParseBundle(value)
	if err != nil {
		return err
	}
	return Verify(bundleKey, BundleStatement(hub, module, account, person, form, kid, ct), sig)
}

// suite is the HPKE suite of the package.
func suite() (hpke.KDF, hpke.AEAD) { return hpke.HKDFSHA256(), hpke.AES256GCM() }

// sealTo seals plain to the P-256 key agreement key key with info.
func sealTo(key, info, plain []byte) ([]byte, error) {
	pub, err := hpke.DHKEM(ecdh.P256()).NewPublicKey(key)
	if err != nil {
		return nil, ErrKey
	}
	kdf, aead := suite()
	ct, err := hpke.Seal(pub, kdf, aead, info, plain)
	if err != nil {
		return nil, fmt.Errorf("confirm: seal: %w", err)
	}
	return ct, nil
}

// openWith opens ciphertext with priv and info.
func openWith(priv *ecdh.PrivateKey, info, ciphertext []byte) ([]byte, error) {
	k, err := hpke.NewDHKEMPrivateKey(priv)
	if err != nil {
		return nil, ErrKey
	}
	kdf, aead := suite()
	plain, err := hpke.Open(k, kdf, aead, info, ciphertext)
	if err != nil {
		return nil, ErrOpen
	}
	return plain, nil
}

// SealBundle does what the iPhone app does for one submission of a form with fields sealed to the device: it seals b
// to the device's key agreement key agree (65 bytes) for form of person in account, at module on hub, and signs the
// result with the device's bundle key sign. For tests and for clients written in Go.
func SealBundle(sign *ecdsa.PrivateKey, agree []byte, b Bundle, hub, module, account, person, form string) (string, error) {
	if err := b.check(); err != nil || !reKey.MatchString(form) {
		return "", ErrFormat
	}
	plain, err := json.Marshal(b)
	if err != nil || len(plain) > BundleMaxPlain {
		return "", ErrFormat
	}
	kid := KID(agree)
	ct, err := sealTo(agree, DeviceInfo(hub, module, account, person, form, kid), pad(plain, BundlePad))
	if err != nil {
		return "", err
	}
	sig, err := Sign(sign, BundleStatement(hub, module, account, person, form, kid, ct))
	if err != nil {
		return "", err
	}
	return DevicePrefix + kid + "." + Encode(ct) + "." + Encode(sig), nil
}

// OpenBundle does what the phone does with the bundle of a confirmation: it verifies value's signature with the
// device's own bundle key bundleKey (VerifyBundle), and only then opens it with the device's key agreement key priv
// for form of person in account, at module on hub. A bundle sealed to another key gives ErrUnknownKey, one the phone
// did not sign (or signed for another binding) ErrSignature, one bound to anything else ErrOpen. The caller owns the
// values and overwrites them after use.
func OpenBundle(priv *ecdh.PrivateKey, bundleKey []byte, value, hub, module, account, person, form string) (Bundle, error) {
	kid, ct, _, err := ParseBundle(value)
	if err != nil {
		return Bundle{}, err
	}
	if kid != KID(priv.PublicKey().Bytes()) {
		return Bundle{}, ErrUnknownKey
	}
	if err := VerifyBundle(bundleKey, value, hub, module, account, person, form); err != nil {
		return Bundle{}, err
	}
	plain, err := openWith(priv, DeviceInfo(hub, module, account, person, form, kid), ct)
	if err != nil {
		return Bundle{}, err
	}
	var b Bundle
	if err := json.Unmarshal(unpad(plain), &b); err != nil || b.check() != nil {
		return Bundle{}, ErrOpen
	}
	return b, nil
}

// BundleHolds reports whether bundle string value has room for bound: whether the JSON of a bundle that binds exactly
// these values, with the fewest bytes a value can take, fits the plaintext the bundle carries (its padded length).
// Nobody but the phone can open a bundle, so this is all the hub can check of what the app bound into one: a bundle
// too small for the text fields of its submission was not sealed with them. The phone checks the bound values
// exactly, as a confirmation's expect (CheckExpect). JSON escapes only make a value longer, so the check never refuses
// a bundle the app sealed as it should.
func BundleHolds(value string, bound map[string]string) bool {
	_, ct, _, err := ParseBundle(value)
	if err != nil {
		return false
	}
	return minBundleJSON(bound) <= len(ct)-encLen-tagLen
}

// minBundleJSON is the fewest bytes of the JSON of a Bundle that binds bound: its version, one value of a one-letter
// key and an empty value, and bound as compact JSON without an escape.
func minBundleJSON(bound map[string]string) int {
	n := len(`{"v":1,"values":{"a":""}}`)
	if len(bound) == 0 {
		return n
	}
	n += len(`,"bound":{}`) + len(bound) - 1 // the commas between the entries
	for k, v := range bound {
		n += len(`"":""`) + len(k) + len(v)
	}
	return n
}

// CheckExpect does what the phone does before it opens anything further: every expected value is the bundle's bound
// value of that key, exactly. A mismatch is contract.ReasonMismatch.
func CheckExpect(b Bundle, expect map[string]string) bool {
	for k, v := range expect {
		got, ok := b.Bound[k]
		if !ok || got != v {
			return false
		}
	}
	return true
}
