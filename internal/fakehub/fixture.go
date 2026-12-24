package fakehub

import (
	"embed"
	"html/template"
	"net/http"
	"regexp"
	"slices"
	"strconv"
)

// The fixture site the end-to-end scenario browses (cmd/fakehub fixture, in a container on the workers' network,
// as FixtureHost): a form, a download, the live view's pad and a page that sets and shows cookies and local storage.

//go:embed fixture/*.html
var fixturePages embed.FS

// ReportCSV is the fixture's download, /files/report.csv.
const ReportCSV = "id,item,qty\n1,brick,4\n2,plate,8\n3,kółko,2\n"

var reCookieName = regexp.MustCompile(`^[a-z]{1,16}$`)

var cookieTmpl = template.Must(template.New("cookie").Parse(`<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><title>Fixture cookies</title></head>
<body>
<h1 id="srv">server saw: {{if .Seen}}{{range $i, $c := .Seen}}{{if $i}} {{end}}{{$c}}{{end}}{{else}}none{{end}}</h1>
<p id="js">storage: -</p>
<script>
var set = {{.Set}};
if (set) { localStorage.setItem(set, "1"); }
var keys = [];
for (var i = 0; i < localStorage.length; i++) { keys.push(localStorage.key(i) + "=" + localStorage.getItem(localStorage.key(i))); }
keys.sort();
document.getElementById("js").textContent = "storage: " + (keys.length ? keys.join(" ") : "none");
</script>
</body>
</html>
`))

// FixtureHandler serves the fixture site.
func FixtureHandler() http.Handler {
	mux := http.NewServeMux()
	page := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			b, err := fixturePages.ReadFile("fixture/" + name)
			if err != nil {
				http.Error(w, "missing page", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write(b)
		}
	}
	mux.HandleFunc("GET /{$}", page("index.html"))
	mux.HandleFunc("GET /form", page("form.html"))
	mux.HandleFunc("GET /download", page("download.html"))
	mux.HandleFunc("GET /live", page("live.html"))
	mux.HandleFunc("GET /files/report.csv", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="report.csv"`)
		w.Header().Set("Content-Length", strconv.Itoa(len(ReportCSV)))
		_, _ = w.Write([]byte(ReportCSV))
	})
	mux.HandleFunc("GET /cookie", serveCookie)
	return mux
}

// serveCookie is /cookie[?set=<name>]: it sets a cookie <name>=1 for 30 days (the page's script also sets
// localStorage[<name>]) and shows the cookies the request carried and the page's storage.
func serveCookie(w http.ResponseWriter, r *http.Request) {
	set := r.URL.Query().Get("set")
	if set != "" {
		if !reCookieName.MatchString(set) {
			http.Error(w, "set takes a name of a-z", http.StatusBadRequest)
			return
		}
		// The fixture is plain http on the test network: a Secure cookie would never come back.
		http.SetCookie(w, &http.Cookie{Name: set, Value: "1", Path: "/", MaxAge: 30 * 24 * 3600, //nolint:gosec // G124: see above
			HttpOnly: true, SameSite: http.SameSiteLaxMode})
	}
	var seen []string
	for _, c := range r.Cookies() {
		if reCookieName.MatchString(c.Name) {
			seen = append(seen, c.Name+"="+c.Value)
		}
	}
	slices.Sort(seen)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = cookieTmpl.Execute(w, map[string]any{"Seen": seen, "Set": set})
}
