"""Minimal read-only status endpoint for a private systemd Unix socket."""
from datetime import date, datetime, timedelta, timezone
from functools import lru_cache
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import socket
import socketserver
import stat
import subprocess
import time
from http.server import BaseHTTPRequestHandler

UTC = timezone.utc
STORE = Path.home() / ".local/share/mnemosyne/backups/daily"
KINDS = {"body": "jsonl", "vectors": "jsonl", "sqlite": "tar"}
GENERATION = re.compile(r"[0-9]{8}T[0-9]{6}\.[0-9]{6}Z")
MAX_BYTES = 8 * 1024**3


def check(value):
    if not value:
        raise ValueError("invalid backup metadata")


def iso(dt):
    return dt.astimezone(UTC).isoformat(timespec="seconds").replace("+00:00", "Z")


def regular(path):
    s = path.lstat()
    check(stat.S_ISREG(s.st_mode) and s.st_nlink == 1 and s.st_uid == os.getuid())
    return s


@lru_cache(maxsize=32)
def checksum(path, identity):
    # Cache by file identity, including kernel-maintained change time.
    with path.open("rb") as f:
        return hashlib.file_digest(f, "sha256").hexdigest()


def backup_summary(store, now):
    pointer = store / "current"
    name = os.readlink(pointer)
    check(GENERATION.fullmatch(name))
    folder = store / name
    check(folder.is_dir() and folder.resolve() == folder)
    manifest = folder / "manifest.json"
    check(0 < regular(manifest).st_size < 4 * 1024**2)
    record = json.loads(manifest.read_bytes())
    check(record["format"] == "mnemosyne-daily-v1" and record["id"] == name)
    days, latest = record["days"], record["latest"]
    check(1 <= len(days) <= 7 and max(days) == latest)
    sizes = dict.fromkeys(KINDS, 0)
    history = []
    for day, entry in sorted(days.items()):
        check(date.fromisoformat(day).isoformat() == day)
        created = datetime.fromisoformat(entry["snapshot"]["created_at"])
        check(created.tzinfo and created.astimezone(UTC).date().isoformat() == day)
        archives = entry["archives"]
        check(set(archives) == (set(KINDS) if day == latest else {"body"}))
        for kind, item in archives.items():
            path = folder / f"{day}.{kind}.{KINDS[kind]}.zst"
            info = regular(path)
            check(type(item["bytes"]) is int and 0 < item["bytes"] == info.st_size <= MAX_BYTES)
            ident = (info.st_dev, info.st_ino, info.st_size, info.st_mtime_ns, info.st_ctime_ns)
            check(checksum(path, ident) == item["sha256"])
            sizes[kind] += info.st_size
        history.append({"date": day, "bytes": archives["body"]["bytes"]})
    # This link changes only after all three restoration checks succeed.
    published = datetime.fromtimestamp(pointer.lstat().st_mtime, UTC)
    check(os.readlink(pointer) == name and created <= published <= now + timedelta(minutes=1))
    return {"completed": iso(published), "snapshot": iso(created), "days": history, "sizes": sizes}


def health():
    conn = http.client.HTTPConnection("127.0.0.1", 8787, timeout=1.5)
    try:
        conn.request("GET", "/healthz")
        response = conn.getresponse()
        if response.status == 503:
            return "down"
        check(response.status == 200)
        body = json.loads(response.read(65536))
        return "up" if body.get("ready") is True and body.get("status") == "ok" else "down"
    except ConnectionRefusedError:
        return "down"
    finally:
        conn.close()


def units():
    properties = "Id,ActiveState,Result,NextElapseUSecRealtime,LastTriggerUSec"
    proc = subprocess.run(
        ["/usr/bin/systemctl", "--user", "show", "-p", properties,
         "mnemosyne-snapshot.service", "mnemosyne-snapshot.timer"],
        check=True, capture_output=True, text=True, timeout=2,
        env={**os.environ, "TZ": "UTC", "LC_ALL": "C", "SYSTEMD_COLORS": "0"})
    result = {}
    for block in proc.stdout.strip().split("\n\n"):
        values = dict(line.split("=", 1) for line in block.splitlines())
        result[values["Id"]] = values
    return result["mnemosyne-snapshot.service"], result["mnemosyne-snapshot.timer"]


def timestamp(text):
    if not text or text == "n/a":
        return None
    return datetime.strptime(text, "%a %Y-%m-%d %H:%M:%S UTC").replace(tzinfo=UTC)


def schedule(service, timer, summary, now):
    active = timer.get("ActiveState") == "active"
    due = timestamp(timer.get("NextElapseUSecRealtime")) if active else None
    last = timestamp(timer.get("LastTriggerUSec"))
    if service["ActiveState"] in ("active", "activating", "reloading", "deactivating"):
        state = "running"
    elif service["ActiveState"] == "failed" or service["Result"] != "success":
        state = "failed"
    elif not summary:
        state = "unverified"
    elif not active:
        state = "paused"
    elif not due:
        state = "unknown"
    else:
        finished = datetime.fromisoformat(summary["completed"])
        stale = (now - datetime.fromisoformat(summary["snapshot"]) > timedelta(hours=25)
                 or (last and last > finished + timedelta(seconds=2)) or due < now - timedelta(minutes=5))
        state = "overdue" if stale else "ok"
    return state, iso(due) if due else None


def collect():
    now = datetime.now(UTC)
    data = {"asOf": iso(now), "service": "unknown", "state": "unknown",
            "next": None, "backup": None}
    # No error text, unit output, raw health response or manifest is serialized.
    try:
        data["service"] = health()
    except Exception:
        print("Health unavailable", flush=True)
    try:
        data["backup"] = backup_summary(STORE, now)
    except Exception:
        print("Backup could not be verified", flush=True)
    try:
        data["state"], data["next"] = schedule(*units(), data["backup"], now)
    except Exception:
        print("Schedule unavailable", flush=True)
    return data


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_GET(self):
        if self.path.split("?")[0] != "/status.json":
            self.send_response_only(404)
            self.end_headers()
            return
        if time.monotonic() >= self.server.expiry:
            payload = collect()
            self.server.data = json.dumps(payload, separators=(",", ":")).encode()
            self.server.expiry = time.monotonic() + 10
        self.send_response_only(200)
        self.send_header("Content-Type", "application/json; charset=utf-8")
        self.send_header("Cache-Control", "no-store")
        self.send_header("Content-Length", str(len(self.server.data)))
        self.end_headers()
        if self.command == "GET":
            self.wfile.write(self.server.data)

    do_HEAD = do_GET


class Server(socketserver.UnixStreamServer):
    def __init__(self):
        check(int(os.environ["LISTEN_PID"]) == os.getpid() and os.environ["LISTEN_FDS"] == "1")
        socketserver.BaseServer.__init__(self, None, Handler)
        self.socket = socket.socket(fileno=3)
        self.expiry = 0

    def get_request(self):
        conn, address = super().get_request()
        conn.settimeout(3)
        return conn, address


if __name__ == "__main__":
    with Server() as server:
        server.serve_forever()
