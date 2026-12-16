#!/usr/bin/env python3
"""Shared Go test failure parsing and base-comparison helpers for pr_watch_repair and merge_verify."""
import hashlib
import json
from pathlib import Path
import re

HARD_FAILURE_RE = re.compile(
    r"(?:\[build failed\]|\[setup failed\]|build constraints exclude all Go files|"
    r"^vet:\s|^# \S+ \[)",
    re.M,
)
TIMEOUT_PANIC_RE = re.compile(r"panic:\s+test timed out", re.I)
TOOLCHAIN_MISMATCH_RE = re.compile(
    r"(?:requires go >=|cannot find toolchain|GOTOOLCHAIN=local|go: go\.mod requires go)",
    re.I,
)
FAIL_TEST_RE = re.compile(r"^\s*--- FAIL:\s+(\S+)", re.M)
PARTITIONED_FAIL_RE = re.compile(r"^--- FAIL:\s+([^\s]+)\s+\(([^,]+),")
FAIL_PKG_RE = re.compile(r"^FAIL\t(\S+)")
PANIC_LINE_RE = re.compile(r"^panic:\s+", re.M)
TEMP_WORKTREE_RE = re.compile(r"merge-verify-[A-Za-z0-9_-]+/(?:base-tree|tree|tmp|home)")
TEST_DURATION_RE = re.compile(r"\s+\(\d+(?:\.\d+)?s\)\s*$")

BASE_CACHE_VERSION = 2


def failed_test_names(text):
    """Extract sorted top-level Go test names from `go test` output."""
    names = set()
    for match in FAIL_TEST_RE.finditer(text or ""):
        names.add(match.group(1).split("/")[0])
    return sorted(names)


def failed_full_test_names(text):
    """Extract sorted full Go test names (including subtests) from `go test` output."""
    names = set()
    for match in FAIL_TEST_RE.finditer(text or ""):
        names.add(match.group(1))
    return sorted(names)


def is_hard_compile_or_setup_failure(text):
    """True when Go output contains build/setup/vet failures that must never be base-exempted."""
    return bool(HARD_FAILURE_RE.search(text or ""))


def is_timeout_panic(text):
    """True when `go test` hit its internal `-timeout` panic."""
    return bool(TIMEOUT_PANIC_RE.search(text or ""))


def is_toolchain_mismatch(text):
    """True when the host Go toolchain version does not satisfy go.mod."""
    return bool(TOOLCHAIN_MISMATCH_RE.search(text or ""))


def has_test_panic(text):
    """True when a Go test panicked (which can abort later tests in the same package)."""
    return bool(PANIC_LINE_RE.search(text or ""))


def failed_go_tests(worktree, text, mod_dir="server", import_to_rel=None):
    """Map each failing package to its sorted top-level failed test names.

    Supports both:
    - Partitioned output (`--- FAIL: TestName (/path/server/pkg, ...)`) used by pr_watch_repair.
    - Standard `go test` output (`--- FAIL: TestName (0.01s)` followed by `FAIL\\t<import_path>\\t...`).

    When `import_to_rel` is provided, keys are relative Go package paths (`./pkg/...`); otherwise keys are
    paths relative to `<worktree>/<mod_dir>` without leading `./` (matching pr_watch_repair's convention).
    """
    failures = {}
    pending_tests = set()
    mod_root = Path(worktree) if mod_dir == "." else Path(worktree) / mod_dir
    marker = f"/{mod_dir}/" if mod_dir != "." else "/"

    for line in (text or "").splitlines():
        pm = PARTITIONED_FAIL_RE.match(line)
        if pm and marker in pm.group(2):
            test = pm.group(1).split("/")[0]
            pkg = pm.group(2).split(marker, 1)[1].strip()
            if import_to_rel is not None:
                pkg_key = "." if pkg in ("", ".") else ("./" + pkg.lstrip("./"))
            else:
                pkg_key = pkg
            failures.setdefault(pkg_key, set()).add(test)
            continue

        tm = FAIL_TEST_RE.match(line)
        if tm:
            pending_tests.add(tm.group(1).split("/")[0])
            continue

        fm = FAIL_PKG_RE.match(line)
        if fm:
            imp = fm.group(1)
            pkg_key = None
            if import_to_rel is not None and imp in import_to_rel:
                pkg_key = import_to_rel[imp]
            elif marker in ("/" + imp):
                tail = ("/" + imp).split(marker, 1)[1]
                pkg_key = ("./" + tail) if import_to_rel is not None else tail
            if pkg_key is not None and pending_tests:
                failures.setdefault(pkg_key, set()).update(pending_tests)
            pending_tests.clear()
            continue

        if line.startswith("ok\t") or line.startswith("?\t"):
            pending_tests.clear()

    result = {}
    for pkg_key, tests in failures.items():
        if not tests:
            continue
        rel_dir = pkg_key[2:] if pkg_key.startswith("./") else ("" if pkg_key == "." else pkg_key)
        pkg_dir = mod_root if not rel_dir else mod_root / rel_dir
        if pkg_dir.is_dir() and any(pkg_dir.glob("*.go")):
            result[pkg_key] = sorted(tests)
    return result


def failed_go_full_tests(worktree, text, mod_dir="server", import_to_rel=None):
    """Map each failing package to {top_level_test: sorted full failure names (including subtests)}."""
    failures = {}
    pending_full = set()
    mod_root = Path(worktree) if mod_dir == "." else Path(worktree) / mod_dir
    marker = f"/{mod_dir}/" if mod_dir != "." else "/"

    for line in (text or "").splitlines():
        pm = PARTITIONED_FAIL_RE.match(line)
        if pm and marker in pm.group(2):
            full = pm.group(1)
            pkg = pm.group(2).split(marker, 1)[1].strip()
            pkg_key = ("." if pkg in ("", ".") else ("./" + pkg.lstrip("./"))) if import_to_rel is not None else pkg
            failures.setdefault(pkg_key, set()).add(full)
            continue

        tm = FAIL_TEST_RE.match(line)
        if tm:
            pending_full.add(tm.group(1))
            continue

        fm = FAIL_PKG_RE.match(line)
        if fm:
            imp = fm.group(1)
            pkg_key = None
            if import_to_rel is not None and imp in import_to_rel:
                pkg_key = import_to_rel[imp]
            elif marker in ("/" + imp):
                tail = ("/" + imp).split(marker, 1)[1]
                pkg_key = ("./" + tail) if import_to_rel is not None else tail
            if pkg_key is not None and pending_full:
                failures.setdefault(pkg_key, set()).update(pending_full)
            pending_full.clear()
            continue

        if line.startswith("ok\t") or line.startswith("?\t"):
            pending_full.clear()

    result = {}
    for pkg_key, full_names in failures.items():
        if not full_names:
            continue
        rel_dir = pkg_key[2:] if pkg_key.startswith("./") else ("" if pkg_key == "." else pkg_key)
        pkg_dir = mod_root if not rel_dir else mod_root / rel_dir
        if pkg_dir.is_dir() and any(pkg_dir.glob("*.go")):
            by_top = {}
            for full in sorted(full_names):
                top = full.split("/")[0]
                by_top.setdefault(top, []).append(full)
            result[pkg_key] = by_top
    return result


def failed_go_packages(text, mod_dir="server", import_to_rel=None):
    """Return sorted package keys for EVERY `FAIL\\t<pkg>` line in `go test` output.

    Unmapped import paths are kept verbatim so unattributed package failures (e.g., goroutine panics,
    TestMain os.Exit(1), or crashes with no `--- FAIL:` line) are never silently dropped.
    """
    marker = f"/{mod_dir}/" if mod_dir != "." else "/"
    pkgs = set()
    for line in (text or "").splitlines():
        fm = FAIL_PKG_RE.match(line)
        if not fm:
            continue
        imp = fm.group(1)
        if import_to_rel is not None and imp in import_to_rel:
            pkgs.add(import_to_rel[imp])
        elif marker in ("/" + imp):
            tail = ("/" + imp).split(marker, 1)[1]
            pkgs.add(("./" + tail) if import_to_rel is not None else tail)
        else:
            pkgs.add(imp)
    return sorted(pkgs)


def _normalize_diagnostic_line(line):
    text = TEMP_WORKTREE_RE.sub("<worktree>", line.strip())
    text = TEST_DURATION_RE.sub("", text)
    return text


def extract_test_failure_signatures(text):
    """Extract normalized per-top-level-test failure signatures from standard `go test` output.

    Maps each failed top-level test name to a compact digest of its failure diagnostic lines so
    base-failure cache hits verify the failure mode matches rather than trusting test name alone.
    """
    blocks = {}
    current_test = None
    for line in (text or "").splitlines():
        tm = FAIL_TEST_RE.match(line)
        if tm:
            current_test = tm.group(1).split("/")[0]
            blocks.setdefault(current_test, []).append(_normalize_diagnostic_line(line))
            continue
        if current_test is not None:
            if line.startswith(("    ", "\t")):
                norm = _normalize_diagnostic_line(line)
                if norm:
                    blocks[current_test].append(norm)
                continue
            current_test = None

    signatures = {}
    for test_name, lines in blocks.items():
        # Drop the leading `--- FAIL: TestName` header if concrete diagnostic lines exist so
        # two distinct assertion failures in the same test produce distinct signatures.
        body = [ln for ln in lines if not ln.startswith("--- FAIL:")]
        payload = "\n".join((body or lines)[:16])
        signatures[test_name] = hashlib.sha256(payload.encode("utf-8")).hexdigest()[:16]
    return signatures


def load_base_failures_cache(cache_dir, base_sha):
    """Load validated v2 base-failure cache ({cache_key: {test: sig}}) stored outside any worktree."""
    path = Path(cache_dir) / f"{base_sha}.json"
    if not path.is_file():
        return {}
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return {}
    if not isinstance(data, dict) or data.get("base_sha") != base_sha or data.get("version") != BASE_CACHE_VERSION:
        return {}
    entries = data.get("failures")
    if not isinstance(entries, dict):
        return {}
    validated = {}
    for key, val in entries.items():
        if isinstance(key, str) and isinstance(val, dict):
            cleaned = {k: v for k, v in val.items() if isinstance(k, str) and isinstance(v, str)}
            if cleaned:
                validated[key] = cleaned
    return validated


def save_base_failures_cache(cache_dir, base_sha, failures_map):
    """Atomically save v2 base-failure cache keyed by base_sha outside any worktree."""
    cache_path = Path(cache_dir)
    cache_path.mkdir(parents=True, exist_ok=True)
    target = cache_path / f"{base_sha}.json"
    tmp = cache_path / f".{base_sha}.{hashlib.sha256(str(target).encode('utf-8')).hexdigest()[:8]}.tmp"
    payload = {"base_sha": base_sha, "version": BASE_CACHE_VERSION, "failures": failures_map}
    try:
        tmp.write_text(json.dumps(payload, indent=2, sort_keys=True) + "\n", encoding="utf-8")
        tmp.replace(target)
    except OSError:
        try:
            tmp.unlink(missing_ok=True)
        except OSError:
            pass
