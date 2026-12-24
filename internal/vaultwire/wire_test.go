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
