"""The navigation guard: nothing the browser opens reaches this machine (loopback and the worker's own interface
addresses), link-local space (the cloud metadata address included), an unspecified address, `localhost`, or main's
own host. IPv6 forms that carry an IPv4 address (mapped, compatible, NAT64, 6to4, Teredo) are judged by it too.

Every TCP connection of the browser goes through a SOCKS5 proxy inside the worker (both engines, loopback
included), which resolves the name itself, refuses the connection when any address the name resolves to is one of
those, and otherwise connects to the very address it checked (no window for DNS rebinding). That covers top-level
navigations, their redirects (which no Playwright route sees in either engine), navigations a page makes by script,
frames, subresources and WebSockets. The browser still does TLS itself, end to end.

Private ranges (RFC 1918) and carrier-grade NAT are not the guard's business: the worker's firewall and the family
tunnel's LAN policy decide those.
"""

from __future__ import annotations

import asyncio
import contextlib
import ipaddress
import logging
import socket
import struct
import time
from collections import deque
from collections.abc import Iterable
from dataclasses import dataclass
from pathlib import Path
from urllib.parse import urlsplit

log = logging.getLogger("worker.navguard")

IPAddress = ipaddress.IPv4Address | ipaddress.IPv6Address
_ZERO_NET = ipaddress.ip_network("0.0.0.0/8")
_IPV4_COMPATIBLE = ipaddress.ip_network("::/96")
_NAT64 = ipaddress.ip_network("64:ff9b::/96")
_NAT64_LOCAL = ipaddress.ip_network("64:ff9b:1::/48")  # RFC 8215: where it carries IPv4 depends on the prefix
RESOLVE_TIMEOUT_S = 5.0
MAIN_RETRY_S = 5.0  # main's name is looked up again this often until it answers, then every MAIN_REFRESH_S
MAIN_REFRESH_S = 60.0
OWN_REFRESH_S = 30.0
CONNECT_TIMEOUT_S = 15.0
PIPE_CHUNK = 256 * 1024
MAX_CONNECTIONS = 768


@dataclass(frozen=True, slots=True)
class Refusal:
    host: str
    port: int
    reason: str
    at: float


def host_of(url: str) -> str:
    try:
        host = urlsplit(url).hostname or ""
    except ValueError:
        return ""
    return normalise_host(host)


def normalise_host(host: str) -> str:
    return host.strip().strip("[]").rstrip(".").lower()


def _ip(value: str) -> IPAddress | None:
    try:
        ip = ipaddress.ip_address(value.split("%", 1)[0])
    except ValueError:
        return None
    if isinstance(ip, ipaddress.IPv6Address) and ip.ipv4_mapped is not None:
        return ip.ipv4_mapped
    return ip


def carried(ip: IPAddress) -> list[IPAddress]:
    """The address and every IPv4 address an IPv6 transition form carries: IPv4-compatible (::/96), NAT64
    (64:ff9b::/96), 6to4 (2002::/16) and Teredo (2001::/32, its server and its client)."""
    if isinstance(ip, ipaddress.IPv4Address):
        return [ip]
    out: list[IPAddress] = [ip]
    if ip in _IPV4_COMPATIBLE or ip in _NAT64:
        out.append(ipaddress.IPv4Address(int(ip) & 0xFFFFFFFF))
    if ip.sixtofour is not None:
        out.append(ip.sixtofour)
    if ip.teredo is not None:
        out.extend(ip.teredo)
    return out


def refused_address(
    ip: IPAddress, main_ips: Iterable[IPAddress] = frozenset(), own_ips: Iterable[IPAddress] = frozenset()
) -> str | None:
    """Why an address is refused, or None."""
    if isinstance(ip, ipaddress.IPv6Address) and ip in _NAT64_LOCAL:
        return "a local NAT64 address"
    main, own = set(main_ips), set(own_ips)
    for a in carried(ip):
        if a.is_loopback:
            return "loopback"
        if a.is_link_local:
            return "link-local"
        if a.is_unspecified or (isinstance(a, ipaddress.IPv4Address) and a in _ZERO_NET):
            return "unspecified"
        if a in main:
            return "the module's own host"
        if a in own:
            return "the worker's own address"
    return None


def own_addresses(proc: Path = Path("/proc/net")) -> set[IPAddress]:
    """The addresses of this machine's interfaces (Linux): the kernel's local IPv4 routes and its IPv6 addresses."""
    out: set[IPAddress] = set()
    with contextlib.suppress(OSError):
        last = ""
        for line in (proc / "fib_trie").read_text().splitlines():
            s = line.strip()
            if s.startswith("|--"):
                last = s[3:].strip()
            elif s == "/32 host LOCAL" and (ip := _ip(last)) is not None:
                out.add(ip)
    with contextlib.suppress(OSError):
        for line in (proc / "if_inet6").read_text().splitlines():
            parts = line.split()
            if parts and len(parts[0]) == 32:
                with contextlib.suppress(ValueError):
                    out.add(ipaddress.IPv6Address(int(parts[0], 16)))
    return out


class NavGuard:
    def __init__(self, main_url: str, proc: Path = Path("/proc/net")) -> None:
        self._main_host = host_of(main_url)
        self._main_ips: set[IPAddress] = set()
        ip = _ip(self._main_host)
        if ip is not None:
            self._main_ips.add(ip)
        self._main_is_ip = ip is not None
        self._main_next = 0.0
        self._proc = proc
        self._own: set[IPAddress] = set()
        self._own_next = 0.0

    async def resolve(self, host: str) -> list[IPAddress]:
        loop = asyncio.get_running_loop()
        try:
            infos = await asyncio.wait_for(loop.getaddrinfo(host, None, type=socket.SOCK_STREAM), RESOLVE_TIMEOUT_S)
        except OSError, TimeoutError:
            return []
        out: list[IPAddress] = []
        for info in infos:
            ip = _ip(str(info[4][0]))
            if ip is not None and ip not in out:
                out.append(ip)
        return out

    async def _main(self) -> set[IPAddress]:
        """Main's addresses, looked up again until its name answers and then now and then (a restarted main may
        come back on another address); every address it ever had stays refused."""
        now = time.monotonic()
        if self._main_host and not self._main_is_ip and now >= self._main_next:
            got = await self.resolve(self._main_host)
            self._main_ips.update(got)
            self._main_next = now + (MAIN_REFRESH_S if got else MAIN_RETRY_S)
        return self._main_ips

    def _own_ips(self) -> set[IPAddress]:
        now = time.monotonic()
        if now >= self._own_next:
            self._own = own_addresses(self._proc)
            self._own_next = now + OWN_REFRESH_S
        return self._own

    def _by_name(self, host: str) -> str | None:
        if host == "localhost" or host.endswith(".localhost"):
            return "localhost"
        if host and host == self._main_host and _ip(host) is None:
            return "the module's own host"
        return None

    async def decide(self, host: str) -> tuple[str | None, list[IPAddress]]:
        """(why refused, None when allowed; the addresses to connect to). A name is refused when any address it
        resolves to is: a resolver that mixes in an internal answer gets no say in which one is used."""
        host = normalise_host(host)
        if not host:
            return "no host", []
        why = self._by_name(host)
        if why:
            return why, []
        main_ips = await self._main()
        own_ips = self._own_ips()
        ip = _ip(host)
        addresses = [ip] if ip is not None else await self.resolve(host)
        for address in addresses:
            why = refused_address(address, main_ips, own_ips)
            if why:
                return why, []
        return None, addresses

    async def check(self, url: str) -> str | None:
        why, _ = await self.decide(host_of(url))
        return None if why == "no host" else why


# SOCKS5 (RFC 1928) replies
_OK, _NOT_ALLOWED, _HOST_UNREACHABLE, _NOT_SUPPORTED, _ATYP_NOT_SUPPORTED = 0x00, 0x02, 0x04, 0x07, 0x08


class GuardProxy:
    """A SOCKS5 CONNECT proxy on 127.0.0.1 that applies the guard to every connection the browser makes."""

    def __init__(self, guard: NavGuard) -> None:
        self._guard = guard
        self._server: asyncio.Server | None = None
        self._open = 0
        self.port = 0
        self.refusals: deque[Refusal] = deque(maxlen=64)

    async def start(self) -> int:
        if self._server is None:
            self._server = await asyncio.start_server(self._client, "127.0.0.1", 0, limit=PIPE_CHUNK)
            self.port = int(self._server.sockets[0].getsockname()[1])
        return self.port

    async def stop(self) -> None:
        if self._server is not None:
            server, self._server = self._server, None
            server.close()
            with contextlib.suppress(Exception):
                await asyncio.wait_for(server.wait_closed(), 2)

    def refused_since(self, since: float) -> Refusal | None:
        for ref in reversed(self.refusals):
            if ref.at >= since:
                return ref
        return None

    @staticmethod
    def _reply(writer: asyncio.StreamWriter, code: int) -> None:
        writer.write(b"\x05" + bytes([code]) + b"\x00\x01" + b"\x00" * 6)

    async def _client(self, reader: asyncio.StreamReader, writer: asyncio.StreamWriter) -> None:
        upstream: asyncio.StreamWriter | None = None
        self._open += 1
        try:
            if self._open > MAX_CONNECTIONS:
                return
            ver, n = await reader.readexactly(2)
            methods = await reader.readexactly(n)
            if ver != 5 or 0 not in methods:
                writer.write(b"\x05\xff")
                return
            writer.write(b"\x05\x00")
            ver, cmd, _, atyp = await reader.readexactly(4)
            if atyp == 1:
                host = str(ipaddress.IPv4Address(await reader.readexactly(4)))
            elif atyp == 4:
                host = str(ipaddress.IPv6Address(await reader.readexactly(16)))
            elif atyp == 3:
                length = (await reader.readexactly(1))[0]
                host = (await reader.readexactly(length)).decode("ascii", "replace")
            else:
                self._reply(writer, _ATYP_NOT_SUPPORTED)
                return
            (port,) = struct.unpack(">H", await reader.readexactly(2))
            if ver != 5 or cmd != 1:
                self._reply(writer, _NOT_SUPPORTED)
                return
            why, addresses = await self._guard.decide(host)
            if why:
                self.refusals.append(Refusal(host=normalise_host(host), port=port, reason=why, at=time.monotonic()))
                log.warning("connection refused (%s)", why)
                self._reply(writer, _NOT_ALLOWED)
                return
            up_reader = None
            for address in addresses:
                with contextlib.suppress(OSError, TimeoutError):
                    up_reader, upstream = await asyncio.wait_for(
                        asyncio.open_connection(str(address), port, limit=PIPE_CHUNK), CONNECT_TIMEOUT_S
                    )
                    break
            if up_reader is None or upstream is None:
                self._reply(writer, _HOST_UNREACHABLE)
                return
            self._reply(writer, _OK)
            await asyncio.gather(self._pipe(reader, upstream), self._pipe(up_reader, writer))
        except asyncio.IncompleteReadError, ConnectionError, OSError, UnicodeError, ValueError:
            pass
        finally:
            self._open -= 1
            for w in (upstream, writer):
                if w is not None:
                    with contextlib.suppress(Exception):
                        w.close()

    @staticmethod
    async def _pipe(src: asyncio.StreamReader, dst: asyncio.StreamWriter) -> None:
        try:
            while data := await src.read(PIPE_CHUNK):
                dst.write(data)
                await dst.drain()
        except ConnectionError, OSError:
            pass
        finally:
            with contextlib.suppress(Exception):
                if dst.can_write_eof():
                    dst.write_eof()
