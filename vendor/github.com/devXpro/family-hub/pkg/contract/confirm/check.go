package confirm

import (
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/devXpro/family-hub/pkg/contract"
)

var (
	reCode     = regexp.MustCompile(`^[A-Z0-9]{4,8}$`)
	reNonce    = regexp.MustCompile(`^[A-Za-z0-9._:-]{0,64}$`)
	reReceiver = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)
)

// CheckItem reports the first rule of a confirmation (an OutboxItem of kind contract.NotifyConfirm) that it breaks,
// beyond the rules every item follows (id, acc, person, kind declared, created_at): the texts are clean as written,
// the code, requires and the expiry, and the shape of a bundle. The error names fields, never their values.
// It does not verify the receiver's key signature: the phone does (CheckReceiverKey), and refuses a bad one.
func CheckItem(it contract.OutboxItem) error {
	if it.Kind != contract.NotifyConfirm {
		return fmt.Errorf("kind is not %q", contract.NotifyConfirm)
	}
	if err := cleanText("title", it.Title, 1, contract.ItemMaxTitle); err != nil {
		return err
	}
	if len(it.Lines) > contract.ConfirmMaxLines {
		return fmt.Errorf("lines has more than %d lines", contract.ConfirmMaxLines)
	}
	for i, l := range it.Lines {
		if err := cleanText(fmt.Sprintf("lines[%d]", i), l, 1, contract.ConfirmMaxLine); err != nil {
			return err
		}
	}
	switch {
	case it.Subtitle != "" || it.Body != "" || it.Speech != "" || it.URL != "" || it.Urgent || it.RingFor != 0:
		return fmt.Errorf("a confirmation has no subtitle, body, speech, url, urgent or ring_for")
	case !reCode.MatchString(it.Code):
		return fmt.Errorf("code must match %s", reCode)
	case it.Requires != contract.RequiresDevice && it.Requires != contract.RequiresAny:
		return fmt.Errorf("requires must be %q or %q", contract.RequiresDevice, contract.RequiresAny)
	}
	if it.Trust != nil {
		if err := checkTrust(it); err != nil {
			return err
		}
	}
	created, err := time.Parse(time.RFC3339, it.CreatedAt)
	if err != nil {
		return fmt.Errorf("created_at is not RFC 3339")
	}
	expires, err := time.Parse(time.RFC3339, it.ExpiresAt)
	if err != nil {
		return fmt.Errorf("expires_at is required and must be RFC 3339")
	}
	if life := expires.Sub(created); life < contract.ConfirmLifeMin*time.Second || life > contract.ConfirmLifeMax*time.Second {
		return fmt.Errorf("expires_at must be %d to %d seconds after created_at", contract.ConfirmLifeMin,
			contract.ConfirmLifeMax)
	}
	if it.Bundle != nil {
		if it.Requires != contract.RequiresDevice {
			return fmt.Errorf("a bundle requires %q", contract.RequiresDevice)
		}
		if err := checkBundle(*it.Bundle); err != nil {
			return err
		}
	}
	return nil
}

// CheckClock reports whether confirmation it (already well formed, CheckItem) lives within the hub's clock at now:
// created_at at most contract.ConfirmClockSkew seconds ahead of it, and expires_at at most that far past
// contract.ConfirmLifeMax seconds from it. CheckItem alone bounds only the span between the two times, so a module
// could write times a year ahead and keep a confirmation open (and approvable) for that long. The strings stay as
// written: the phone hashes them.
func CheckClock(it contract.OutboxItem, now time.Time) error {
	created, err := time.Parse(time.RFC3339, it.CreatedAt)
	if err != nil {
		return fmt.Errorf("created_at is not RFC 3339")
	}
	expires, err := time.Parse(time.RFC3339, it.ExpiresAt)
	if err != nil {
		return fmt.Errorf("expires_at is required and must be RFC 3339")
	}
	skew := contract.ConfirmClockSkew * time.Second
	if created.After(now.Add(skew)) {
		return fmt.Errorf("created_at is in the future")
	}
	if expires.After(now.Add(contract.ConfirmLifeMax*time.Second + skew)) {
		return fmt.Errorf("expires_at is more than %d seconds ahead", contract.ConfirmLifeMax)
	}
	return nil
}

func checkBundle(b contract.ConfirmBundle) error {
	switch {
	case !reKey.MatchString(b.Form):
		return fmt.Errorf("bundle.form must match %s", reKey)
	case !ValidBundle(b.Value):
		return fmt.Errorf("bundle.value is not a bundle sealed to a device")
	case len(b.Expect) > contract.ConfirmMaxExpect:
		return fmt.Errorf("bundle.expect has more than %d entries", contract.ConfirmMaxExpect)
	case (b.Receiver == nil) == (b.Show == 0):
		return fmt.Errorf("a bundle has exactly one of receiver and show")
	case b.Show < 0 || b.Show > contract.ConfirmMaxShow:
		return fmt.Errorf("bundle.show must be 1 to %d seconds", contract.ConfirmMaxShow)
	case b.Receiver == nil && b.Context != "":
		return fmt.Errorf("bundle.context goes with a receiver only")
	}
	for k, v := range b.Expect {
		if !reKey.MatchString(k) {
			return fmt.Errorf("a key of bundle.expect does not match %s", reKey)
		}
		if err := cleanText("bundle.expect."+k, v, 0, contract.ConfirmMaxExpectValue); err != nil ||
			len(v) > contract.ConfirmMaxExpectValue {
			return fmt.Errorf("bundle.expect.%s must be at most %d bytes of clean text", k, contract.ConfirmMaxExpectValue)
		}
	}
	if len(b.Context) > contract.ConfirmMaxContext || strings.IndexFunc(b.Context, func(c rune) bool {
		return c < 0x20 || c > 0x7e
	}) >= 0 {
		return fmt.Errorf("bundle.context must be at most %d bytes of printable ASCII", contract.ConfirmMaxContext)
	}
	if b.Receiver == nil {
		return nil
	}
	rc := *b.Receiver
	switch {
	case !reReceiver.MatchString(rc.ID):
		return fmt.Errorf("bundle.receiver.id must match %s", reReceiver)
	case !reNonce.MatchString(rc.KeyNonce):
		return fmt.Errorf("bundle.receiver.key_nonce must match %s", reNonce)
	case rc.KeyExp <= 0:
		return fmt.Errorf("bundle.receiver.key_exp is required")
	}
	if err := cleanText("bundle.receiver.name", rc.Name, 1, contract.ConfirmMaxReceiverName); err != nil {
		return err
	}
	identity, err := DecodeKey(rc.Identity)
	if err != nil {
		return fmt.Errorf("bundle.receiver.identity is not a P-256 public key")
	}
	key, err := DecodeKey(rc.Key)
	if err != nil {
		return fmt.Errorf("bundle.receiver.key is not a P-256 public key")
	}
	if string(identity) == string(key) {
		return fmt.Errorf("bundle.receiver.key must differ from its identity")
	}
	if sig, err := Decode(rc.KeySig); err != nil || len(sig) != SigLen {
		return fmt.Errorf("bundle.receiver.key_sig must be a 64-byte signature")
	}
	return nil
}

// cleanText checks that s is valid UTF-8 of minRunes..maxRunes characters, not blank, and holds no control character
// (Cc), no line or paragraph separator and no format character (Cf) but the zero-width joiner and non-joiner. The hub
// refuses such a text in a confirmation rather than cleaning it, since the phone signs the text as written.
func cleanText(field, s string, minRunes, maxRunes int) error {
	n := utf8.RuneCountInString(s)
	if !utf8.ValidString(s) || n < minRunes || n > maxRunes || minRunes > 0 && strings.TrimSpace(s) == "" {
		return fmt.Errorf("%s must be %d to %d characters", field, minRunes, maxRunes)
	}
	if strings.IndexFunc(s, func(r rune) bool {
		return r == '\u2028' || r == '\u2029' || unicode.Is(unicode.Cc, r) ||
			unicode.Is(unicode.Cf, r) && r != '\u200c' && r != '\u200d'
	}) >= 0 {
		return fmt.Errorf("%s holds a control, format or line separator character", field)
	}
	return nil
}

// checkTrust checks an item's trust: it needs RequiresDevice and no bundle, and its id, name and identity follow a
// receiver's rules.
func checkTrust(it contract.OutboxItem) error {
	t := *it.Trust
	switch {
	case it.Requires != contract.RequiresDevice:
		return fmt.Errorf("trust requires %q", contract.RequiresDevice)
	case it.Bundle != nil:
		return fmt.Errorf("a confirmation has at most one of bundle and trust")
	case !reReceiver.MatchString(t.ID):
		return fmt.Errorf("trust.id must match %s", reReceiver)
	}
	if err := cleanText("trust.name", t.Name, 1, contract.ConfirmMaxReceiverName); err != nil {
		return err
	}
	if _, err := DecodeKey(t.Identity); err != nil {
		return fmt.Errorf("trust.identity is not a P-256 public key")
	}
	return nil
}
