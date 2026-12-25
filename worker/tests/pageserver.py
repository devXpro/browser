"""Fixture pages and endpoints. Host names a.test, www.a.test and b.test point at the pages container
(scripts/run-tests.sh, docker run --add-host), so one server plays several sites. GET /_state answers what it
recorded (hits and posts) for a test in another container."""

from __future__ import annotations

import html
import json
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any
from urllib.parse import parse_qs, urlsplit

PAGES = Path(__file__).parent / "pages"
DOWNLOAD_BODY = ("Raport miesięczny\n" + "wiersz danych 0123456789\n" * 4000).encode()
SMALL_BODY = b"maly plik\n" * 100
CHECK_PASSWORD = "Bella-test-pass-0451"  # the right password of POST /check (a made-up test value)

STORE_PAGE = """<!doctype html><html lang="pl"><head><meta charset="utf-8"><title>storing</title></head><body>
<p id="out">storing</p>
<script>
const tag = new URLSearchParams(location.search).get('tag') || 'x';
localStorage.setItem('fhtest', tag);
const req = indexedDB.open('fhdb', 1);
req.onupgradeneeded = () => req.result.createObjectStore('kv');
req.onsuccess = () => {
  const tx = req.result.transaction('kv', 'readwrite');
  tx.objectStore('kv').put(tag, 'k');
  tx.oncomplete = () => { document.title = 'stored'; document.getElementById('out').textContent = 'stored ' + tag; };
};
</script></body></html>"""

CHECK_PAGE = """<!doctype html><html lang="pl"><head><meta charset="utf-8"><title>checking</title></head><body>
<p id="out">checking</p>
<script>
const cookie = (document.cookie.match(/fhtest=([^;]+)/) || [])[1] || 'none';
const ls = localStorage.getItem('fhtest') || 'none';
const req = indexedDB.open('fhdb', 1);
req.onupgradeneeded = () => req.result.createObjectStore('kv');
req.onsuccess = () => {
  const get = req.result.transaction('kv').objectStore('kv').get('k');
  get.onsuccess = () => {
    const idb = get.result || 'none';
    document.getElementById('out').textContent = `cookie=${cookie} ls=${ls} idb=${idb}`;
    document.title = 'checked';
  };
};
</script></body></html>"""


class _Handler(BaseHTTPRequestHandler):
    server: PageServer

    def log_message(self, format: str, *args: Any) -> None:
        return

    def _send(self, code: int, body: bytes, ctype: str, headers: dict[str, str] | None = None) -> None:
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(body)))
        for k, v in (headers or {}).items():
            self.send_header(k, v)
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self) -> None:
        url = urlsplit(self.path)
        q = parse_qs(url.query)
        if url.path == "/_state":
            state = {"hits": self.server.hits, "posts": self.server.posts}
            self._send(200, json.dumps(state).encode(), "application/json")
            return
        self.server.hits.append((self.headers.get("Host", ""), url.path))
        if url.path == "/headers":
            # HTML, not JSON: Firefox would show JSON in its own viewer.
            data = json.dumps({k.lower(): v for k, v in self.headers.items()})
            body = f"<!doctype html><title>headers</title><pre id='out'>{html.escape(data)}</pre>".encode()
            self._send(200, body, "text/html; charset=utf-8")
        elif url.path == "/storage/set":
            tag = q.get("tag", ["x"])[0]
            self._send(
                200,
                STORE_PAGE.encode(),
                "text/html; charset=utf-8",
                {"Set-Cookie": f"fhtest={tag}; Max-Age=86400; Path=/"},
            )
        elif url.path == "/storage/check":
            self._send(200, CHECK_PAGE.encode(), "text/html; charset=utf-8")
        elif url.path == "/download/report.txt":
            self._send(
                200,
                DOWNLOAD_BODY,
                "text/plain; charset=utf-8",
                {"Content-Disposition": 'attachment; filename="raport-12.txt"'},
            )
        elif url.path == "/download/small.txt":
            self._send(
                200, SMALL_BODY, "text/plain; charset=utf-8", {"Content-Disposition": 'attachment; filename="maly.txt"'}
            )
        elif url.path == "/redirect":
            self.send_response(302)
            self.send_header("Location", q.get("to", ["/"])[0])
            self.send_header("Content-Length", "0")
            self.end_headers()
        elif url.path == "/download/slow":
            # The report again, trickled over `ms` milliseconds; stops when the browser goes away.
            total_ms = float(q.get("ms", ["2000"])[0])
            self.send_response(200)
            self.send_header("Content-Type", "text/plain; charset=utf-8")
            self.send_header("Content-Length", str(len(DOWNLOAD_BODY)))
            self.send_header("Content-Disposition", 'attachment; filename="raport-wolny.txt"')
            self.end_headers()
            steps = 50
            part = len(DOWNLOAD_BODY) // steps + 1
            try:
                for i in range(steps):
                    self.wfile.write(DOWNLOAD_BODY[i * part : (i + 1) * part])
                    self.wfile.flush()
                    time.sleep(total_ms / 1000 / steps)
            except OSError:
                return
        elif url.path == "/cacheable.js":
            self._send(200, b"window.cached = 1;\n" * 2000, "text/javascript", {"Cache-Control": "max-age=86400"})
        elif url.path == "/slow":
            time.sleep(float(q.get("ms", ["1000"])[0]) / 1000)
            self._send(200, b"<!doctype html><title>slow</title><p>slow done</p>", "text/html; charset=utf-8")
        elif url.path == "/stall":
            # A page the browser takes at once but cannot lay out for `ms` milliseconds: its head comes, then nothing
            # until the body.
            self.send_response(200)
            self.send_header("Content-Type", "text/html; charset=utf-8")
            self.end_headers()
            try:
                self.wfile.write(b"<!doctype html><html><head><title>stall</title>" + b" " * 2048)
                self.wfile.flush()
                time.sleep(float(q.get("ms", ["3000"])[0]) / 1000)
                self.wfile.write(b"</head><body><p>stall done</p></body></html>")
            except OSError:
                return
        elif url.path.startswith("/p/"):
            page = PAGES / url.path[3:]
            if page.is_file() and page.parent == PAGES:
                self._send(200, page.read_bytes(), "text/html; charset=utf-8")
            else:
                self._send(404, b"not found", "text/plain")
        else:
            self._send(404, b"not found", "text/plain")

    def do_POST(self) -> None:
        url = urlsplit(self.path)
        length = int(self.headers.get("Content-Length", "0"))
        body = self.rfile.read(length).decode()
        fields = {k: v[0] for k, v in parse_qs(body, keep_blank_values=True).items()}
        self.server.posts.append((self.headers.get("Host", ""), url.path, fields))
        if url.path == "/check" and fields.get("password") != CHECK_PASSWORD:
            # A wrong password: the login form again, as a classic site answers.
            self._send(200, (PAGES / "engine-login.html").read_bytes(), "text/html; charset=utf-8")
            return
        page = "<!doctype html><html lang='pl'><head><meta charset='utf-8'><title>Zalogowano</title></head>"
        page += "<body><h1>Zalogowano</h1><p>Witaj na koncie.</p></body></html>"
        self._send(200, page.encode(), "text/html; charset=utf-8")


class PageServer(ThreadingHTTPServer):
    daemon_threads = True

    def __init__(self, host: str = "127.0.0.1", port: int = 0) -> None:
        super().__init__((host, port), _Handler)
        self.posts: list[tuple[str, str, dict[str, str]]] = []
        self.hits: list[tuple[str, str]] = []
        self._thread = threading.Thread(target=self.serve_forever, daemon=True)

    @property
    def port(self) -> int:
        return int(self.server_address[1])

    def url(self, path: str, host: str = "a.test") -> str:
        return f"http://{host}:{self.port}{path}"

    def origin(self, host: str = "a.test") -> str:
        return f"http://{host}:{self.port}"

    def start(self) -> None:
        self._thread.start()

    def stop(self) -> None:
        self.shutdown()
        self.server_close()
