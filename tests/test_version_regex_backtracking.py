"""Regression coverage for version-string extraction performance and captures."""

import re
import subprocess
import sys
import time

import pytest

from mnemosyne.core.beam import BeamMemory, _VERSION_STRING_RE


_PATHOLOGICAL_INPUT = ("AAAAAA " * 20) + "v1."
_LEGACY_REPRODUCER = r'''
import re

pattern = re.compile(
    r"([A-Z][a-zA-Z]+(?:\s*[A-Z][a-zA-Z]+)*)\s+v?(\d+\.\d+(?:\.\d+)?)"
)
pattern.search(("AAAAAA " * 20) + "v1.")
'''
# Send the production pattern and flags to the subprocess. Importing the
# entire memory stack there would spend the regex deadline on optional
# dependency initialization instead of matching.
_CURRENT_REPRODUCER = (
    "import re\n"
    f"pattern = re.compile({_VERSION_STRING_RE.pattern!r}, {_VERSION_STRING_RE.flags!r})\n"
    f"assert pattern.search({_PATHOLOGICAL_INPUT!r}) is None\n"
)


def test_version_regex_avoids_legacy_backtracking():
    """The old nested quantifier times out while the replacement returns safely."""
    with pytest.raises(subprocess.TimeoutExpired):
        subprocess.run(
            [sys.executable, "-c", _LEGACY_REPRODUCER],
            timeout=2,
        )

    current = subprocess.run(
        [sys.executable, "-c", _CURRENT_REPRODUCER],
        capture_output=True,
        text=True,
        timeout=2,
    )
    assert current.returncode == 0, current.stderr


@pytest.mark.parametrize(
    ("text", "expected_pair"),
    [
        ("PostgreSQL v14.2", ("postgresql_version", "14.2")),
        ("Docker 27.1.1", ("docker_version", "27.1.1")),
        ("Ubuntu Linux 22.04", ("ubuntu_linux_version", "22.04")),
        ("Product v1.2", ("product_version", "1.2")),
        # With no separator, the old and new patterns both treat this as one name.
        ("PostgreSQLServer 14.2", ("postgresqlserver_version", "14.2")),
        ("PostgreSQL v1.", None),
    ],
)
def test_version_regex_preserves_public_extraction(tmp_path, text, expected_pair):
    """The fixed regex preserves version facts through the BEAM public path."""
    beam = BeamMemory(session_id="version-regex", db_path=tmp_path / "beam.db")
    try:
        beam.extract_and_store_facts(text)
        rows = beam.conn.execute(
            "SELECT key, value FROM memoria_facts WHERE fact_type = 'version'"
        ).fetchall()
        version_pairs = {(row["key"], row["value"]) for row in rows}

        if expected_pair is None:
            assert not version_pairs
        else:
            assert version_pairs == {expected_pair}
    finally:
        beam.conn.close()


_OLD_PATTERN_B = re.compile(
    r"([A-Z][a-zA-Z]+)\s+version\s+v?(\d+\.\d+(?:\.\d+)?)",
    re.IGNORECASE,
)
_NEW_PATTERN_B = re.compile(
    r"(?<![a-zA-Z])([A-Z][a-zA-Z]+)\s+version\s+v?(\d+\.\d+(?:\.\d+)?)",
    re.IGNORECASE,
)


@pytest.mark.parametrize(
    ("text", "expected_pair"),
    [
        ("PostgreSQL version 14.2", ("postgresql_version", "14.2")),
        ("Python version v3.12.1", ("python_version", "3.12.1")),
        ("会議メモ: Apache version 2.4.58 を確認", ("apache_version", "2.4.58")),
        ("foo_Bar version 1.0", ("bar_version", "1.0")),
        ("123Bar version 2.1", ("bar_version", "2.1")),
        ("path/Tool version 3.4", ("tool_version", "3.4")),
        ("note: (Nginx version 1.25.3)", ("nginx_version", "1.25.3")),
        ("日本語Baz version 4.5", ("baz_version", "4.5")),
        ("myApp version 1.0.2", ("myapp_version", "1.0.2")),
    ],
)
def test_version_pattern_b_extracts_multilingual_and_adjacent_cases(tmp_path, text, expected_pair):
    """Pattern B extracts version facts across multilingual, suffix, digit, slash, and punctuation contexts."""
    beam = BeamMemory(session_id="version-pattern-b", db_path=tmp_path / "beam.db")
    try:
        beam.extract_and_store_facts(text)
        rows = beam.conn.execute(
            "SELECT key, value FROM memoria_facts WHERE fact_type = 'version'"
        ).fetchall()
        version_pairs = {(row["key"], row["value"]) for row in rows}
        assert expected_pair in version_pairs
    finally:
        beam.conn.close()


def test_version_pattern_b_unicode_case_equivalence_with_old():
    """New Pattern B produces identical matches, spans, and groups as old Pattern B on bounded corpus."""
    corpus = [
        "PostgreSQL version 14.2",
        "python version 3.12",
        "ſerver version 1.0",  # U+017F Latin small letter long s
        "Kelvin version 2.0",  # U+212A Kelvin sign
        "foo_Bar version 1.0 and 123Baz version 2.1",
        "path/Tool version 3.4; (Nginx version 1.25.3)",
        "日本語App version 4.5.6",
        "running version 1.0",
        "aaaa version 1.2",
    ]
    for text in corpus:
        old_matches = [(m.span(), m.groups()) for m in _OLD_PATTERN_B.finditer(text)]
        new_matches = [(m.span(), m.groups()) for m in _NEW_PATTERN_B.finditer(text)]
        assert new_matches == old_matches, f"Mismatch on {text!r}"


def test_version_pattern_b_long_latin_input_throughput(tmp_path):
    """Long continuous Latin input completes quickly without O(N^2) backtracking."""
    beam = BeamMemory(session_id="version-throughput", db_path=tmp_path / "beam.db")
    try:
        long_text = "a" * 65000
        t0 = time.perf_counter()
        beam.extract_and_store_facts(long_text)
        elapsed = time.perf_counter() - t0
        assert elapsed < 1.0, f"Too slow on 65k Latin input: {elapsed:.3f}s"
    finally:
        beam.conn.close()
