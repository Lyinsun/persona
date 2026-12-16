#!/usr/bin/env python3
"""Shared Go test failure parsing and base-comparison helpers for pr_watch_repair and merge_verify."""
from collections import Counter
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
# A package summary line of standard `go test` output: `ok  \t<pkg>\t...`, `FAIL\t<pkg>...` or `?   \t<pkg>\t...`.
PKG_SUMMARY_RE = re.compile(r"^(?:ok|FAIL|\?) *\t(\S+)")
PANIC_LINE_RE = re.compile(r"^panic:\s+", re.M)
# Worktrees, the shared sandbox tmp/home, and merge_verify's per-run `t<N>`/`h<N>` TMPDIR/HOME directories.
# Either separator (and the doubled backslash of a %q-quoted Windows path), so a path a test prints compares equal
# between the merged and base trees on Windows hosts too.
TEMP_WORKTREE_RE = re.compile(r"merge-verify-[A-Za-z0-9_-]+[\\/]+(?:base-tree|tree|tmp|home|[th]\d+)")
TEST_DURATION_RE = re.compile(r"\s+\(\d+(?:\.\d+)?s\)\s*$")
HEX_NUMBER_RE = re.compile(r"0x[0-9a-fA-F]+")
DIGITS_RE = re.compile(r"\d+")
TEST_FRAME_PREFIXES = ("--- FAIL:", "--- PASS:", "--- SKIP:", "=== ")

BASE_CACHE_VERSION = 3
MAX_CACHED_FAILURE_LINES = 2000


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


def _package_key(imp, marker, import_to_rel):
    """Key of import path imp as failed_go_full_tests reports it (`./rel` when import_to_rel is given), or None."""
    if import_to_rel is not None and imp in import_to_rel:
        return import_to_rel[imp]
    if marker in ("/" + imp):
        tail = ("/" + imp).split(marker, 1)[1]
        return ("./" + tail) if import_to_rel is not None else tail
    return None


def split_go_test_output_by_package(text, mod_dir="server", import_to_rel=None):
    """Split standard (non-JSON) multi-package `go test` output into {package key: that package's output}.

    go test prints each package's buffered output as one block ending with its `ok`, `FAIL` or `?` summary line, so
    the lines since the previous summary belong to the package that line names. Keys match failed_go_full_tests.
    Per-package sections keep same-named tests of different packages from mixing their signatures and failure lines.
    """
    marker = f"/{mod_dir}/" if mod_dir != "." else "/"
    sections = {}
    pending = []
    for line in (text or "").splitlines():
        sm = PKG_SUMMARY_RE.match(line)
        if sm:
            pkg_key = _package_key(sm.group(1), marker, import_to_rel)
            if pkg_key is not None:
                sections.setdefault(pkg_key, []).extend(pending + [line])
            pending = []
            continue
        pending.append(line)
    return {pkg_key: "\n".join(lines) + "\n" for pkg_key, lines in sections.items()}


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
            pkg_key = _package_key(fm.group(1), marker, import_to_rel)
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


def normalize_failure_line(line):
    """Normalize one `go test` diagnostic line for comparing failure output across runs and trees (P2-2b).

    Strips indentation, replaces merge_verify worktree/sandbox prefixes, hex numbers and digit runs (line numbers,
    counts, ports, durations, temp-dir suffixes) so a base-red test's output compares equal between the merged tree
    and base when only positions or counters moved. Returns "" for blank lines and test framing lines
    (`--- FAIL:`, `--- PASS:`, `--- SKIP:`, `=== RUN` ...).
    """
    text = (line or "").strip()
    if not text or text.startswith(TEST_FRAME_PREFIXES):
        return ""
    text = TEMP_WORKTREE_RE.sub("<worktree>", text)
    text = HEX_NUMBER_RE.sub("0xN", text)
    return DIGITS_RE.sub("N", text)


def failure_line_key(normalized):
    """Short stable digest of a normalized failure line (cache-friendly multiset key)."""
    return hashlib.sha256(normalized.encode("utf-8")).hexdigest()[:16]


def _count_line(counts, samples, top, raw):
    norm = normalize_failure_line(raw)
    if not norm:
        return
    key = failure_line_key(norm)
    counts.setdefault(top, Counter())[key] += 1
    samples.setdefault(top, {}).setdefault(key, raw.strip())


def failure_line_counts(text):
    """Map each failed top-level test in standard `go test` output to a Counter of its normalized diagnostic lines.

    Returns (counts, samples): counts is {top_test: Counter({line_key: occurrences})} over every indented line printed
    under the test's `--- FAIL:` block (subtests included), samples is {top_test: {line_key: first raw line}}.
    """
    counts = {}
    samples = {}
    current_test = None
    for line in (text or "").splitlines():
        tm = FAIL_TEST_RE.match(line)
        if tm:
            current_test = tm.group(1).split("/")[0]
            counts.setdefault(current_test, Counter())
            continue
        if current_test is not None:
            if line.startswith(("    ", "\t")):
                _count_line(counts, samples, current_test, line)
                continue
            current_test = None
    return counts, samples


def max_line_counts(*counters):
    """Per-key maximum across Counters/dicts (the most occurrences any single run printed)."""
    merged = Counter()
    for counter in counters:
        for key, count in (counter or {}).items():
            if count > merged[key]:
                merged[key] = count
    return merged


class GoTestJSONRun:
    """Parsed `go test -json` output for one package (P2-H1 / P3-SUBABORT positive evidence).

    - text: the human-readable output (every event's Output plus non-JSON lines such as build errors), so the
      standard-text helpers (failed_test_names, is_hard_compile_or_setup_failure, ...) still apply;
    - status: {full test name: "pass" | "fail" | "skip"} from terminal test actions;
    - started: full test names that emitted a `run` action (a started test without a terminal action never
      finished: the binary exited mid-test through a panic in another goroutine, os.Exit, or a crash);
    - line_counts(top, exclude): Counter of normalized output lines printed by FAILED tests under `top`,
      mirroring non-verbose `go test` (passing subtests' logs are not counted).
    """

    def __init__(self, text):
        self.status = {}
        self.started = set()
        self._output = {}
        pieces = []
        for raw in (text or "").splitlines(keepends=True):
            stripped = raw.strip()
            event = None
            if stripped.startswith("{"):
                try:
                    event = json.loads(stripped)
                except ValueError:
                    event = None
            if not isinstance(event, dict):
                pieces.append(raw if raw.endswith("\n") else raw + "\n")
                continue
            output = event.get("Output")
            if isinstance(output, str):
                pieces.append(output)
            test = event.get("Test")
            action = event.get("Action")
            if not isinstance(test, str) or not test:
                continue
            if action == "run":
                self.started.add(test)
            elif action in ("pass", "fail", "skip"):
                self.status[test] = action
            elif action == "output" and isinstance(output, str):
                self._output.setdefault(test, []).append(output)
        self.text = "".join(pieces)

    def failed(self):
        return {name for name, state in self.status.items() if state == "fail"}

    def unfinished(self):
        return sorted(self.started - set(self.status))

    def line_counts(self, top, exclude=()):
        counts = {}
        samples = {}
        excluded = set(exclude)
        for name, chunks in self._output.items():
            if name.split("/")[0] != top or name in excluded or self.status.get(name) != "fail":
                continue
            for chunk in chunks:
                for line in chunk.splitlines():
                    _count_line(counts, samples, top, line)
        return counts.get(top, Counter())


def _valid_cache_entry(val):
    if not isinstance(val, dict) or not isinstance(val.get("sig"), str):
        return None
    full = val.get("full")
    lines = val.get("lines")
    if not isinstance(full, list) or not all(isinstance(name, str) for name in full):
        return None
    if not isinstance(lines, dict) or len(lines) > MAX_CACHED_FAILURE_LINES:
        return None
    if not all(isinstance(k, str) and isinstance(v, int) and not isinstance(v, bool) and v > 0
               for k, v in lines.items()):
        return None
    return {"sig": val["sig"], "full": sorted(set(full)), "lines": dict(lines)}


def load_base_failures_cache(cache_dir, base_sha):
    """Load the validated v3 base-failure cache stored outside any worktree.

    Shape: {cache_key: {top_test: {"sig": signature, "full": [failing full names seen on base, union of runs],
    "lines": {failure_line_key: max occurrences in one base run}}}}. Older versions and invalid entries are ignored.
    """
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
            cleaned = {}
            for test, entry in val.items():
                entry = _valid_cache_entry(entry) if isinstance(test, str) else None
                if entry is not None:
                    cleaned[test] = entry
            if cleaned:
                validated[key] = cleaned
    return validated


def save_base_failures_cache(cache_dir, base_sha, failures_map):
    """Atomically save the v3 base-failure cache keyed by base_sha outside any worktree."""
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
