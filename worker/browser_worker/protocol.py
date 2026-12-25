"""The main <-> worker wire format (design file P4-module-design.md, section 2).

Text frames carry JSON:
  main -> worker   {"id": 17, "op": "page.click", "args": {...}}
  worker -> main   {"id": 17, "ok": true, "result": {...}}
                   {"id": 17, "ok": false, "error": {"code": "...", "message": "..."}}
                   {"ev": "ready", ...}                       (events, no id)

Binary frames are [1 byte kind][4 bytes request id, big-endian][payload].

Streams, as this worker implements them:
  - worker -> main (profile.get, downloads.get, page.screenshot): chunks of the request's kind and id, then the
    request's answer carrying "size" and "sha256" of the whole payload;
  - main -> worker (profile.put, upload): chunks with the request's id. The request's args should carry "size" and
    may carry "sha256"; the worker answers once it has received "size" bytes. Chunks may also come before the
    request; without "size", a request that arrives after its chunks ends the stream, and otherwise an empty chunk
    does.
"""

from __future__ import annotations

import json
import struct
from dataclasses import dataclass
from typing import Any, Final

KIND_LIVE_FRAME: Final = 0x01
KIND_PROFILE_CHUNK: Final = 0x02
KIND_FILE_CHUNK: Final = 0x03
KIND_SCREENSHOT: Final = 0x04
KNOWN_KINDS: Final = frozenset({KIND_LIVE_FRAME, KIND_PROFILE_CHUNK, KIND_FILE_CHUNK, KIND_SCREENSHOT})

HEADER = struct.Struct(">BI")
MAX_REQUEST_ID: Final = 0xFFFFFFFF

PROTOCOL_VERSION: Final = 1


class ErrorCode:
    """Error codes the worker answers with. Main maps them to tool errors. The fill engine's ops (engine.*) answer
    Paseo's browser_* codes instead (engine_ops.py), besides bad_request, no_browser, crashed and timeout."""

    BAD_REQUEST: Final = "bad_request"
    UNKNOWN_OP: Final = "unknown_op"
    NO_BROWSER: Final = "no_browser"
    BROWSER_RUNNING: Final = "browser_running"
    STALE_REF: Final = "stale_ref"
    NOT_FOUND: Final = "not_found"
    TIMEOUT: Final = "timeout"
    NAVIGATION_FAILED: Final = "navigation_failed"
    BAD_URL: Final = "bad_url"
    ORIGIN_MISMATCH: Final = "origin_mismatch"
    FRAME_ORIGIN_MISMATCH: Final = "frame_origin_mismatch"
    NO_FIELDS: Final = "no_fields"
    NO_DIALOG: Final = "no_dialog"
    INCOGNITO: Final = "incognito"
    INTEGRITY: Final = "integrity"
    TOO_LARGE: Final = "too_large"
    BUSY: Final = "busy"
    CRASHED: Final = "crashed"
    NOT_AVAILABLE: Final = "not_available"
    CREDENTIAL_VISIBLE: Final = "credential_visible"
    ADDRESS_REFUSED: Final = "address_refused"
    INTERNAL: Final = "internal"
    SCREEN_OPENED: Final = "screen_opened"  # a page op stopped because the person's screen opened


class OpError(Exception):
    """An op failed in a way main can act on. The message must never carry a secret."""

    def __init__(self, code: str, message: str) -> None:
        super().__init__(message)
        self.code = code
        self.message = message


@dataclass(frozen=True, slots=True)
class Request:
    id: int
    op: str
    args: dict[str, Any]


def parse_request(text: str) -> Request:
    """Parses one text frame from main. Raises OpError (with the id when it is readable) on a bad frame."""
    try:
        obj = json.loads(text)
    except ValueError as exc:
        raise OpError(ErrorCode.BAD_REQUEST, "frame is not JSON") from exc
    if not isinstance(obj, dict):
        raise OpError(ErrorCode.BAD_REQUEST, "frame is not an object")
    rid = obj.get("id")
    if not isinstance(rid, int) or isinstance(rid, bool) or not 0 < rid <= MAX_REQUEST_ID:
        raise OpError(ErrorCode.BAD_REQUEST, "id must be an integer in 1..2^32-1")
    op = obj.get("op")
    if not isinstance(op, str) or not op:
        raise BadFrame(rid, "op must be a non-empty string")
    args = obj.get("args", {})
    if args is None:
        args = {}
    if not isinstance(args, dict):
        raise BadFrame(rid, "args must be an object")
    return Request(id=rid, op=op, args=args)


class BadFrame(OpError):
    """A frame with a readable id but invalid content: answered with that id."""

    def __init__(self, rid: int, message: str) -> None:
        super().__init__(ErrorCode.BAD_REQUEST, message)
        self.rid = rid


def answer_ok(rid: int, result: dict[str, Any] | None = None) -> str:
    return json.dumps({"id": rid, "ok": True, "result": result or {}}, ensure_ascii=False, separators=(",", ":"))


def answer_error(rid: int, code: str, message: str) -> str:
    return json.dumps(
        {"id": rid, "ok": False, "error": {"code": code, "message": message}},
        ensure_ascii=False,
        separators=(",", ":"),
    )


def event(ev_name: str, /, **fields: Any) -> str:
    return json.dumps({"ev": ev_name, **fields}, ensure_ascii=False, separators=(",", ":"))


def pack_binary(kind: int, rid: int, payload: bytes | bytearray | memoryview) -> bytes:
    return HEADER.pack(kind, rid) + bytes(payload)


def unpack_binary(frame: bytes) -> tuple[int, int, memoryview]:
    if len(frame) < HEADER.size:
        raise OpError(ErrorCode.BAD_REQUEST, "binary frame shorter than its header")
    kind, rid = HEADER.unpack_from(frame)
    return kind, rid, memoryview(frame)[HEADER.size :]
