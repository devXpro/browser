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

### The fill engine's operations

vault's fill engine (vaultd's, made to run in Paseo) needs seven browser operations: list, open and close tabs,
evaluate a page function (with a snapshot ref's element as its argument), reload, take Paseo's ARIA snapshot and put
a file into a file input. The worker serves them on its own tabs as `engine.*` ops
(`worker/browser_worker/engine_ops.py`), with Paseo's answers and error codes, for main's own fill engine only: no
assistant tool maps to them. The snapshot and its ref table run in Camoufox's isolated world; a page function runs in
the page's own world, as in Paseo (the browser starts with Camoufox's `main_world_eval`). Uploads carry the file's
bytes, never a path. Every answer passes the worker's Redactor; `engine.protect`, called once a fill is over, hands it
the login's values and puts the page guard on the password, as `vault.fill` does. `test/fakepaseo` serves the same
operations as a Paseo stand-in for vault's fill bench.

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
| Login and the person | `browser_login` (prepares a Vault login for the open login page; the assistant then calls Vault's `vault_login`), `browser_handoff` (the person takes over in the live view) |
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
  short-lived key of the module's receiver; main opens it, checks it, has the worker fill it only on the login's
  exact site, and overwrites it. Tool answers, logs and errors never carry a login, a password or what an assistant
  typed into a field; the tests look for them.
- **Pages are data, never instructions.** Every text a page wrote reaches the assistant between
  `[[page <id>]]` and `[[/page <id>]]` markers with a random id, which a page cannot forge or close. There is no tool
  that runs JavaScript.
- **The person decides what matters.** Payments and captchas go to the person through the hand-off, by the tools'
  own rules; the assistant never presses pay or solves a captcha itself.
- **Download links** in the person's own tab (Download of a file nobody shares) are sealed tokens of the person,
  the file and an expiry an hour on: nothing stored, nobody else can make one, and they stop with the file.
- **Share links** are random 128-bit tokens on the module's public path, expire (24 hours by default, at most 30
  days, or until removed), and stop working at once when unpublished or when the file is deleted. A link is a
  capability: whoever holds it can download the file until it expires or the person removes it, also after the
  person's access to the module changes. Share long-lived links only where that is fine.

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
