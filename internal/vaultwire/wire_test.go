package vaultwire_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/devXpro/family-hub/pkg/contract/confirm"

	wire "github.com/devXpro/browser/internal/vaultwire"
)

func TestSignVerify(t *testing.T) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub := confirm.PublicKey(k)
	payload := wire.Poll{Common: wire.Common{Rcv: "rcv_x", Cap: "c", TS: 1, N: wire.Nonce()}, Wait: 25}
	b, err := wire.Sign(k, wire.OpPoll, payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := wire.VerifyBody(pub, wire.OpPoll, b); err != nil {
		t.Fatal(err)
	}
	// The signature names the op: a poll body is not a report.
	if wire.VerifyBody(pub, wire.OpReport, b) == nil {
		t.Fatal("verified for another op")
	}
	// Any change to the payload breaks it.
	raw, _ := base64.RawURLEncoding.DecodeString(b.P)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	m["wait"] = 0
	raw, _ = json.Marshal(m)
	if wire.VerifyBody(pub, wire.OpPoll, wire.Body{P: base64.RawURLEncoding.EncodeToString(raw), S: b.S}) == nil {
		t.Fatal("verified a changed payload")
	}
	if string(wire.Message("poll", "abc")) != "fh-vault/v1\npoll\nabc" {
		t.Fatal("message layout")
	}
}

func TestPayloadLimit(t *testing.T) {
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	big := make([]byte, wire.MaxPayload)
	if _, err := wire.Sign(k, wire.OpReport, map[string]string{"x": string(big)}); err == nil {
		t.Fatal("signed an oversized payload")
	}
}

// The shapes both sides read and write: the JSON keys are the contract between vault and vaultd.
func TestJSONShapes(t *testing.T) {
	for _, c := range []struct {
		v    any
		want string
	}{
		{wire.PairAnswer{Rcv: "r", Cap: "c", Name: "mac", Fingerprint: "f", Hub: "https://hub.example.com"},
			`{"rcv":"r","cap":"c","name":"mac","fingerprint":"f","hub":"https://hub.example.com"}`},
		{wire.PairAnswer{Rcv: "r", Cap: "c", Name: "mac", Fingerprint: "f"}, `{"rcv":"r","cap":"c","name":"mac","fingerprint":"f"}`},
		{wire.Event{Type: wire.EventKeyNeeded, Req: "lr_x", Round: 2, NotAfter: 9},
			`{"type":"key_needed","req":"lr_x","round":2,"not_after":9}`},
		{wire.Report{Common: wire.Common{Rcv: "r", Cap: "c", TS: 1, N: "n"}, Req: "lr_x", Outcome: wire.OutcomeDone},
			`{"rcv":"r","cap":"c","ts":1,"n":"n","req":"lr_x","outcome":"done"}`},
		{wire.RepairAnswer{Status: wire.RepairPending}, `{"status":"pending"}`},
		// A sign-up (v1.4): key_needed with its mode, site and login; the key that echoes the mode with the field's rules.
		{wire.Event{Type: wire.EventKeyNeeded, Req: "lr_x", Round: 2, NotAfter: 9, Target: "paseo:a/b",
			Mode: wire.ModeSignup, Site: "https://example.com", Login: "alice@example.com"},
			`{"type":"key_needed","req":"lr_x","round":2,"not_after":9,"target":"paseo:a/b","mode":"signup","site":"https://example.com","login":"alice@example.com"}`},
		{wire.Key{Common: wire.Common{Rcv: "r", Cap: "c", TS: 1, N: "n"}, Req: "lr_x", Round: 2, Kid: "k", Pub: "p",
			NotAfter: 9, Sig: "s", Mode: wire.ModeSignup, Rules: &wire.Rules{MinLength: 8, MaxLength: 32, //nolint:gosec // G101: a form's passwordrules, no credential
				Pattern: "[A-Za-z0-9]+", PasswordRules: "minlength: 8; required: digit;"}},
			`{"rcv":"r","cap":"c","ts":1,"n":"n","req":"lr_x","round":2,"kid":"k","pub":"p","not_after":9,"sig":"s","mode":"signup","rules":{"min_length":8,"max_length":32,"pattern":"[A-Za-z0-9]+","password_rules":"minlength: 8; required: digit;"}}`},
		{wire.Key{Common: wire.Common{Rcv: "r", Cap: "c", TS: 1, N: "n"}, Req: "lr_x", Round: 2, Kid: "k", Pub: "p",
			NotAfter: 9, Sig: "s", Mode: wire.ModeSignup, Rules: &wire.Rules{}},
			`{"rcv":"r","cap":"c","ts":1,"n":"n","req":"lr_x","round":2,"kid":"k","pub":"p","not_after":9,"sig":"s","mode":"signup","rules":{}}`},
		{wire.Report{Common: wire.Common{Rcv: "r", Cap: "c", TS: 1, N: "n"}, Req: "lr_x",
			Outcome: wire.OutcomeNoSignupForm, Detail: "current_password"},
			`{"rcv":"r","cap":"c","ts":1,"n":"n","req":"lr_x","outcome":"no_signup_form","detail":"current_password"}`},
		// A sealed receiver (§8.10): its pair_start, with its instance id, and the paired answer, which has no ticket.
		{wire.PairStart{Pub: "k", Name: "browser", Backends: []string{wire.BackendBrowser}, Mode: wire.ModeSealed, TS: 1,
			N: "n", Inst: "i"},
			`{"pub":"k","name":"browser","backends":["browser"],"mode":"sealed","ts":1,"n":"n","inst":"i"}`},
		{wire.PairWaitAnswer{Status: wire.PairPaired, Name: "browser", Rcv: "r", Cap: "c", Fingerprint: "f",
			Hub: "https://hub.example.com", Device: "d"},
			`{"status":"paired","name":"browser","rcv":"r","cap":"c","fingerprint":"f","hub":"https://hub.example.com","device":"d"}`},
	} {
		got, err := json.Marshal(c.v)
		if err != nil || string(got) != c.want {
			t.Errorf("%T: %s (%v), want %s", c.v, got, err, c.want)
		}
	}
}

// TestNormCode: spaces, dashes and case are dropped, and 0 and 1 read as O and I, so a code typed with digits for
// the letters matches; a code as generated (base32, no 0 or 1) stays the same.
func TestNormCode(t *testing.T) {
	for _, tc := range []struct{ typed, norm string }{
		{"YWKM KTLR HZN7 PWC2", "YWKMKTLRHZN7PWC2"},
		{"ywkm-ktlr\thzn7\npwc2", "YWKMKTLRHZN7PWC2"},
		{"BO0K IL1T 2345 67AZ", "BOOKILIT234567AZ"},
		{"b00k-i11t 2345 67az", "BOOKIIIT234567AZ"},
	} {
		got := wire.NormCode(tc.typed)
		if got != tc.norm || !wire.PairCodeSyntax.MatchString(got) {
			t.Errorf("NormCode(%q) = %q, want %q", tc.typed, got, tc.norm)
		}
	}
	if got := wire.NormCode("ABCD 8 9"); got != "ABCD89" || wire.PairCodeSyntax.MatchString(got) {
		t.Errorf("8 and 9 are not letters: %q", got)
	}
}

// Rules keep the limits of the key op (§8.6): vault refuses a key whose rules break them.
func TestRulesValid(t *testing.T) {
	long := string(make([]byte, wire.MaxRuleText+1))
	for _, c := range []struct {
		r    wire.Rules
		want bool
	}{
		{wire.Rules{}, true},
		{wire.Rules{MinLength: 8, MaxLength: wire.MaxRuleLength, Pattern: "[a-z]+", PasswordRules: "required: lower;"}, true},
		{wire.Rules{Pattern: long[:wire.MaxRuleText]}, true},
		{wire.Rules{MinLength: -1}, false},
		{wire.Rules{MaxLength: -1}, false},
		{wire.Rules{MinLength: wire.MaxRuleLength + 1}, false},
		{wire.Rules{MaxLength: wire.MaxRuleLength + 1}, false},
		{wire.Rules{Pattern: long}, false},
		{wire.Rules{PasswordRules: long}, false},
		{wire.Rules{Pattern: "[ąćęłńóśźż]+"}, true},
		{wire.Rules{Pattern: string([]byte{0xff, 0xfe})}, false},
		{wire.Rules{PasswordRules: string([]byte{0xc3})}, false},
	} {
		if got := c.r.Valid(); got != c.want {
			t.Errorf("%+v: valid %v, want %v", c.r, got, c.want)
		}
	}
}
