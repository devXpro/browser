package confirm

import (
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"maps"
	"slices"

	"github.com/devXpro/family-hub/pkg/contract"
)

// RequestTuple is what RequestHash hashes: a Tuple of LabelRequest and, in this order, the hub's public URL, the
// module id, the item's acc, person, id, title, the number of lines and each line, code, requires, created_at and
// expires_at; then "0" without a bundle, or "1", the bundle's form and value, the number of expect entries and each
// key and value in byte order of the keys, context and show; then "0" without a receiver, or "1" and the receiver's
// id, name, identity, key, key_exp, key_nonce and key_sig. An item with trust (which never has a bundle) adds, after
// the bundle's "0", "trust" and the trust's id, name and identity; an item without trust adds nothing, so its hash is
// what it was before trust existed. An item with a mint (never with a bundle or trust) adds, after the bundle's "0",
// "mint", the mint's form, the number of values and each key and value, the number of generate rules and each key,
// length, symbols, min, max, max_consecutive and pattern, the number of bound texts and each key and value (keys in
// byte order each time), the context, and "0" without a receiver or "1" and the receiver's seven fields as above; an
// item without a mint adds nothing. Every string is taken exactly as the item carries it (keys and signatures in
// their base64url text), every number in decimal.
func RequestTuple(hub, module string, it contract.OutboxItem) []byte {
	f := []string{LabelRequest, hub, module, it.Account, it.Person, it.ID, it.Title, itoa(int64(len(it.Lines)))}
	f = append(f, it.Lines...)
	f = append(f, it.Code, it.Requires, it.CreatedAt, it.ExpiresAt)
	b := it.Bundle
	if b == nil {
		f = append(f, "0")
		if t := it.Trust; t != nil {
			f = append(f, "trust", t.ID, t.Name, t.Identity)
		}
		if m := it.Mint; m != nil {
			f = appendMint(f, m)
		}
		return strs(f...)
	}
	f = append(f, "1", b.Form, b.Value, itoa(int64(len(b.Expect))))
	f = appendMap(f, b.Expect)
	f = append(f, b.Context, itoa(int64(b.Show)))
	return strs(appendReceiver(f, b.Receiver)...)
}

// appendMap appends the entries of m, each key and value, in byte order of the keys.
func appendMap(f []string, m map[string]string) []string {
	for _, k := range slices.Sorted(maps.Keys(m)) {
		f = append(f, k, m[k])
	}
	return f
}

// appendReceiver appends "0" for no receiver, or "1" and the receiver's fields.
func appendReceiver(f []string, r *contract.ConfirmReceiver) []string {
	if r == nil {
		return append(f, "0")
	}
	return append(f, "1", r.ID, r.Name, r.Identity, r.Key, itoa(r.KeyExp), r.KeyNonce, r.KeySig)
}

// appendMint appends the mint part of RequestTuple.
func appendMint(f []string, m *contract.ConfirmMint) []string {
	f = append(f, "mint", m.Form, itoa(int64(len(m.Values))))
	f = appendMap(f, m.Values)
	f = append(f, itoa(int64(len(m.Generate))))
	for _, k := range slices.Sorted(maps.Keys(m.Generate)) {
		r := m.Generate[k]
		f = append(f, k, itoa(int64(r.Length)), r.Symbols, itoa(int64(r.Min)), itoa(int64(r.Max)),
			itoa(int64(r.MaxConsecutive)), r.Pattern)
	}
	f = append(f, itoa(int64(len(m.Bound))))
	f = appendMap(f, m.Bound)
	f = append(f, m.Context)
	return appendReceiver(f, m.Receiver)
}

// RequestHash is the SHA-256 of RequestTuple: what the phone signs, computed from the confirmation the hub hands it;
// the module computes it from its own item and $HUB_ISSUER, and both must agree.
func RequestHash(hub, module string, it contract.OutboxItem) []byte {
	sum := sha256.Sum256(RequestTuple(hub, module, it))
	return sum[:]
}

// Decision is what the phone signs with its device signing key after Face ID: the request hash, the decision
// (contract.ResultApproved, contract.ResultDenied or contract.ResultFailed), its reason ("" or one of the
// confirmation's reasons), the signing key's id, when (Unix milliseconds) and the envelope ("" without one). Mint is
// whether the item has a mint: then every decision of it is a v2 statement, which also covers the bundle the phone
// made ("" without one).
type Decision struct {
	Request   []byte
	Decision  string
	Reason    string
	DeviceKey string
	DecidedAt int64
	Envelope  string
	Mint      bool
	Bundle    string
}

// Statement is the message the phone signs: a Tuple of LabelDecision, the request hash (32 bytes), the decision, the
// reason, the device key id, decided_at (decimal) and the SHA-256 of the envelope string (32 bytes; an empty field
// without an envelope). For an item with a mint it is a Tuple of LabelDecisionV2 and the same fields, then the
// SHA-256 of the bundle string (32 bytes; an empty field without a bundle). Every other item keeps the v1 statement.
func (d Decision) Statement() []byte {
	label := LabelDecision
	fields := [][]byte{d.Request, []byte(d.Decision), []byte(d.Reason), []byte(d.DeviceKey),
		[]byte(itoa(d.DecidedAt)), digest(d.Envelope)}
	if d.Mint {
		label = LabelDecisionV2
		fields = append(fields, digest(d.Bundle))
	}
	return Tuple(append([][]byte{[]byte(label)}, fields...)...)
}

// digest is the SHA-256 of s, or nothing for an empty s.
func digest(s string) []byte {
	if s == "" {
		return nil
	}
	sum := sha256.Sum256([]byte(s))
	return sum[:]
}

// VerifyAnswer checks the decision of a confirmation as a module (or the hub) can: the result of item it, sent by
// module on hub, carries a device's answer whose key id is its key's, whose request hash is it's, and whose
// signature verifies over the statement of the result's state and reason (v2 for an item with a mint, v1 otherwise);
// an approval of a bundle or a mint for a receiver carries an envelope to the receiver's key, and nothing else carries
// one; an approval of a mint carries the bundle the phone made (ValidBundle), and nothing else carries one. It does
// not tell whether the device key is the person's: the hub checked that against the device it registered, and a
// module that wants to know for itself pins ConfirmAnswer.DevicePub per person on first sight. Nor does it know the
// person's agree keys: the hub checked that a mint's bundle is sealed to the approving phone's, and a module keeps
// BundleKID of it as the record's device.
func VerifyAnswer(hub, module string, it contract.OutboxItem, res contract.NotifyResult) error {
	a := res.Confirm
	if a == nil || a.Via != contract.ViaDevice {
		return fmt.Errorf("confirm: not a device's answer")
	}
	switch res.State {
	case contract.ResultApproved, contract.ResultDenied, contract.ResultFailed:
	default:
		return fmt.Errorf("confirm: %q is no decision", res.State)
	}
	pub, err := DecodeKey(a.DevicePub)
	if err != nil {
		return err
	}
	if KID(pub) != a.DeviceKey {
		return fmt.Errorf("confirm: device_key is not the key id of device_pub")
	}
	want := RequestHash(hub, module, it)
	got, err := Decode(a.Request)
	if err != nil || subtle.ConstantTimeCompare(got, want) != 1 {
		return fmt.Errorf("confirm: the answer is for another request")
	}
	mint := it.Mint != nil
	var receiver *contract.ConfirmReceiver
	switch {
	case it.Bundle != nil:
		receiver = it.Bundle.Receiver
	case mint:
		receiver = it.Mint.Receiver
	}
	approved := res.State == contract.ResultApproved
	envelope := approved && receiver != nil
	switch {
	case envelope && a.Envelope == "":
		return fmt.Errorf("confirm: an approval for a receiver without an envelope")
	case !envelope && a.Envelope != "":
		return fmt.Errorf("confirm: an envelope where none belongs")
	case envelope:
		kid, _, err := ParseEnvelope(a.Envelope)
		if err != nil {
			return err
		}
		key, err := DecodeKey(receiver.Key)
		if err != nil || kid != KID(key) {
			return fmt.Errorf("confirm: the envelope is not sealed to the receiver's key")
		}
	}
	bundle := approved && mint
	switch {
	case bundle && a.Bundle == "":
		return fmt.Errorf("confirm: an approval of a mint without a bundle")
	case !bundle && a.Bundle != "":
		return fmt.Errorf("confirm: a bundle where none belongs")
	case bundle && !ValidBundle(a.Bundle):
		return fmt.Errorf("confirm: the minted bundle is not a bundle sealed to a device")
	}
	sig, err := Decode(a.Sig)
	if err != nil {
		return ErrSignature
	}
	d := Decision{Request: want, Decision: res.State, Reason: res.Reason, DeviceKey: a.DeviceKey,
		DecidedAt: a.DecidedAt, Envelope: a.Envelope, Mint: mint, Bundle: a.Bundle}
	return Verify(pub, d.Statement(), sig)
}
