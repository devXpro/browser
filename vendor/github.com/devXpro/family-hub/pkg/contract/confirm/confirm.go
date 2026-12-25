// Package confirm implements the formats of confirmations (docs/CONTRACT.md, "Confirmations"; docs/PUSH.md,
// "Device keys" and "Confirmations"): the phone's device keys, bundles sealed to the person's own device, the request
// hash and the signed decision, the receiver's signed short-lived key, and the signed envelope.
//
// Every key is NIST P-256. A public key on the wire is base64url without padding of its uncompressed point (X9.63,
// 65 bytes: 0x04 || X || Y), which CryptoKit gives as x963Representation. A signature is ECDSA P-256 with SHA-256 of
// the message, r || s (64 bytes, CryptoKit's rawRepresentation), base64url without padding. Encryption is HPKE
// (RFC 9180), mode base, DHKEM(P-256, HKDF-SHA256), HKDF-SHA256, AES-256-GCM (CryptoKit's
// HPKE.Ciphersuite.P256_SHA256_AES_GCM_256, Go's crypto/hpke), single-shot with an empty aad: the ciphertext is the
// encapsulated key (65 bytes) followed by the AEAD output.
//
// Every signed message and every HPKE info is a Tuple: each field as a 4-byte big-endian length and its bytes, the
// first field a label naming the format and its version. docs/snippets/confirm-vector.json holds vectors that this
// package writes and checks (TestVector), for the iPhone app's tests.
package confirm

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/devXpro/family-hub/pkg/contract"
)

// Sizes of the formats.
const (
	KeyLen      = 65 // an uncompressed P-256 point
	SigLen      = 64 // r || s
	HashLen     = 32 // SHA-256
	kidBytes    = 16 // KID: the first 16 bytes of the key's SHA-256
	fingerBytes = 10 // Fingerprint: the first 10 bytes of the key's SHA-256 (80 bits, 16 base32 characters)

	// MaxReceiverKeyLife is how far in the future a receiver's short-lived key may expire when the phone uses it.
	MaxReceiverKeyLife = time.Hour
)

// Labels of the tuples: the first field of each.
const (
	LabelDeviceKeys  = "fh-device-keys/v1"      // KeysStatement
	LabelReceiverKey = "fh-receiver-key/v1"     // ReceiverKeyStatement
	LabelDeviceSeal  = "fh-dsealed/v1"          // DeviceInfo
	LabelBundleSig   = "fh-dsealed-sig/v1"      // BundleStatement
	LabelRequest     = "fh-confirm/v1"          // RequestHash
	LabelDecision    = "fh-confirm-decision/v1" // Decision.Statement
	LabelDecisionV2  = "fh-confirm-decision/v2" // Decision.Statement of an item with a mint
	LabelEnvelope    = "fh-envelope/v1"         // EnvelopeInfo
	LabelEnvelopeSig = "fh-envelope-sig/v1"     // Envelope.Statement
)

// Errors of the package.
var (
	ErrKey        = errors.New("confirm: not an uncompressed P-256 public key")
	ErrSignature  = errors.New("confirm: the signature does not verify")
	ErrFormat     = errors.New("confirm: not of the expected form")
	ErrOpen       = errors.New("confirm: does not open with this key and binding")
	ErrUnknownKey = errors.New("confirm: sealed to another key")
)

// b64 is the encoding of keys, signatures, hashes and ciphertexts: base64url without padding, strict (no stray bits).
var b64 = base64.RawURLEncoding.Strict()

// Tuple encodes fields unambiguously: each as its length (4 bytes, big endian) and its bytes.
func Tuple(fields ...[]byte) []byte {
	n := 0
	for _, f := range fields {
		n += 4 + len(f)
	}
	out := make([]byte, 0, n)
	for _, f := range fields {
		out = binary.BigEndian.AppendUint32(out, uint32(len(f))) //nolint:gosec // G115: fields are small
		out = append(out, f...)
	}
	return out
}

// strs is Tuple of strings.
func strs(fields ...string) []byte {
	b := make([][]byte, len(fields))
	for i, f := range fields {
		b[i] = []byte(f)
	}
	return Tuple(b...)
}

// itoa is a number as a field: decimal ASCII, no sign for non-negative numbers, no leading zeros.
func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// Encode is base64url without padding, the encoding of every key, signature, hash and ciphertext.
func Encode(b []byte) string { return b64.EncodeToString(b) }

// Decode reverses Encode strictly.
func Decode(s string) ([]byte, error) {
	b, err := b64.DecodeString(s)
	if err != nil {
		return nil, ErrFormat
	}
	return b, nil
}

// DecodeKey decodes a public key of the wire and checks that it is an uncompressed point on P-256.
func DecodeKey(s string) ([]byte, error) {
	b, err := Decode(s)
	if err != nil || len(b) != KeyLen {
		return nil, ErrKey
	}
	if _, err := ecdh.P256().NewPublicKey(b); err != nil {
		return nil, ErrKey
	}
	return b, nil
}

// KID is a key's id: base64url without padding of the first 16 bytes of the SHA-256 of its 65 bytes (22 characters).
func KID(key []byte) string {
	sum := sha256.Sum256(key)
	return Encode(sum[:kidBytes])
}

// Fingerprint is what a person compares: the first 10 bytes of the SHA-256 of the key's 65 bytes in base32
// (RFC 4648, upper case, no padding: 16 characters of A-Z and 2-7), in four groups of four separated by a space,
// e.g. "MFRG GZDF MZTW Q2LK". The phone shows it; a receiver prints it.
func Fingerprint(key []byte) string {
	sum := sha256.Sum256(key)
	s := base32.StdEncoding.EncodeToString(sum[:fingerBytes])
	return s[0:4] + " " + s[4:8] + " " + s[8:12] + " " + s[12:16]
}

// Verify checks sig (r || s) over msg with the ECDSA P-256 public key key (65 bytes).
func Verify(key, msg, sig []byte) error {
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), key)
	if err != nil {
		return ErrKey
	}
	if len(sig) != SigLen {
		return ErrSignature
	}
	h := sha256.Sum256(msg)
	r, s := new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])
	if !ecdsa.Verify(pub, h[:], r, s) {
		return ErrSignature
	}
	return nil
}

// Sign signs msg with priv as the phone and a receiver do: ECDSA P-256 over SHA-256 of msg, r || s. For tests and
// receivers written in Go.
func Sign(priv *ecdsa.PrivateKey, msg []byte) ([]byte, error) {
	h := sha256.Sum256(msg)
	r, s, err := ecdsa.Sign(rand.Reader, priv, h[:])
	if err != nil {
		return nil, err
	}
	sig := make([]byte, SigLen)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return sig, nil
}

// PublicKey is priv's public key as the wire carries it (65 bytes).
func PublicKey(priv *ecdsa.PrivateKey) []byte {
	b, err := priv.PublicKey.Bytes()
	if err != nil {
		panic("confirm: a P-256 key has no encoding: " + err.Error()) // cannot happen for a P-256 key
	}
	return b
}

// DeviceKeys are the public parts of the phone's two Secure Enclave keys, as PUT /api/me/devices/{device} carries
// them under "keys" (docs/PUSH.md, "Device keys").
type DeviceKeys struct {
	// Sign is the ECDSA P-256 signing key (decisions), Agree the P-256 key agreement key (values sealed to the
	// device). Both base64url of the 65-byte point.
	Sign  string `json:"sign"`
	Agree string `json:"agree"`
	// Proof is Sign's signature over KeysStatement(hub, device, sign, agree): the phone holds the signing key, and
	// binds the key agreement key to it, to this hub and to this device id.
	Proof string `json:"proof"`
}

// KeysStatement is what DeviceKeys.Proof signs.
func KeysStatement(hub, device string, sign, agree []byte) []byte {
	return Tuple([]byte(LabelDeviceKeys), []byte(hub), []byte(device), sign, agree)
}

// Check decodes the keys and verifies the proof for device on hub. It returns the two keys.
func (k DeviceKeys) Check(hub, device string) (sign, agree []byte, err error) {
	if sign, err = DecodeKey(k.Sign); err != nil {
		return nil, nil, err
	}
	if agree, err = DecodeKey(k.Agree); err != nil {
		return nil, nil, err
	}
	if string(sign) == string(agree) {
		return nil, nil, ErrKey
	}
	proof, err := Decode(k.Proof)
	if err != nil {
		return nil, nil, ErrSignature
	}
	if err := Verify(sign, KeysStatement(hub, device, sign, agree), proof); err != nil {
		return nil, nil, err
	}
	return sign, agree, nil
}

// ReceiverKeyStatement is what a receiver's identity key signs to vouch for a short-lived key (ConfirmReceiver.KeySig):
// the hub's public URL, the module id, the receiver id, the short-lived key's 65 bytes, its expiry (Unix seconds) and the
// module's nonce for it ("" when none).
func ReceiverKeyStatement(hub, module, receiver string, key []byte, exp int64, nonce string) []byte {
	return Tuple([]byte(LabelReceiverKey), []byte(hub), []byte(module), []byte(receiver), key, []byte(itoa(exp)),
		[]byte(nonce))
}

// CheckReceiverKey does what the phone does before it seals an envelope: the identity key and the short-lived key are
// P-256 points, the short-lived key is not expired at now and expires at most MaxReceiverKeyLife after it, and the
// identity key signed it for this hub, module and receiver. It returns the identity key and the short-lived key. TOFU
// pinning of the identity key is the phone's own (docs/PUSH.md, "Receivers").
func CheckReceiverKey(hub, module string, r contract.ConfirmReceiver, now time.Time) (identity, key []byte, err error) {
	if identity, err = DecodeKey(r.Identity); err != nil {
		return nil, nil, err
	}
	if key, err = DecodeKey(r.Key); err != nil {
		return nil, nil, err
	}
	exp := time.Unix(r.KeyExp, 0)
	if !exp.After(now) || exp.Sub(now) > MaxReceiverKeyLife {
		return nil, nil, ErrKey
	}
	sig, err := Decode(r.KeySig)
	if err != nil {
		return nil, nil, ErrSignature
	}
	if err := Verify(identity, ReceiverKeyStatement(hub, module, r.ID, key, r.KeyExp, r.KeyNonce), sig); err != nil {
		return nil, nil, err
	}
	return identity, key, nil
}

// cut splits "<prefix><kid>.<payload>" into its key id and decoded payload.
func cut(value, prefix string, maxLen int) (kid string, payload []byte, err error) {
	rest, ok := strings.CutPrefix(value, prefix)
	if !ok || len(value) > maxLen {
		return "", nil, ErrFormat
	}
	kid, enc, ok := strings.Cut(rest, ".")
	if !ok || len(kid) != 22 {
		return "", nil, ErrFormat
	}
	if k, err := Decode(kid); err != nil || len(k) != kidBytes {
		return "", nil, ErrFormat
	}
	payload, err = Decode(enc)
	if err != nil {
		return "", nil, ErrFormat
	}
	return kid, payload, nil
}

// pad appends zero bytes to plain up to the next multiple of block (none when it is one already, at least one block).
func pad(plain []byte, block int) []byte {
	n := (len(plain) + block - 1) / block * block
	if n == 0 {
		n = block
	}
	out := make([]byte, n)
	copy(out, plain)
	return out
}

// unpad strips the trailing zero bytes pad added.
func unpad(b []byte) []byte {
	i := len(b)
	for i > 0 && b[i-1] == 0 {
		i--
	}
	return b[:i]
}
