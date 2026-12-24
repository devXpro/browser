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
// what it was before trust existed. Every string is taken exactly as the item carries it (keys and signatures in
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
		return strs(f...)
	}
	f = append(f, "1", b.Form, b.Value, itoa(int64(len(b.Expect))))
	for _, k := range slices.Sorted(maps.Keys(b.Expect)) {
		f = append(f, k, b.Expect[k])
	}
	f = append(f, b.Context, itoa(int64(b.Show)))
	if r := b.Receiver; r == nil {
		f = append(f, "0")
	} else {
		f = append(f, "1", r.ID, r.Name, r.Identity, r.Key, itoa(r.KeyExp), r.KeyNonce, r.KeySig)
	}
	return strs(f...)
}

// RequestHash is the SHA-256 of RequestTuple: what the phone signs, computed from the confirmation the hub hands it;
// the module computes it from its own item and $HUB_ISSUER, and both must agree.
func RequestHash(hub, module string, it contract.OutboxItem) []byte {
	sum := sha256.Sum256(RequestTuple(hub, module, it))
	return sum[:]
}

// Decision is what the phone signs with its device signing key after Face ID: the request hash, the decision
// (contract.ResultApproved, contract.ResultDenied or contract.ResultFailed), its reason ("" or one of the
// confirmation's reasons), the signing key's id, when (Unix milliseconds) and the envelope ("" without one).
type Decision struct {
	Request   []byte
	Decision  string
	Reason    string
	DeviceKey string
	DecidedAt int64
	Envelope  string
}

// Statement is the message the phone signs: a Tuple of LabelDecision, the request hash (32 bytes), the decision, the
// reason, the device key id, decided_at (decimal) and the SHA-256 of the envelope string (32 bytes; an empty field
// without an envelope).
func (d Decision) Statement() []byte {
	var env []byte
	if d.Envelope != "" {
		sum := sha256.Sum256([]byte(d.Envelope))
		env = sum[:]
	}
	return Tuple([]byte(LabelDecision), d.Request, []byte(d.Decision), []byte(d.Reason), []byte(d.DeviceKey),
		[]byte(itoa(d.DecidedAt)), env)
}

// VerifyAnswer checks the decision of a confirmation as a module (or the hub) can: the result of item it, sent by
// module on hub, carries a device's answer whose key id is its key's, whose request hash is it's, and whose
// signature verifies over the statement of the result's state and reason; an approval of a bundle for a receiver carries
// an envelope to the receiver's key, and nothing else carries one. It does not tell whether the device key is the
// person's: the hub checked that against the device it registered, and a module that wants to know for itself pins
// ConfirmAnswer.DevicePub per person on first sight.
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
	envelope := res.State == contract.ResultApproved && it.Bundle != nil && it.Bundle.Receiver != nil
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
		key, err := DecodeKey(it.Bundle.Receiver.Key)
		if err != nil || kid != KID(key) {
			return fmt.Errorf("confirm: the envelope is not sealed to the receiver's key")
		}
	}
	sig, err := Decode(a.Sig)
	if err != nil {
		return ErrSignature
	}
	d := Decision{Request: want, Decision: res.State, Reason: res.Reason, DeviceKey: a.DeviceKey,
		DecidedAt: a.DecidedAt, Envelope: a.Envelope}
	return Verify(pub, d.Statement(), sig)
}
