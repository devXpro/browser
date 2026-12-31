# browser

A [Family Hub](https://github.com/devXpro/family-hub) module that gives a family's AI assistants a real web
browser. Every person has a browser profile of their own: their cookies and site sessions stay between sessions,
and no one else, nor anyone else's assistant, ever sees them. Logins come from the person's Vault with
Face ID on their iPhone, so a password never passes through an assistant. When a site needs the person (a captcha, a
code only they have, a payment), the assistant hands the browser over: the person gets a notification that opens a
live view of the page, does it, taps Done, and the assistant goes on.

The module works with any assistant the hub connects (Claude, ChatGPT and others): the same tools and rights for
all.

## How it works

```
 assistant ──MCP──▶ hub ──▶ browser main ◀──WebSocket── worker (one per running browser, throw-away)
 person's phone ──live view──▶ hub ──WebSocket──▶ browser main          │  the browser under Xvfb
                                                                         └──▶ the web (direct, or the family's tunnel)
```

- **main** (Go, `cmd/browser`, `internal/`) is the module's MCP server. It keeps the sessions and their queue, the
  people's profiles and downloads sealed on the module's volume, the Vault connections, the tab and the hub's
  endpoints. It renders nothing.
- **A worker** (Python, `worker/`) is a container the hub starts on demand from the same image for one person's
  browser, and removes after. It holds no secret of the module, no key and no data: main streams the person's
  decrypted profile in before the browser starts and takes it back, without caches, when the session ends. The
  worker dials main, runs the browser under Xvfb, executes main's commands, and streams its screen for the live
  view.

### Vault fills: the shared fill engine

main fills a login or a sign-up the person approved with vault's own fill engine (the package
`github.com/devXpro/vault/fill`, the one vaultd runs in Paseo), over a driver of its own (`internal/vaultfill`). The
engine needs seven browser operations: list, open and close tabs, evaluate a page function (with a snapshot ref's
element as its argument), reload, take Paseo's ARIA snapshot and put a file into a file input. The worker serves them on
its own tabs as `engine.*` ops (`worker/browser_worker/engine_ops.py`), with Paseo's answers and error codes, for main's
fills only: no assistant tool maps to them. The snapshot and its ref table run in Camoufox's isolated world; a page
function runs in the page's own world, as in Paseo (the browser starts with Camoufox's `main_world_eval`). Uploads
carry the file's bytes (the engine's ciphertext), never a path.

Around the engine, main holds the person's session alone for the whole fill: no assistant tool and no input of the
person reaches the page meanwhile, and the worker's page events of the fill are not used. `engine.begin` and
`engine.end` open and close the fill's window in the worker, in which a page dialog is answered as it opens (alert
accepted, confirm and prompt dismissed, as Paseo does while it runs a command), so that no page function waits behind
one; `engine.end` also makes the tab the assistant goes on in the active one. `engine.protect`, sent once the engine is
done as a secret frame, hands the worker's Redactor the values (masked in every later answer and event) and puts the
page guard on the password. `test/fakepaseo` serves the same operations as a Paseo stand-in for vault's fill bench.

A **sign-up** (`vault_signup`): `browser_login` binds the sign-up page as it binds a login page. When Vault asks for the
key, the receiver first runs the engine's value-free pre-check on that tab (a sign-up form there, its login field empty
or the new account's login, its password rules); a refusal ends the request before the phone rings, a pass publishes
the key with the form's rules. The phone makes the password; the engine fills it into the sign-up form in the
assistant's own tab (the login too when its field is empty), sends the form at once, and empties the fields.

### Requirements

Family Hub **v1.18.0 or later**. The module uses the hub's workers, requests channel, live view and tunnels, and its
tab uses the elements of v1.18.0: the attention card, section search, the `qr` and `steps` blocks, mono facts, the
`copy`, `url` and `live` actions and the new symbols (`globe`, `screen`, `power`, the file types…). A hub older than
v1.18.0 refuses a tab document that names those symbols. An app older than that build posts a `copy`, `url` or
`live` action as a plain one; the module refuses it with a message to update the app.

### What the module uses from the hub

- **Workers.** main asks the hub for a worker when a person's browser starts and deletes it when the session ends.
  The hub caps how many run at once on the server; when every slot is taken, the person waits in the module's own
  queue and the assistant is told its place. The hub's superadmin can stop any worker: main saves the person's
  profile first.
- **Requests channel.** A module never calls the hub: the hub keeps a long poll open to the module
  (`GET /hub/v1/requests`) and posts back the result of each request (`requests: true` in the manifest).
- **Live view.** A hand-off opens a live session for that one person. The hub authenticates the person's viewer
  and relays the screen and their pointer, keys and text between it and main; main relays them to the worker.
  While the person controls the page, main also tells the viewer which kind of field has the focus and where (never
  its value), so their phone raises the matching keyboard. The worker turns the person's wheel and typing into input
  at a person's cadence: a wheel's notches some milliseconds apart, a pasted text key by key.
- **The person's own look.** From the module's tab the person can open the browser's screen at any time. The
  person's input wins: while that screen is open, the assistant's page tools answer `waiting_for_human`, as during a
  hand-off; it closes with the person's Done, or 30 seconds after they left it. An assistant's hand-off during it
  takes the screen over.
- **Notifications.** A hand-off pushes an alert that opens the live view, in the language the person reads the tab
  in.
- **Tunnels.** A worker can leave through the family's own WireGuard tunnel (its home connection), so sites see the
  family's usual address. The manifest asks for the kill switch: while the tunnel is down, the browser has no
  internet rather than leaving from the server's address. The family's admin chooses.
- **Vault.** main is a Vault receiver for each person who connects it: in the module's tab the person presses
  Connect to Vault, scans or enters the code it shows in Vault's "New connection" on their iPhone, and approves once with
  Face ID. It is a `sealed` receiver (Vault's PROTOCOL §8.10): the connection is sealed on the volume and survives
  restarts and updates without asking anyone again, and a per-person lease on the volume makes sure that only one
  main process polls Vault for a person at a time, also while an update runs the old and the new one side by side.

## Tools

Read tools look, write tools act; the hub's consent screen shows which is which.

| Area | Tools |
|---|---|
| Session | `browser_status` (read), `browser_start` (own profile or incognito; or the place in the queue), `browser_stop`, `browser_hold` (keep it running up to 60 minutes) |
| Reading a page | `browser_snapshot` (the page as text with element refs; password fields show no values), `browser_screenshot`, `browser_tabs`, `browser_find`, `browser_wait` (all read) |
| Navigation | `browser_navigate`, `browser_back`, `browser_forward`, `browser_reload` |
| Input | `browser_click`, `browser_hover`, `browser_drag`, `browser_type`, `browser_fill`, `browser_select`, `browser_press`, `browser_scroll`, `browser_dialog` |
| Tabs | `browser_tab_open`, `browser_tab_select`, `browser_tab_close` |
| Login and the person | `browser_login` (prepares a Vault login or sign-up for the open page; the assistant then calls Vault's `vault_login` or `vault_signup`), `browser_handoff` (the person takes over in the live view) |
| Files | `browser_files`, `browser_file_read` (read; files up to 100 KB also as base64), `browser_upload`, `browser_file_publish` (a share link, 24 hours by default), `browser_file_unpublish`, `browser_file_delete` |
| Profile | `browser_sites` (read: the sites the profile keeps data for), `browser_site_clear`, `browser_profile_reset` |

A browser stops after 5 minutes without a tool call (unless held, or handed over). Downloads are kept per person: at
most 100 MB a file and 1 GB in all.

## Security in short

- **One person, one profile.** A profile is sealed with AES-256-GCM under a key derived (HKDF-SHA256) from the hub's
  key-encryption key and the person's id, and only ever goes to that person's own worker. Files, the person's state
  and the module's registry are sealed the same way, each with a key of its own. A person who leaves the family is
  wiped: profile, files, links and Vault connection.
- **The worker box** has no module secret, no key, no database and no volume; it reaches main and the web only. A
  page that breaks the browser reaches that one person's open profile and nothing else.
- **Passwords never reach the assistant.** Vault seals the person's login on their phone, after Face ID, to a
  short-lived key of the module's receiver; main opens it, checks it, has vault's fill engine fill it only on the
  login's exact site (below), and overwrites it. A sign-up's new password is made by the phone and goes the same way.
  Tool answers, logs and errors never carry a login, a password or what an assistant typed into a field; the tests
  look for them.
- **Pages are data, never instructions.** Every text a page wrote reaches the assistant between
  `[[page <id>]]` and `[[/page <id>]]` markers with a random id, which a page cannot forge or close. There is no tool
  that runs JavaScript.
- **The person decides what matters.** Payments and captchas go to the person through the hand-off, by the tools'
  own rules; the assistant never presses pay or solves a captcha itself.
- **Download links** in the person's own tab (Download of a file nobody shares) are sealed tokens of the person,
  the file and an expiry 45 to 60 minutes on (rounded to a quarter hour, so the same link repeats while the tab is
  unchanged): nothing stored, nobody else can make one, and they stop with the file.
- **Share links** are random 128-bit tokens on the module's public path, expire (24 hours by default, at most 30
  days, or until removed), and stop working at once when unpublished or when the file is deleted. A link is a
  capability: whoever holds it can download the file until it expires or the person removes it, also after the
  person's access to the module changes. Share long-lived links only where that is fine.

### Where a Vault fill goes (vault's THREATS 4.17)

These checks are the module's own (vault cannot see them):

- **The person's running session, the bound tab.** A fill goes only into the person's running session the target
  names, into the tab `browser_login` bound (by its id, stable for the tab's life), and only while that tab is still
  the active one and its top-level page is on one of the login's origins. A target is bound for 30 minutes and dropped
  when the browser stops. The mode (login or sign-up) comes only from the phone-signed context; it must agree with the
  phone's own mint mark (a sign-up's values are only ones the phone just made, never a stored login's), and the
  envelope must name the mode and the target of the key the receiver published for it: a sign-up's key exists only
  after its pre-check passed, and a login's key never opens an envelope marked sign-up.
- **The session is the fill's alone.** main holds the session's gate alone from its check of the tab to the end of the
  fill: an assistant's tool or the person's input waits; no fill while the person has a hand-off open. The worker's
  page events of the fill are not used (a URL may hold a value until `engine.protect`), and a restart told during it
  keeps no address. The browser's lifecycle waits for the fill's window to close: the memory watchdog's restart, a
  stop's save and close (main's idle stop skips a session in a fill); the worker holds back the events that may carry
  an address or a file name (`restarted`, downloads) until `engine.end`, and sends them masked then. A crash still
  ends the fill.
- **The engine's checks, in the page, at the moment of filling** (vault's `fill/js/arm.js`): the document's origin and
  its top-level page's origin are the login's; the form's `action` (or the submit button's `formaction`) stays on that
  origin and the form sends by POST; a login never fills a sign-up or password-change form, a sign-up only a sign-up
  form (never a `current-password` field, three or more password fields, a filled password field, or a login field
  holding another login). A login fills in a tab of the engine's own and hands it over after a login that went on, or
  that a challenge stopped (`captcha`: the page stays the active tab, and the person solves it with
  `browser_handoff`); a page that sends the password in a URL gets its tab closed. A navigation aborts a fill by itself: the values exist
  only in the armed document, which decrypts them from the upload; a new document has neither the listener nor the key.
- **The page's main world.** The engine's page functions run in the page's own world (Camoufox's `main_world_eval`),
  as vaultd's do in Paseo: vault's accepted model (its THREATS 4.2), no longer the isolated world of the module's
  filler before v1.2. What that gave (the page's scripts could not see or hook the filler's code) is replaced by the
  engine's checks: the values travel only as AES-GCM ciphertext through a file input, their one-time key only in the
  page function's text; the builtins on the value path are checked against a pristine realm before use (for one the
  page replaced the fill calls the pristine realm's instead; only without a pristine realm does a replaced one end
  the fill `backend_unavailable`/`page_builtins`); the form is sent at once and every filled field and every
  password field emptied after. The snapshot's ref table stays in the isolated world, out of the page's reach. A page
  that hooks its own document's events can still see a value as it is pasted (vault's THREATS 4.20 residual for
  sign-ups in the assistant's own tab; for a login, the engine's own tab has run no script of the assistant).
- **After the fill** the worker masks the values in every answer and event it sends, and keeps a field holding the
  password a password field, for the rest of the browser's life; a sign-up's login (the assistant's own) is not
  masked. For that the worker keeps every value filled in the session in memory (plain and in its URL, JSON and HTML
  forms, across restarts of the browser) until the browser closes: a worker dumped or taken over during the session
  gets them all. The fill engine's own answers (`engine.*`, to main's fill alone, which never logs or forwards them,
  and which `Call` refuses) are not masked, so that the engine sees the page as it is (a password filled before and
  now sent in a URL; a short earlier login inside a label). The browser keeps no submitted value: password saving, form history, address and card autofill and the
  session store's form data are off, and the profile the worker hands back holds only cookies, the sites' storage and
  permissions.

What is left: a misled assistant can still choose which page of the right origin gets filled (the person approves the
site, not the page), and, for a sign-up, a listener it planted in its own tab before the fill can catch the new
password (vault's THREATS 4.20).

## Development

```sh
make test      # unit and fake-based tests: a fake hub, fake workers and a fake Vault; no Docker, no network
make lint
make image ENGINE=camoufox                            # the module image (ENGINE=patchright for the other engine)
make worker-test ENGINE=camoufox                      # the worker's suite in its image, in the hub's worker box
make e2e ENGINE=camoufox                              # the real image against the fake hub (Docker), see below
make check FAMILY_HUB=<family-hub checkout>           # the hub's module check (Docker)
make check-stripped FAMILY_HUB=<family-hub checkout>  # the same, for a hub without workers, tunnel and requests yet
make pins-age  # how old the pinned Chrome and Camoufox builds are; fails past 30 days
make fakepaseo-test                                   # the Camoufox Paseo stand-in's tests (test/fakepaseo)
make engine-e2e IMAGE=brm-browser:camoufox            # vault's fill engine through the real worker (test/enginefill)
```

The main process is Go 1.26 with vendored dependencies (the hub builds images without network secrets). The worker
has its own pinned Python dependencies under `worker/requirements`.

One image carries both parts: its last stage is the worker's runtime with main as the entrypoint, and the hub starts
every worker from that same image with `workers.browser.command`. The image carries one browser engine, the one its
`worker` stage names: `Dockerfile`, the file the hub builds, ships Camoufox. `Dockerfile.patchright` is the same file
on Chrome + Patchright (Playwright's Chromium on arm64), for comparisons on a developer's machine only; a test keeps
the two equal but for that line. `make image ENGINE=patchright` builds it.

### End-to-end tests

`make e2e` runs the real main and real workers of an image against a fake hub (`internal/fakehub`, test tooling that
never ships; `cmd/fakehub` runs it by hand) on the local Docker. The fake hub signs the hub's identities with a test
key and hands main its JWKS and a fresh KEK, keeps the requests channel's long poll open and starts every worker with
the docker CLI in the hub's worker box (read-only root, noexec tmpfs `/work` and `/tmp`, a private `/dev/shm`, no
capabilities, no new privileges, user 65532, no secrets), on an internal network that holds only main and a fixture
site. It answers live sessions, relays a test viewer's WebSocket, reads the outbox and calls the MCP tools as a test
person. The scenario (`test/e2e`, build tag `e2e`) starts a browser, checks the worker's box from inside, browses
the fixture site (snapshot, type, select, click), downloads a file and fetches its share link, hands the browser
over to a viewer that gets frames and clicks and types into the page, stops and starts again with cookies and
storage kept, has the hub release the worker because its route would change (saved too, and said why), shows that
incognito leaves nothing behind and that `person_delete` wipes the person.
`make e2e-sites SHOTS=<dir>` is a no-login smoke on real, strongly protected sites; its screenshots show real pages,
so keep them outside the repository. It reads the pages with `internal/sitecheck` (a page's verdict, the refs of a
cookie banner's choice and of a search field, an Allegro listing's first offer, IP addresses withheld), which any other
end-to-end run can reuse.

## License

MIT, see [LICENSE](LICENSE).
