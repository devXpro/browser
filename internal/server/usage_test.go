package server_test

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devXpro/family-hub/pkg/contract"

	"github.com/devXpro/browser/internal/hubauth"
	"github.com/devXpro/browser/internal/hubtest"
	"github.com/devXpro/browser/internal/store"
)

type usageAnswer struct {
	Accounts []struct {
		Account string `json:"account"`
		Bytes   int64  `json:"bytes"`
	} `json:"accounts"`
	Shared int64 `json:"shared"`
}

// sizeUnder is what the regular files under dir take.
func sizeUnder(t *testing.T, dir string) int64 {
	t.Helper()
	var n int64
	err := filepath.WalkDir(dir, func(_ string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			if info, err := e.Info(); err == nil {
				n += info.Size()
			}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// GET /hub/v1/usage (manifest usage: true) gives each family's bytes and the rest as shared; it answers only the
// hub's identity of scope usage, which names nobody, and it answers from a cache for a while.
func TestUsagePerFamily(t *testing.T) {
	w := newWorld(t)
	carol := store.Person{Acc: "acc_two", ID: "per_carol"}
	if _, err := w.st.SaveProfile(alice, strings.NewReader(strings.Repeat("a", 4000))); err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.SaveProfile(bob, strings.NewReader(strings.Repeat("b", 1000))); err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.PutFile(carol, "bill.pdf", "application/pdf", strings.NewReader(strings.Repeat("c", 2000))); err != nil {
		t.Fatal(err)
	}
	get := func(who hubtest.Who) (int, usageAnswer) {
		t.Helper()
		status, body, err := hubtest.Do(nil, w.hub.Request(http.MethodGet, w.srv.URL, contract.PathUsage, nil, who))
		if err != nil {
			t.Fatal(err)
		}
		var u usageAnswer
		if status == http.StatusOK {
			if err := json.Unmarshal(body, &u); err != nil {
				t.Fatalf("%s: %v", body, err)
			}
		}
		return status, u
	}

	if status, _ := get(hubtest.Who{Scope: contract.ScopeUsage, Account: alice.Acc, Person: alice.ID}); status != http.StatusUnauthorized {
		t.Fatalf("a usage identity that names a person: %d", status)
	}
	if status, _ := get(hubtest.Who{Scope: hubauth.ScopeRequests}); status != http.StatusUnauthorized {
		t.Fatalf("another scope: %d", status)
	}
	status, u := get(hubtest.Who{Scope: contract.ScopeUsage})
	if status != http.StatusOK {
		t.Fatalf("usage: %d", status)
	}
	got := map[string]int64{}
	for _, a := range u.Accounts {
		got[a.Account] = a.Bytes
	}
	people := sizeUnder(t, filepath.Join(w.dir, "profiles")) + sizeUnder(t, filepath.Join(w.dir, "files")) +
		sizeUnder(t, filepath.Join(w.dir, "people"))
	if len(got) != 2 || got["acc_one"] < 5000 || got["acc_two"] < 2000 || got["acc_one"]+got["acc_two"] != people {
		t.Fatalf("accounts %v, people's data %d", got, people)
	}
	if total := sizeUnder(t, w.dir); u.Shared <= 0 || got["acc_one"]+got["acc_two"]+u.Shared != total {
		t.Fatalf("shared %d, accounts %v, the data dir %d", u.Shared, got, total)
	}

	// A second call within five minutes is the cached answer: no new walk of /data.
	if _, err := w.st.PutFile(carol, "more.pdf", "application/pdf", strings.NewReader(strings.Repeat("d", 3000))); err != nil {
		t.Fatal(err)
	}
	if _, again := get(hubtest.Who{Scope: contract.ScopeUsage}); len(again.Accounts) != 2 ||
		again.Accounts[0] != u.Accounts[0] || again.Accounts[1] != u.Accounts[1] || again.Shared != u.Shared {
		t.Fatalf("not the cached answer: %+v, first %+v", again, u)
	}
}
