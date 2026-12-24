"""Registrable domains (eTLD+1), origins and host matching."""

from __future__ import annotations

import ipaddress
from functools import lru_cache
from urllib.parse import urlsplit

from publicsuffixlist import PublicSuffixList

from .protocol import ErrorCode, OpError

_DEFAULT_PORTS = {"http": 80, "https": 443}


@lru_cache(maxsize=1)
def _psl() -> PublicSuffixList:
    return PublicSuffixList(only_icann=False)


def _is_ip(host: str) -> bool:
    try:
        ipaddress.ip_address(host.strip("[]"))
    except ValueError:
        return False
    return True


def registrable_domain(host: str) -> str:
    """'www.example.co.uk' -> 'example.co.uk'. IPs and unlisted single labels ('router') are their own site; a
    listed public suffix ('pl', 'co.uk', 'github.io') is no one site: ''."""
    host = host.strip().strip(".").lower()
    if not host or _is_ip(host):
        return host
    if _psl().publicsuffix(host, accept_unknown=False) == host:
        return ""
    if "." not in host:
        return host
    return str(_psl().privatesuffix(host) or "")


def site_of(value: str) -> str:
    """The registrable domain named by a site argument: a host, an origin or a URL."""
    v = value.strip()
    if not v or len(v) > 2048:
        raise OpError(ErrorCode.BAD_REQUEST, "site must be a host name or URL")
    host = urlsplit(v).hostname if "://" in v else v.split("/", 1)[0].split(":", 1)[0]
    if not host:
        raise OpError(ErrorCode.BAD_REQUEST, "site has no host name")
    try:
        host = host.encode("idna").decode("ascii") if not host.isascii() else host
    except UnicodeError as exc:
        raise OpError(ErrorCode.BAD_REQUEST, "site is not a valid host name") from exc
    rd = registrable_domain(host)
    if not rd:
        raise OpError(ErrorCode.BAD_REQUEST, "site is a public suffix, not one site")
    if any(c in rd for c in " /\\?#@"):
        raise OpError(ErrorCode.BAD_REQUEST, "site is not a valid host name")
    return rd


def host_in_site(host: str, site: str) -> bool:
    h = host.strip().lstrip(".").lower().rstrip(".")
    return h == site or h.endswith("." + site)


def origin_of(url: str) -> str:
    """The serialised origin of a URL, 'scheme://host[:port]' with default ports left out; '' if it has none."""
    try:
        parts = urlsplit(url)
        scheme = parts.scheme.lower()
        host = parts.hostname
        port = parts.port
    except ValueError:
        return ""
    if scheme not in _DEFAULT_PORTS or not host:
        return ""
    if ":" in host:
        host = f"[{host}]"
    if port is None or port == _DEFAULT_PORTS[scheme]:
        return f"{scheme}://{host}"
    return f"{scheme}://{host}:{port}"


def normalise_origin(value: str) -> str:
    """An origin argument from main, normalised like origin_of. Paths, queries and credentials are refused."""
    parts = urlsplit(value.strip())
    if parts.path not in ("", "/") or parts.query or parts.fragment or parts.username or parts.password:
        raise OpError(ErrorCode.BAD_REQUEST, "origin must be scheme://host[:port]")
    origin = origin_of(value.strip())
    if not origin:
        raise OpError(ErrorCode.BAD_REQUEST, "origin must be an http(s) origin")
    return origin
