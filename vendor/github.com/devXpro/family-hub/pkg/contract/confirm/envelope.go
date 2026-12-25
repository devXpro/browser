package confirm

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"encoding/json"
	"maps"
	"slices"
)

// The envelope: after the person approved a confirmation whose bundle names a receiver, the phone opens the bundle,
// builds an Envelope, signs it with its device signing key (Envelope.Statement) and seals it to the receiver's
// short-lived key (ConfirmReceiver.Key) with the HPKE info EnvelopeInfo, and sends
// EnvelopePrefix + KID(receiver key) + "." + base64url(enc || ciphertext). The hub passes it to the module in the
// result (ConfirmAnswer.Envelope); the module hands it to its receiver, the only one that can open it. The signature
// inside lets the receiver tell the phone's envelope from one that the module or the hub sealed to its public
// short-lived key: it pins the device signing key the first time.
const (
	EnvelopePrefix   = "fhenv.v1."
	EnvelopeVersion  = 1
	EnvelopePad      = 256  // the JSON is padded with zero bytes to a multiple of it, hiding the values' lengths
	EnvelopeMaxPlain = 4096 // bytes of the JSON before padding; above it the phone answers failed/too_large
	EnvelopeMaxLen   = 6144 // the longest envelope string
)

// Envelope is the plaintext of an envelope: UTF-8 JSON, then zero bytes up to the next multiple of EnvelopePad. A
// receiver strips the trailing zero bytes and parses it; unknown fields are ignored.
type Envelope struct {
	V int `json:"v"` // EnvelopeVersion
	// Confirm is the module's item id of the confirmation (OutboxItem.ID).
	Confirm string `json:"confirm"`
	// Request is the request hash the phone signed (RequestHash), base64url without padding.
	Request string `json:"request"`
	// Context is the module's ConfirmBundle.Context, unchanged.
	Context string `json:"context"`
	// Values and Bound are the opened bundle's (Bundle.Values, Bundle.Bound).
	Values map[string]string `json:"values"`
	Bound  map[string]string `json:"bound,omitempty"`
	// ApprovedAt is when the person approved, Unix milliseconds of the phone's clock.
	ApprovedAt int64 `json:"approved_at"`
	// Mint is set by the phone only on the envelope of a mint (contract.ConfirmMint), never on one opened from a
	// stored bundle: the receiver tells a fresh value from a stored one by it, not by the module's Context.
	Mint bool `json:"mint,omitempty"`
	// DevicePub is the phone's device signing key (base64url of the 65-byte point), Sig its signature over
	// Statement (r||s, base64url).
	DevicePub string `json:"device_pub"`
	Sig       string `json:"sig"`
}

// Statement is what Envelope.Sig signs: a Tuple of LabelEnvelopeSig, the hub, the module, the receiver id, the
// short-lived key's id, the confirmation id, the request hash, the context, the number of values and each value's
// key and value in byte order of the keys, the same for the bound values, and approved_at (decimal); for a mint's
// envelope (Mint) one more field, "mint". An envelope without Mint has exactly the statement it had before Mint existed.
func (e Envelope) Statement(hub, module, receiver, keyKID string) []byte {
	f := []string{LabelEnvelopeSig, hub, module, receiver, keyKID, e.Confirm, e.Request, e.Context}
	for _, m := range []map[string]string{e.Values, e.Bound} {
		f = append(f, itoa(int64(len(m))))
		for _, k := range slices.Sorted(maps.Keys(m)) {
			f = append(f, k, m[k])
		}
	}
	f = append(f, itoa(e.ApprovedAt))
	if e.Mint {
		f = append(f, "mint")
	}
	return strs(f...)
}

// EnvelopeInfo is the HPKE info of an envelope for receiver of module on hub, sealed to the short-lived key keyKID,
// for the confirmation with the module's item id confirmID.
func EnvelopeInfo(hub, module, receiver, keyKID, confirmID string) []byte {
	return strs(LabelEnvelope, hub, module, receiver, keyKID, confirmID)
}

// SealEnvelope does what the phone does: it signs e with the device signing key sign (setting DevicePub and Sig) and
// seals it to the receiver's short-lived key (65 bytes) for receiver of module on hub; e.Confirm is the
// confirmation's item id. An envelope above EnvelopeMaxPlain is ErrFormat (the phone's failed/too_large). For tests
// and for clients written in Go.
func SealEnvelope(sign *ecdsa.PrivateKey, key []byte, e Envelope, hub, module, receiver string) (string, error) {
	kid := KID(key)
	e.DevicePub = Encode(PublicKey(sign))
	sig, err := Sign(sign, e.Statement(hub, module, receiver, kid))
	if err != nil {
		return "", err
	}
	e.Sig = Encode(sig)
	plain, err := json.Marshal(e)
	if err != nil || len(plain) > EnvelopeMaxPlain {
		return "", ErrFormat
	}
	ct, err := sealTo(key, EnvelopeInfo(hub, module, receiver, kid, e.Confirm), pad(plain, EnvelopePad))
	if err != nil {
		return "", err
	}
	return EnvelopePrefix + kid + "." + Encode(ct), nil
}

// ParseEnvelope splits an envelope into the receiver key's id and the ciphertext. It checks the form only.
func ParseEnvelope(value string) (kid string, ciphertext []byte, err error) {
	kid, ciphertext, err = cut(value, EnvelopePrefix, EnvelopeMaxLen)
	if err != nil {
		return "", nil, err
	}
	body := len(ciphertext) - encLen - tagLen
	if body < EnvelopePad || body%EnvelopePad != 0 || body > EnvelopeMaxPlain {
		return "", nil, ErrFormat
	}
	return kid, ciphertext, nil
}

// OpenEnvelope does what a receiver does: it opens value with its short-lived private key priv, as receiver of
// module on hub, for the confirmation confirmID, checks that the envelope names that confirmation and that its
// signature verifies with its DevicePub. A value sealed to another key gives ErrUnknownKey, a bad signature
// ErrSignature, anything else ErrOpen. The receiver still checks DevicePub against the device keys it pinned, Context
// against what it asked for, Mint against what it asked for (values it asked the phone to make only from an envelope
// with Mint, stored values only from one without), and overwrites the values after use.
func OpenEnvelope(priv *ecdh.PrivateKey, value, hub, module, receiver, confirmID string) (Envelope, error) {
	kid, ct, err := ParseEnvelope(value)
	if err != nil {
		return Envelope{}, err
	}
	if kid != KID(priv.PublicKey().Bytes()) {
		return Envelope{}, ErrUnknownKey
	}
	plain, err := openWith(priv, EnvelopeInfo(hub, module, receiver, kid, confirmID), ct)
	if err != nil {
		return Envelope{}, err
	}
	var e Envelope
	if err := json.Unmarshal(unpad(plain), &e); err != nil || e.V != EnvelopeVersion || e.Confirm != confirmID {
		return Envelope{}, ErrOpen
	}
	pub, err := DecodeKey(e.DevicePub)
	if err != nil {
		return Envelope{}, ErrSignature
	}
	sig, err := Decode(e.Sig)
	if err != nil {
		return Envelope{}, ErrSignature
	}
	if err := Verify(pub, e.Statement(hub, module, receiver, kid), sig); err != nil {
		return Envelope{}, err
	}
	return e, nil
}
