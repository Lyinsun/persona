"""Registered hosts must survive the proposed merge, including in sparse checkouts."""
import json
from pathlib import Path
import sys
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "ci"))
from test_changed_ratchets import CommandCase, WEB
from ui_governance import discovery, slots


class CatalogTests(unittest.TestCase):
    def test_all_declared_sources_are_included(self):
        catalog = slots.local()
        paths = {part for entry in catalog.entries for part in entry if discovery.production(part)}
        self.assertEqual(catalog.source_paths, paths)

    def test_catalog_without_web_includes_placement_bindings(self):
        path = "apple/Placement.swift"
        row = dict(client="apple", surface="header", adapter="swift",
                   binding={path: {"bindings": ["headerPlacements"]}})
        self.assertEqual(slots.Catalog(json.dumps({"slots": [row]})).source_paths, {path})


class SlotSourceTests(CommandCase):
    def ui(self):
        return self.run_main("--head", "change", "--ui-only")

    def register(self, *paths):
        data = json.loads((self.repo / slots.PATH).read_bytes())
        data["slots"].append(dict(client="web", surface="toolbar", adapter="react",
                                  binding={path: {"containers": ["Demo"]} for path in paths}))
        self.write(slots.PATH, json.dumps(data))

    def test_rejects_noncanonical_and_test_paths_before_lookup(self):
        fixture = "web/src/__tests__/Demo.tsx"
        self.write(fixture, "export function Demo() { return null }")
        paths = ("", "  ", fixture, "web/src/ /Demo.tsx", "web/src/views/../views/Demo.tsx", "web/src//views/Demo.tsx",
                 "web/src/./views/Demo.tsx", "web/src/views\\Demo.tsx", "docs/Demo.tsx")
        self.register(*paths)
        self.commit("Register invalid host paths")
        code, _, error = self.ui()
        self.assertEqual(code, 1, error)
        for path in paths:
            with self.subTest(path=path):
                self.assertIn(f"invalid slot source path {path!r}", error)

    def test_missing_host_fails_on_registration(self):
        absent = "web/src/views/Absent.tsx"
        self.register(absent)
        self.commit("Register a missing source without editing any client")
        code, _, error = self.ui()
        self.assertEqual(code, 1, error)
        self.assertIn(f"{absent}: missing or empty slot source", error)

    def test_missing_web_header_child_fails_on_registration(self):
        child = "web/src/views/chat/MissingChild.tsx"
        data = json.loads((self.repo / slots.PATH).read_bytes())
        header = next(row["binding"] for row in data["slots"] if "container" in row["binding"])
        header["bindings"]["children"].append(child)
        self.write(slots.PATH, json.dumps(data))
        self.commit("Register a missing child in the Web header graph")
        code, _, error = self.ui()
        self.assertEqual(code, 1, error)
        self.assertIn(f"{child}: missing or empty slot source", error)

    def test_registration_checks_the_merge_when_main_removed_the_host(self):
        self.register(WEB)
        self.commit("Register an existing host")
        self.assertEqual(self.ui()[0], 0)
        self.on_main(lambda: (self.repo / WEB).unlink())
        self.assertIn(f"{WEB}: missing or empty slot source", self.ui()[2])

    def test_copy_and_style_edits_pass_but_empty_or_deleted_hosts_fail(self):
        path = "apple/PersonaWatch/WatchMeetingViews.swift"
        self.on_main(lambda: self.write(path, 'struct WatchMinutesList { var body: some View { Text("One") } }'))
        self.git("merge", "-q", "main")
        self.write(path, 'struct WatchMinutesList { var body: some View { Text("Two").padding() } }')
        self.commit("Change copy and spacing")
        self.assertEqual(self.ui()[0], 0)
        for content in ("", "  \n", None):
            with self.subTest(content=content):
                if content is None:
                    (self.repo / path).unlink()
                else:
                    self.write(path, content)
                self.commit("Remove host content without editing the catalog")
                code, _, error = self.ui()
                self.assertEqual(code, 1, error)
                self.assertIn(f"{path}: missing or empty slot source", error)

    def test_new_host_registered_in_same_change_survives_sparse_checkout(self):
        path = "apple/PersonaWatch/Status.swift"
        data = json.loads((self.repo / slots.PATH).read_bytes())
        data["slots"].append(dict(client="watchos", surface="status", adapter="swift",
                                  binding={path: {"containers": ["Status"]}}))
        self.write(slots.PATH, json.dumps(data))
        self.write(path, 'struct Status: View { var body: some View { Text("Ready") } }')
        self.commit("Register a new host with its source")
        self.git("sparse-checkout", "set", "--no-cone", "/scripts/ci/")
        self.assertFalse((self.repo / path).exists())
        code, _, error = self.ui()
        self.assertEqual(code, 0, error)
