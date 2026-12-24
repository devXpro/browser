package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/devXpro/browser/internal/tabwire"
)

// SR3 M1: while the person has the browser's screen (their own, taken from watch, or a hand-off), browser_status gives
// nothing of the page they browse: no address (a reset token in its query), no title (their name), no dialog (a
// one-time code). It says the page is hidden, and shows it again once the page is given back.
func TestSR3StatusHidesThePersonsScreen(t *testing.T) {
	w := newWorld(t)
	cs := w.client(alice)
	if res, all := call(t, cs, "browser_start", nil); res.IsError {
		t.Fatalf("start: %s", all)
	}
	status, body := w.tabAction(alice, "session", "state", "open")
	var res tabwire.TabActionResult
	if status != http.StatusOK || json.Unmarshal(body, &res) != nil || res.Live == "" {
		t.Fatalf("open: %d %s", status, body)
	}
	// The screen opens in watch (W0); the person's «Взять управление» makes it theirs.
	ws := w.viewer(alice, res.Live)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := ws.Write(ctx, websocket.MessageText, []byte(`{"t":"take"}`)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the person's control", func() bool {
		_, all := call(t, cs, "browser_status", nil)
		return strings.Contains(all, `"page_hidden":true`)
	})
	f := w.fake(alice)
	_ = f.Event(map[string]any{"ev": "page_changed", "url": "https://accounts.bank.example/reset?token=SECRET-TOKEN",
		"title": "Reset your password – Jan Kowalski"})
	_ = f.Event(map[string]any{"ev": "dialog_opened", "type": "alert", "message": "Your one-time code is 482913"})
	waitFor(t, "the page in the person's own tab", func() bool {
		raw, _ := json.Marshal(w.tabDoc(alice))
		return strings.Contains(string(raw), "accounts.bank.example")
	})
	time.Sleep(200 * time.Millisecond) // the dialog event, sent after the page's
	_, all := call(t, cs, "browser_status", nil)
	for _, secret := range []string{"SECRET-TOKEN", "Kowalski", "482913", "accounts.bank.example"} {
		if strings.Contains(all, secret) {
			t.Errorf("browser_status gave %q while the person has the screen: %s", secret, all)
		}
	}
	if !strings.Contains(all, `"page_hidden":true`) || !strings.Contains(all, "hidden while the person has") {
		t.Fatalf("status during the person's screen: %s", all)
	}
	if err := ws.Write(ctx, websocket.MessageText, []byte(`{"t":"done"}`)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the screen back in watch and the page back", func() bool {
		_, all := call(t, cs, "browser_status", nil)
		return strings.Contains(all, `"state":"watching"`) && strings.Contains(all, "accounts.bank.example") &&
			strings.Contains(all, "gave the page back")
	})
}
