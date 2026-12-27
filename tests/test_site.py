"""Offline regression checks. Uses fake metadata, never a service account or real backup."""
from datetime import datetime, timedelta, timezone
from hashlib import sha256
from pathlib import Path
from unittest.mock import patch
import json
import os
import struct
import sys
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))
import status


class Summary(unittest.TestCase):
    def setUp(self):
        self.store = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()
        self.now = datetime(2026, 6, 4, 19, tzinfo=timezone.utc)
        self.item = self.store / "20260604T180000.000000Z"
        self.item.mkdir()
        self.pointer = self.store / "current"
        self.pointer.symlink_to(self.item.name)
        os.utime(self.pointer, (self.now.timestamp(),) * 2, follow_symlinks=False)
        self.index = {"format":"mnemosyne-daily-v1", "latest":"2026-06-04",
                      "id":self.item.name, "days":{}}
        for n in (3, 4):
            day = f"2026-06-{n:02}"
            entry = {"archives":{}, "snapshot":{"created_at":day+"T18:00:00Z",
                      "files":{"SECRET_DB":"SECRET_HASH"}, "keys":["SECRET_VALUE"]}}
            for k, suffix in status.KINDS.items():
                if n == 3 and k != "body":
                    continue
                path = self.item / f"{day}.{k}.{suffix}.zst"
                path.write_bytes(b"never expose this")
                entry["archives"][k] = {"bytes":path.stat().st_size,
                                        "sha256":sha256(path.read_bytes()).hexdigest()}
            self.index["days"][day] = entry
        self.update()
        self.service = {"ActiveState":"inactive","Result":"success"}
        self.timer = {"ActiveState":"active","LastTriggerUSec":"Thu 2026-06-04 18:00:00 UTC",
                      "NextElapseUSecRealtime":"Fri 2026-06-05 18:00:00 UTC"}

    def update(self):
        (self.item / "manifest.json").write_text(json.dumps(self.index))

    def read(self):
        return status.backup_summary(self.store, self.now)

    def test_only_aggregate_counts_and_sizes(self):
        out = self.read()
        self.assertEqual(out["sizes"], {"body":34,"vectors":17,"sqlite":17})
        self.assertEqual(len(out["days"]), 2)
        self.assertEqual(out["completed"], "2026-06-04T19:00:00Z")
        for word in ["SECRET", "never expose", "sha256", self.item.name, str(self.store)]:
            self.assertNotIn(word, json.dumps(out))

    def test_mutation_invalidates_cached_hash(self):
        self.read()
        path = self.item / "2026-06-04.body.jsonl.zst"
        path.write_bytes(b"X"*17)
        with self.assertRaises(ValueError):
            self.read()

    def test_reject_symlinks_and_incomplete_history(self):
        target = self.item / "2026-06-04.body.jsonl.zst"
        target.unlink()
        target.symlink_to(self.item / "2026-06-03.body.jsonl.zst")
        with self.assertRaises(ValueError):
            self.read()
        self.pointer.unlink()
        self.pointer.symlink_to("../elsewhere")
        with self.assertRaises(ValueError):
            self.read()

    def test_reject_missing_restore_bundle(self):
        del self.index["days"][self.index["latest"]]["archives"]["sqlite"]
        self.update()
        with self.assertRaises(ValueError):
            self.read()

    def test_no_false_success(self):
        summary = self.read()
        def state(service=None, timer=None, now=None):
            return status.schedule(service or self.service, timer or self.timer,
                                   summary, now or self.now)[0]
        self.assertEqual(state(), "ok")
        self.assertEqual(state(service=dict(self.service, Result="exit-code")), "failed")
        self.assertEqual(state(service=dict(self.service, ActiveState="activating")), "running")
        self.assertEqual(state(timer={"ActiveState":"inactive"}), "paused")
        self.assertEqual(state(now=self.now+timedelta(days=2)), "overdue")
        self.assertEqual(state(timer=dict(self.timer,LastTriggerUSec="Thu 2026-06-04 19:01:00 UTC")), "overdue")
        self.assertEqual(status.schedule(self.service, self.timer, None, self.now)[0], "unverified")

    def test_disconnected_sources_fail_independently(self):
        with patch.object(status, "health", side_effect=TimeoutError("SECRET")), \
                patch.object(status, "units", return_value=(self.service, self.timer)), \
                patch.object(status, "STORE", self.store), patch("builtins.print"):
            result = status.collect()
        self.assertEqual(result["service"], "unknown")
        self.assertNotIn("SECRET", json.dumps(result))
        self.assertIsNotNone(result["backup"])


class App(unittest.TestCase):
    def test_unique_dom_ids(self):
        from html.parser import HTMLParser
        ids = []
        class Ids(HTMLParser):
            def handle_starttag(self, tag, attrs):
                ids.extend(value for name, value in attrs if name == "id")
        Ids().feed((ROOT / "public/index.html").read_text())
        self.assertIn("refresh", ids)
        self.assertEqual(len(ids), len(set(ids)))

    def test_manifest_and_icons(self):
        public = ROOT / 'public'
        manifest = json.loads((public / 'manifest.webmanifest').read_text())
        self.assertEqual(manifest["display"],"standalone")
        self.assertEqual(manifest["start_url"],"/")
        self.assertEqual(manifest["id"], "/")
        self.assertEqual(manifest["related_applications"], [{
            "platform":"webapp", "url":"/manifest.webmanifest",
            "id":"https://mnemosyne.moukaeritai.work/"
        }])
        self.assertEqual({(i['purpose'],i['sizes']) for i in manifest['icons']},
                         {(p,s) for p in ("any","maskable") for s in ("192x192","512x512")})
        for item in manifest["icons"] + [{"src":"/apple-touch-icon.png", "sizes":"180x180"}]:
            b = (public / item["src"].lstrip("/")).read_bytes()
            self.assertEqual(b[:8], b"\x89PNG\r\n\x1a\n")
            self.assertEqual("%dx%d" % struct.unpack(">II",b[16:24]),item["sizes"])

    def test_public_files_and_cache_allowlist_agree(self):
        public = ROOT / "public"
        actual = {"/" + str(p.relative_to(public)) for p in public.rglob("*") if p.is_file()}
        actual.remove("/index.html")
        actual.add("/")
        routes = (ROOT/"deploy/site.caddy").read_text().splitlines()
        shell = next(set(s.split()[1:]) for s in routes if s.strip().startswith("path / "))
        self.assertEqual(shell, actual)
        import re
        cached = set(re.findall(r"'(/[^']*)'", (public/"sw.js").read_text()))
        self.assertEqual(cached, actual-{"/sw.js"})
        self.assertFalse(cached.intersection({"/mcp","/healthz","/status.json"}))
