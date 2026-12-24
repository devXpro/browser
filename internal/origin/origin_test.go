package origin

import (
	"encoding/json"
	"os"
	"slices"
	"testing"
)

type vectors struct {
	Parse []struct {
		Site    string   `json:"site"`
		Origins []string `json:"origins"`
	} `json:"parse"`
	Alias []struct {
		Site  string `json:"site"`
		Alias string `json:"alias"`
	} `json:"alias"`
	Allowed []struct {
		URL     string   `json:"url"`
		Origins []string `json:"origins"`
		Allowed bool     `json:"allowed"`
	} `json:"allowed"`
}

func load(t *testing.T) vectors {
	t.Helper()
	raw, err := os.ReadFile("testdata/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v vectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestParseVectors(t *testing.T) {
	for _, c := range load(t).Parse {
		got, err := Parse(c.Site)
		if c.Origins == nil {
			if err == nil {
				t.Errorf("Parse(%q) = %v, want a refusal", c.Site, got)
			}
			continue
		}
		if err != nil || !slices.Equal(got, c.Origins) {
			t.Errorf("Parse(%q) = %v, %v; want %v", c.Site, got, err, c.Origins)
		}
	}
}

func TestDefaultAliasVectors(t *testing.T) {
	for _, c := range load(t).Alias {
		o, err := Parse(c.Site)
		if err != nil {
			t.Fatalf("Parse(%q): %v", c.Site, err)
		}
		if got := DefaultAlias(o); got != c.Alias {
			t.Errorf("DefaultAlias(%q) = %q, want %q", c.Site, got, c.Alias)
		}
	}
}

func TestAllowedVectors(t *testing.T) {
	for _, c := range load(t).Allowed {
		if got := Allowed(c.URL, c.Origins); got != c.Allowed {
			t.Errorf("Allowed(%q, %v) = %t, want %t", c.URL, c.Origins, got, c.Allowed)
		}
	}
}

func TestMatching(t *testing.T) {
	origins := []string{"https://login.example.com", "https://www.example.com"}
	if !Exact("https://login.example.com", origins) || Exact("https://example.com", origins) {
		t.Error("Exact")
	}
	if !Loose("https://example.com", origins) || !Loose("https://shop.example.com:8443", origins) {
		t.Error("Loose should match the registrable domain")
	}
	if Loose("https://example.org", origins) {
		t.Error("Loose matched another domain")
	}
	if Host("http://[::1]:9000") != "[::1]" || Host("https://a.example:1") != "a.example" || Host("x") != "" {
		t.Error("Host")
	}
	if DefaultAlias(nil) != "" {
		t.Error("DefaultAlias(nil)")
	}
}

func TestOneLimits(t *testing.T) {
	long := "https://" + string(make([]byte, MaxPartLen))
	if _, err := One(long); err == nil {
		t.Error("an over-long part passed")
	}
}

func TestLoginURL(t *testing.T) {
	for site, want := range map[string]string{
		"https://mail.example.com/login":                    "https://mail.example.com/login",
		"mail.example.com/sign-in?next=%2Finbox#top":        "https://mail.example.com/sign-in?next=%2Finbox",
		"HTTPS://Mail.Example.com:443/a%20b":                "https://mail.example.com/a%20b",
		"https://bücher.example/login, https://b.example/x": "https://xn--bcher-kva.example/login",
		"http://localhost:8080/login":                       "http://localhost:8080/login",
		"https://mail.example.com":                          "",
		"https://mail.example.com/":                         "",
		"mail.example.com, https://b.example/login":         "",
		"http://mail.example.com/login":                     "",
		"https://user@mail.example.com/login":               "",
		"":                                                  "",
	} {
		if got := LoginURL(site); got != want {
			t.Errorf("LoginURL(%q) = %q, want %q", site, got, want)
		}
	}
}
