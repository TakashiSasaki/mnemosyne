"""Tests for host_canonical (pagination, categories, atomic move, search, scope)."""

from __future__ import annotations

import os
import sqlite3
import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).parent.parent))

from mnemosyne.core.canonical import CanonicalStore
from mnemosyne.host_canonical import (
    CanonicalError,
    SlotConflictError,
    SlotNotFoundError,
    canonical_scope_summary,
    handle_recall_canonical_request,
    history_canonical_page,
    list_canonical_categories,
    list_canonical_page,
    move_canonical,
    search_canonical_page,
)


class _TempCanonicalTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.NamedTemporaryFile(suffix=".db", delete=False)
        self.tmp.close()
        self.db_path = Path(self.tmp.name)
        self.store = CanonicalStore(db_path=self.db_path)

    def tearDown(self):
        try:
            self.store.conn.close()
        except Exception:
            pass
        try:
            os.unlink(self.tmp.name)
        except OSError:
            pass


class TestCanonicalSearchAndEscaping(_TempCanonicalTest):
    def test_like_wildcards_are_literal(self):
        self.store.remember("default", "ops", "pct_note", "progress 100% done")
        self.store.remember("default", "ops", "num_note", "progress 1000 done")
        self.store.remember("default", "ops", "a_b", "underscore key")
        self.store.remember("default", "ops", "axb", "plain key")
        self.store.remember("default", "ops", "win_path", r"path\to\file")

        pct_hits = self.store.search("default", "100%")
        self.assertEqual([r["name"] for r in pct_hits], ["pct_note"])

        under_hits = self.store.search("default", "a_b")
        self.assertEqual([r["name"] for r in under_hits], ["a_b"])

        bs_hits = self.store.search("default", r"path\to")
        self.assertEqual([r["name"] for r in bs_hits], ["win_path"])

    def test_search_category_filter_and_japanese(self):
        self.store.remember("default", "preference", "lang", "日本語の応答を好む")
        self.store.remember("default", "notes", "lang", "日本語メモのテスト")

        all_hits = self.store.search("default", "日本語")
        self.assertEqual(len(all_hits), 2)

        pref_hits = self.store.search("default", "日本語", category="preference")
        self.assertEqual([r["category"] for r in pref_hits], ["preference"])

    def test_search_page_multi_term_and_matching(self):
        self.store.remember("default", "infra", "dns_zone", "moukaeritai.work DNS records on Cloudflare")
        self.store.remember("default", "infra", "web_host", "moukaeritai.work Caddy reverse proxy")
        self.store.remember("default", "ops", "dns_check", "local DNS resolver healthcheck")

        # Forward and reverse order with ASCII space
        fwd = search_canonical_page(self.store, "default", "moukaeritai.work DNS")
        self.assertEqual([r["name"] for r in fwd["results"]], ["dns_zone"])
        self.assertEqual(fwd["total_count"], 1)

        rev = search_canonical_page(self.store, "default", "DNS moukaeritai.work")
        self.assertEqual([r["name"] for r in rev["results"]], ["dns_zone"])

        # Full-width space separator (\u3000)
        fw = search_canonical_page(self.store, "default", "moukaeritai.work\u3000DNS")
        self.assertEqual([r["name"] for r in fw["results"]], ["dns_zone"])

        # Cross-column matching: category + body, name + body
        cat_body = search_canonical_page(self.store, "default", "infra Caddy")
        self.assertEqual([r["name"] for r in cat_body["results"]], ["web_host"])

        name_body = search_canonical_page(self.store, "default", "dns_check healthcheck")
        self.assertEqual([r["name"] for r in name_body["results"]], ["dns_check"])

        # ASCII case-insensitivity (COLLATE NOCASE)
        nocase = search_canonical_page(self.store, "default", "MOUKAERITAI.WORK dns")
        self.assertEqual([r["name"] for r in nocase["results"]], ["dns_zone"])

        # Negative case: only one term present -> excluded
        neg = search_canonical_page(self.store, "default", "moukaeritai.work healthcheck")
        self.assertEqual(neg["results"], [])
        self.assertEqual(neg["total_count"], 0)

    def test_search_page_multi_term_wildcards_and_blank(self):
        self.store.remember("default", "ops", "pct_a_b", r"100% ready at C:\data\run")
        self.store.remember("default", "ops", "pct_axb", r"1000 ready at C:/data/run")

        hits = search_canonical_page(self.store, "default", r"100% a_b C:\data")
        self.assertEqual([r["name"] for r in hits["results"]], ["pct_a_b"])

        # Blank queries (ASCII space, full-width space, tabs/newlines) return empty
        for blank in ("", "   ", "\u3000", " \u3000\t\n "):
            res = search_canonical_page(self.store, "default", blank)
            self.assertEqual(res["results"], [])
            self.assertEqual(res["total_count"], 0)

    def test_search_page_max_tokens_fallback(self):
        many = " ".join(f"tok{i}" for i in range(65))
        self.store.remember("default", "ops", "many_exact", f"prefix {many} suffix")
        self.store.remember("default", "ops", "many_split", " ".join(f"tok{i}" for i in reversed(range(65))))

        res = search_canonical_page(self.store, "default", many)
        self.assertEqual([r["name"] for r in res["results"]], ["many_exact"])

    def test_search_page_multi_term_pagination(self):
        for i in range(5):
            self.store.remember("default", "infra", f"node_{i:02d}", f"moukaeritai.work DNS node {i}")
        self.store.remember("default", "infra", "other_node", "moukaeritai.work only")

        p1 = search_canonical_page(self.store, "default", "DNS moukaeritai.work", limit=2, offset=0)
        self.assertEqual([r["name"] for r in p1["results"]], ["node_00", "node_01"])
        self.assertEqual(p1["total_count"], 5)
        self.assertTrue(p1["has_more"])
        self.assertEqual(p1["next_offset"], 2)

        p2 = search_canonical_page(self.store, "default", "DNS moukaeritai.work", limit=2, offset=p1["next_offset"])
        self.assertEqual([r["name"] for r in p2["results"]], ["node_02", "node_03"])
        self.assertEqual(p2["total_count"], 5)
        self.assertTrue(p2["has_more"])
        self.assertEqual(p2["next_offset"], 4)

        p3 = search_canonical_page(self.store, "default", "DNS moukaeritai.work", limit=2, offset=p2["next_offset"])
        self.assertEqual([r["name"] for r in p3["results"]], ["node_04"])
        self.assertEqual(p3["total_count"], 5)
        self.assertFalse(p3["has_more"])
        self.assertIsNone(p3["next_offset"])


class TestCanonicalPagination(_TempCanonicalTest):
    def test_list_page_boundaries(self):
        empty = list_canonical_page(self.store, "default")
        self.assertEqual(empty["total_count"], 0)
        self.assertEqual(empty["results_count"], 0)
        self.assertFalse(empty["has_more"])
        self.assertIsNone(empty["next_offset"])

        for i in range(5):
            self.store.remember("default", "cat", f"k{i}", f"value {i}")

        # Unbounded default returns all rows
        full = list_canonical_page(self.store, "default")
        self.assertEqual(full["total_count"], 5)
        self.assertEqual(full["results_count"], 5)
        self.assertFalse(full["has_more"])
        self.assertIsNone(full["next_offset"])

        # Exact limit boundary
        exact = list_canonical_page(self.store, "default", limit=5, offset=0)
        self.assertEqual(exact["results_count"], 5)
        self.assertFalse(exact["has_more"])
        self.assertIsNone(exact["next_offset"])

        # Paging across pages
        p1 = list_canonical_page(self.store, "default", limit=2, offset=0)
        self.assertEqual([r["name"] for r in p1["results"]], ["k0", "k1"])
        self.assertEqual(p1["total_count"], 5)
        self.assertTrue(p1["has_more"])
        self.assertEqual(p1["next_offset"], 2)

        p2 = list_canonical_page(self.store, "default", limit=2, offset=p1["next_offset"])
        self.assertEqual([r["name"] for r in p2["results"]], ["k2", "k3"])
        self.assertTrue(p2["has_more"])
        self.assertEqual(p2["next_offset"], 4)

        p3 = list_canonical_page(self.store, "default", limit=2, offset=p2["next_offset"])
        self.assertEqual([r["name"] for r in p3["results"]], ["k4"])
        self.assertFalse(p3["has_more"])
        self.assertIsNone(p3["next_offset"])

        # Offset beyond total
        beyond = list_canonical_page(self.store, "default", limit=2, offset=10)
        self.assertEqual(beyond["results"], [])
        self.assertEqual(beyond["total_count"], 5)
        self.assertFalse(beyond["has_more"])
        self.assertIsNone(beyond["next_offset"])

    def test_search_page_truncation_detection(self):
        for i in range(12):
            self.store.remember("default", "pref", f"item_{i:02d}", f"token match {i}")
        self.store.remember("default", "other", "x", "token match other")

        page = search_canonical_page(self.store, "default", "token match", category="pref", limit=10, offset=0)
        self.assertEqual(page["total_count"], 12)
        self.assertEqual(page["results_count"], 10)
        self.assertTrue(page["has_more"])
        self.assertEqual(page["next_offset"], 10)

        page2 = search_canonical_page(self.store, "default", "token match", category="pref", limit=10, offset=10)
        self.assertEqual(page2["results_count"], 2)
        self.assertFalse(page2["has_more"])
        self.assertIsNone(page2["next_offset"])

    def test_history_page(self):
        for v in ("v1", "v2", "v3"):
            self.store.remember("default", "pref", "theme", v)
        p1 = history_canonical_page(self.store, "default", "pref", "theme", limit=2, offset=0)
        self.assertEqual([r["body"] for r in p1["results"]], ["v3", "v2"])
        self.assertEqual(p1["total_count"], 3)
        self.assertTrue(p1["has_more"])
        self.assertEqual(p1["next_offset"], 2)

    def test_invalid_paging_raises(self):
        with self.assertRaises(CanonicalError):
            list_canonical_page(self.store, "default", limit=0)
        with self.assertRaises(CanonicalError):
            list_canonical_page(self.store, "default", offset=-1)


class TestCanonicalCategories(_TempCanonicalTest):
    def test_categories_owner_scoped_and_retired_toggle(self):
        self.assertEqual(list_canonical_categories(self.store, "default"), [])

        self.store.remember("default", "preference", "a", "val a")
        self.store.remember("default", "preference", "a", "val a2")  # 1 retired
        self.store.remember("default", "slack", "channel", "#ops")
        self.store.remember("default", "_old_test", "probe", "tmp")
        self.store.forget("default", "_old_test", "probe")  # retired-only category
        self.store.remember("other_owner", "secret_cat", "k", "hidden")

        active = list_canonical_categories(self.store, "default")
        self.assertEqual(
            active,
            [
                {"category": "preference", "current_count": 1, "retired_count": 1, "total_count": 2},
                {"category": "slack", "current_count": 1, "retired_count": 0, "total_count": 1},
            ],
        )

        with_retired = list_canonical_categories(self.store, "default", include_retired=True)
        self.assertEqual([c["category"] for c in with_retired], ["_old_test", "preference", "slack"])
        self.assertEqual(with_retired[0]["current_count"], 0)
        self.assertEqual(with_retired[0]["retired_count"], 1)


class TestMoveCanonical(_TempCanonicalTest):
    def test_move_preserves_history_and_monotone_versions(self):
        self.store.remember("default", "old_cat", "style", "v1")
        self.store.remember("default", "old_cat", "style", "v2")

        res = move_canonical(
            self.store, "default", "old_cat", "style", "new_cat", "tone"
        )
        self.assertEqual(res["status"], "moved")
        self.assertEqual(res["moved_rows"], 2)
        self.assertFalse(res["overwritten"])
        self.assertIsNone(self.store.recall("default", "old_cat", "style"))
        self.assertEqual(self.store.recall("default", "new_cat", "tone")["body"], "v2")
        hist = self.store.history("default", "new_cat", "tone")
        self.assertEqual([h["body"] for h in hist], ["v2", "v1"])
        self.assertEqual([h["version"] for h in hist], [2, 1])

    def test_move_same_slot_is_unchanged(self):
        self.store.remember("default", "pref", "k", "val")
        res = move_canonical(self.store, "default", "pref", "k", "pref", "k")
        self.assertEqual(res["status"], "unchanged")
        self.assertEqual(res["moved_rows"], 0)

    def test_move_missing_source_raises(self):
        with self.assertRaises(SlotNotFoundError) as ctx:
            move_canonical(self.store, "default", "missing", "k", "dest", "k")
        self.assertEqual(ctx.exception.error_code, "SLOT_NOT_FOUND")

    def test_move_conflict_rolls_back_when_overwrite_false(self):
        self.store.remember("default", "src", "k", "source body")
        self.store.remember("default", "dst", "k", "target body")

        with self.assertRaises(SlotConflictError) as ctx:
            move_canonical(self.store, "default", "src", "k", "dst", "k", overwrite=False)
        self.assertEqual(ctx.exception.error_code, "SLOT_CONFLICT")

        # Both slots remain untouched.
        self.assertEqual(self.store.recall("default", "src", "k")["body"], "source body")
        self.assertEqual(self.store.recall("default", "dst", "k")["body"], "target body")

    def test_move_overwrite_retires_target_and_shifts_versions(self):
        self.store.remember("default", "dst", "k", "dst v1")
        self.store.remember("default", "dst", "k", "dst v2")
        self.store.remember("default", "src", "k", "src v1")
        self.store.remember("default", "src", "k", "src v2")

        res = move_canonical(
            self.store, "default", "src", "k", "dst", "k", overwrite=True, preserve_history=True
        )
        self.assertEqual(res["status"], "moved")
        self.assertTrue(res["overwritten"])
        self.assertEqual(res["version"], 4)
        self.assertIsNone(self.store.recall("default", "src", "k"))
        hist = self.store.history("default", "dst", "k")
        self.assertEqual([h["body"] for h in hist], ["src v2", "src v1", "dst v2", "dst v1"])
        self.assertEqual([h["version"] for h in hist], [4, 3, 2, 1])
        self.assertIsNone(hist[0]["valid_until"])
        self.assertTrue(all(h["valid_until"] is not None for h in hist[1:]))

    def test_move_without_preserve_history(self):
        self.store.remember("default", "src", "k", "src v1")
        self.store.remember("default", "src", "k", "src v2")

        res = move_canonical(
            self.store, "default", "src", "k", "dst", "k", preserve_history=False
        )
        self.assertEqual(res["status"], "moved")
        self.assertEqual(res["moved_rows"], 1)
        self.assertEqual(res["version"], 1)
        self.assertIsNone(self.store.recall("default", "src", "k"))
        self.assertEqual(len(self.store.history("default", "src", "k")), 2)
        self.assertEqual(len(self.store.history("default", "dst", "k")), 1)
        self.assertEqual(self.store.recall("default", "dst", "k")["body"], "src v2")

    def test_move_is_owner_isolated(self):
        self.store.remember("owner_a", "cat", "k", "a value")
        self.store.remember("owner_b", "cat", "k", "b value")

        move_canonical(self.store, "owner_a", "cat", "k", "moved_cat", "k")
        self.assertEqual(self.store.recall("owner_a", "moved_cat", "k")["body"], "a value")
        self.assertEqual(self.store.recall("owner_b", "cat", "k")["body"], "b value")

    def test_move_inside_existing_transaction_uses_savepoint(self):
        self.store.remember("default", "src", "k", "s")
        self.store.remember("default", "dst", "k", "d")
        self.store.conn.execute("BEGIN")
        try:
            with self.assertRaises(SlotConflictError):
                move_canonical(self.store, "default", "src", "k", "dst", "k", overwrite=False)
            self.assertTrue(self.store.conn.in_transaction)
            self.store.conn.rollback()
        finally:
            if self.store.conn.in_transaction:
                self.store.conn.rollback()
        self.assertEqual(self.store.recall("default", "src", "k")["body"], "s")
        self.assertEqual(self.store.recall("default", "dst", "k")["body"], "d")


class TestScopeAndRecallDispatcher(_TempCanonicalTest):
    def test_scope_summary_and_dispatcher(self):
        self.store.remember("default", "pref", "a", "alpha")
        self.store.remember("default", "pref", "b", "beta")
        self.store.forget("default", "pref", "b")
        self.store.remember("other", "secret", "x", "do not count")

        summary = canonical_scope_summary(self.store, "default", owner_source="default")
        self.assertEqual(
            summary,
            {
                "owner_id": "default",
                "owner_source": "default",
                "current_slots": 1,
                "retired_rows": 1,
                "categories_count": 1,
                "categories_total_count": 1,
            },
        )

        cats = handle_recall_canonical_request(
            self.store, "default", "default", {"list_categories": True}
        )
        self.assertEqual(cats["mode"], "categories")
        self.assertEqual(cats["bank"], "default")
        self.assertEqual(cats["categories_count"], 1)

        lst = handle_recall_canonical_request(self.store, "default", "default", {})
        self.assertEqual(lst["mode"], "list")
        self.assertEqual(lst["bank"], "default")
        self.assertEqual(lst["total_count"], 1)
        self.assertFalse(lst["has_more"])


if __name__ == "__main__":
    unittest.main()
