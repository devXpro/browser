# fakepaseo (Camoufox): a Paseo stand-in for the fill bench

Test tooling, never shipped. vault's `vaultd` fills logins through seven tools of the Paseo daemon's agent MCP
endpoint (`browser_list_tabs`, `browser_new_tab`, `browser_close_tab`, `browser_evaluate`, `browser_reload`,
`browser_snapshot`, `browser_upload`). This stand-in answers exactly those, as Paseo 0.22 answers them, with **this
module's own engine operations** (`worker/browser_worker/engine_ops.py`, the worker ops `engine.*`) on the module's
own Camoufox, so a fill bench can run vaultd's real, unchanged fill engine in the browser this module ships. Its
Chromium twin lives in the vault repository (`tools/fillbench/fakepaseo`, Node); both serve the same `/_bench/`
control API.

## Running it

It runs where the module runs: Linux, in the module's image (`make image`), under Xvfb as the worker does, in the
hub's worker box (read-only root, tmpfs, no capabilities).

```sh
make fakepaseo-test                      # its tests, in the worker-test image, local fixture pages only
FAKEPASEO_DIR=$HOME/fakepaseo FAKEPASEO_UID=$(id -u) FAKEPASEO_GID=$(id -g) make fakepaseo
```

`make fakepaseo` starts it with `compose.yaml`: the owner socket at `$FAKEPASEO_DIR/sock/owner.sock` (mode 0600 in a
0700 directory) and the agents' workspaces under `$FAKEPASEO_DIR/ws`, bind-mounted at the same path, as the user who
runs vaultd (vaultd checks that the socket, its directory and the workspace are that user's, and writes its drop file
into the workspace the stand-in reports). **Linux hosts only**: Docker Desktop on a Mac cannot share a Unix socket
between a container and the host. On a Mac, run vaultd in a second container that shares a volume with the stand-in
(the socket and the workspaces), as the same uid.

By hand, in the image:

```
python -I /app/fakepaseo/main.py --socket <path> --workspaces <dir> [--work <dir>] [--display :99]
                                 [--no-quirks] [--no-pacing] [--secure-hosts host,...]
```

It prints `{"ready": true, "socket": ..., "engine": "camoufox", "quirks": ...}` once it listens and exits cleanly on
SIGTERM (the socket removed). `--secure-hosts` makes the browser treat local plain-http fake sites as secure contexts
(vaultd's page functions need WebCrypto) and turns off Firefox's warning page for a secure page that posts to plain
http; real sites need neither.

## The MCP side

`POST /_internal/mcp/agents?callerAgentId=<agent>`, stateless JSON-RPC `tools/call`, results in
`structuredContent` (`{ok, result, context: {agentId, cwd, workspaceId, browserId?}}`), a browser failure as
`{ok: false, error: {code, message, retryable}}` without `isError`. As Paseo: a request with an `Authorization` header
is 401; an agent it does not know is a text-only tool error; a call without an agent is `browser_denied`; an argument
the tool's schema refuses (a browser id that is not of Paseo's form, a ref that is not `@eN`) is a text-only
validation error. Error codes: `browser_tab_not_found`, `browser_tab_closed`, `browser_stale_ref`,
`browser_timeout` (15 s, the broker's wait), `browser_unsupported` (an upload outside the workspace),
`browser_unknown_error` (a page function that threw, a document being replaced).

## The control API (`/_bench/`, JSON)

| Request | What it does |
|---|---|
| `GET /_bench/` | engine, socket, quirks, number of agents |
| `POST /_bench/agents` `{agentId?, har?, locale?, timezone?, viewport?}` | an agent: its own browser (an incognito profile of the worker's session), a workspace directory (0700) and a workspace id |
| `GET /_bench/agents/<id>` / `DELETE` | describe it / close it (its HAR written, its profile and workspace removed) |
| `POST /_bench/agents/<id>/reset` | close its tabs, a fresh profile |
| `POST /_bench/agents/<id>/tabs` `{url}` | the agent's own tab, loaded, made its active tab |
| `POST /_bench/agents/<id>/act` `{browserId?, steps}` | the agent's part: `fill`, `type` (a person's cadence), `click`, `check`, `select`, `press`, `wait` (ms, selector or url), on an element by `css`, `role`+`name`, `label` or `text` (`nth`, `exact`, `hidden`) |
| `GET /_bench/agents/<id>/page`, `/dom`, `/screenshot` `?browserId=&fullPage=` | URL and title; the HTML with every input's value attribute and `data-*` attributes removed and textareas emptied; a PNG |
| `GET /_bench/calls?agentId=&since=` / `DELETE` | every MCP call (tool, arguments, ok, code), to check that no argument carries a value |

## Where it follows Paseo, and where it assumes

- **The snapshot** is Paseo 0.22.4's script (`worker/browser_worker/engine_snapshot.js`, adapted under Apache-2.0,
  `third_party/paseo/`): the same roles, names (an input without a label is named by its value), refs `@eN` with
  their fingerprints, the file inputs listed last with `hidden`, and Paseo's quirks behind `--no-quirks`: an element
  with opacity 0 is left out with its subtree, and the walk stops after 1,500 nodes, 500 refs or 80,000 characters,
  with a closing `- text: "Snapshot truncated."`.
- **Worlds.** Paseo runs its snapshot and every page function in the page's main world. Here the snapshot and its
  ref table live in Camoufox's isolated world (the page can neither read nor replace them), and a page function runs
  in the page's main world, as in Paseo: vaultd's page functions use the page's own builtins (Firefox's isolated world
  hands them wrapped ones, which refuse typed arrays). A ref's element passes between the two worlds by a random
  one-shot attribute that the main-world wrapper removes.
- **Uploads** take files inside the agent's workspace only (relative paths from it, links resolved), as Paseo; the
  page gets the file as a person's choice would give it (input and change events).
- **Tabs.** `browser_new_tab` answers once the tab exists and does not wait for the page; tabs share the agent's
  profile (cookies); browser ids are `<milliseconds>-<hex>`. The window's own first tab is not listed and is closed
  when the bench opens the agent's tab.
- **Dialogs** are answered as Paseo answers them while it runs a command, at all times: an alert accepted, a confirm
  or prompt dismissed, a `beforeunload` accepted (the worker's own rule).
- **Assumed, not measured against a live Paseo:** the exact titles in `browser_list_tabs`, `isLoading` (not
  reported), the timing of `browser_reload`'s answer (once the reload committed), and a navigation during an
  evaluation (an unknown error, not retried; the snapshot retries for a second, as Paseo does).
- **Not Paseo's:** locale, time zone and viewport are the module's own identity's (pl-PL, Europe/Warsaw, its
  screen), taken and reported but not applied; the browser is the module's Camoufox with its navigation guard
  (loopback and the container's own addresses are refused: fake sites run in another container).
