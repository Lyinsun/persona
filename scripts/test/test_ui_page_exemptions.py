"""Only audited, exact business page paths can opt out of page-local discovery."""
import json
from pathlib import Path
import re
import sys
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "ci"))
from test_changed_ratchets import CommandCase, ROOT, WEB_TS
from ui_governance import pages, slots


PAGE = "web/src/modules/voice/AudioPage.tsx"
SOURCE = "export function AudioPage() { return <section /> }"


def record(path=PAGE, **fields):
    return {"client": "web", "path": path, "rationale": "Isolated audio editor body", **fields}


class PageContractTests(unittest.TestCase):
    def test_documented_example_is_a_valid_single_page_record(self):
        guide = (ROOT / "docs/architecture/core-ui-governance.md").read_text(encoding="utf-8")
        example = next(json.loads(block) for block in re.findall(r"```json\n(.*?)\n```", guide, re.S)
                       if '"rationale"' in block)
        self.assertEqual(pages.parse(json.dumps({"pages": [example]}), slots.local().source_paths), {example["path"]})


class PageTests(CommandCase):
    def ui(self):
        return self.run_main("--head", "change", "--ui-only")

    def register(self, *rows):
        self.write(pages.PATH, json.dumps({"pages": rows}))

    def seed(self, path=PAGE, source=SOURCE, *, audited=False):
        def install():
            self.write(path, source)
            if audited:
                self.register(record(path))
        self.on_main(install)
        self.git("merge", "-q", "main")

    def test_valid_registration_reads_the_parent_and_the_sparse_merge(self):
        self.seed()
        self.register(record())
        self.commit("Audit a standalone page")
        self.git("sparse-checkout", "set", "--no-cone", "/scripts/ci/")
        self.assertFalse((self.repo / PAGE).exists())
        self.assertEqual(self.ui()[0], 0)
        self.on_main(lambda: self.git("rm", "--sparse", PAGE))
        self.assertIn(PAGE, self.ui()[2])

    def test_manifest_cannot_be_removed_or_redirected(self):
        manifest = self.repo / pages.PATH
        manifest.unlink()
        self.commit("Remove the page policy")
        self.assertIn(pages.PATH, self.ui()[2])
        manifest.symlink_to("slots.json")
        self.commit("Redirect the page policy")
        self.assertIn(pages.PATH, self.ui()[2])

    def test_rejects_bad_structure_and_nonspecific_paths(self):
        self.seed()
        for rows in ([record(), record()], [record(client="apple")], [record(rationale="  ")],
                     [record(children=True)], [record(path="")], [record(path=None)]):
            self.register(*rows)
            self.commit("Submit an invalid audit")
            self.assertIn(pages.PATH, self.ui()[2])
        for text in ("", "{}", '{"pages":[],"pages":[]}', '{"pages":{}}'):
            self.write(pages.PATH, text)
            self.commit("Break the page contract")
            self.assertIn(pages.PATH, self.ui()[2])
        for path in ("modules/*", "web/src/*Page.tsx", "web/src/settings/**", "web/src/?.tsx", "web/src/[A].tsx",
                     "web/src/../views/Page.tsx", "web/src//Demo.tsx", "web/src/./Demo.tsx", "web/src/test/Demo.tsx",
                     "web/src/__tests__/Demo.tsx", "web/src/Demo.spec.tsx", "docs/Demo.tsx", "web/src/lib/tools.ts"):
            with self.subTest(path=path):
                self.register(record(path))
                self.commit("Attempt a nonproduction path or pattern")
                self.assertIn("invalid page", self.ui()[2])

    def test_never_exempts_conversation_navigation_or_registered_sources(self):
        for path in ("web/src/views/ConversationContent.tsx", "web/src/views/chat/Tools.tsx",
                     "web/src/views/ChatView.tsx", "web/src/messages/Body.tsx", "web/src/MessageStream.tsx",
                     "web/src/ThreadTimeline.tsx", "web/src/NavigationBar.tsx", "web/src/RootShell.tsx",
                     "web/src/App.tsx", "web/src/Sidebar.tsx", "web/src/views/AgentsPage.tsx",
                     "web/src/modules/health/Health.tsx"):
            with self.subTest(path=path):
                self.register(record(path))
                self.commit("Attempt to exclude a shared surface")
                self.assertIn("protected", self.ui()[2])

    def test_all_registered_paths_are_reserved_even_without_a_shell_name(self):
        hosts = slots.local().source_paths
        for path in sorted(hosts):
            with self.subTest(path=path), self.assertRaises(ValueError):
                pages.parse(json.dumps({"pages": [record(path, client=path.split("/")[0])]}), hosts)

    def test_native_exemption_does_not_reach_a_settings_sibling(self):
        path = "apple/Persona/Views/Settings/AudioEditor.swift"
        sibling = "apple/Persona/Views/Settings/Controls.swift"
        self.on_main(lambda: (self.write(path, "struct Editor {}"), self.register(record(path, client="apple"))))
        self.git("merge", "-q", "main")
        for file in (path, sibling):
            self.write(file, 'struct Editor { var body: some View { Button(action: trim) {} } }')
        self.commit("Change an audited editor and another settings view")
        code, _, error = self.ui()
        self.assertEqual(code, 1, error)
        self.assertIn(sibling, error)
        self.assertNotIn(path, error)

    def test_new_slot_cannot_overlap_an_existing_audit(self):
        self.seed(audited=True)
        data = json.loads((ROOT / slots.PATH).read_bytes())
        data["slots"].append(dict(client="web", surface="tools", adapter="react",
                                  binding={PAGE: {"containers": ["AudioPage"]}}))
        self.write(slots.PATH, json.dumps(data))
        self.commit("Make the audited path a host")
        self.assertIn("protected", self.ui()[2])

    def test_empty_deleted_repurposed_and_symlinked_pages_fail_closed(self):
        self.seed(audited=True)
        for content in ("  \n", "// retired", "export function ConversationContent() { return <section /> }", None, "link"):
            with self.subTest(content=content):
                if content == "link":
                    (self.repo / PAGE).symlink_to("Elsewhere.tsx")
                elif content is None:
                    (self.repo / PAGE).unlink()
                else:
                    self.write(PAGE, content)
                self.commit("Invalidate the audited page")
                self.assertIn(PAGE, self.ui()[2])

    @unittest.skipUnless(WEB_TS.is_file(), "requires the trusted Web TypeScript install")
    def test_audited_body_only_does_not_cover_children_siblings_or_launchers(self):
        self.seed(audited=True)
        self.write(PAGE, SOURCE.replace("<section />", "<button onClick={trim} />"))
        self.commit("Edit the approved body")
        self.assertEqual(self.ui()[0], 0)
        for path in ("web/src/modules/voice/AudioPage/Child.tsx", "web/src/modules/voice/OtherPage.tsx"):
            self.write(path, "export const Extra = () => <button onClick={publish} />")
        launcher = "web/src/views/Launcher.tsx"
        self.write(launcher, 'import {AudioPage} from "../modules/voice/AudioPage"; const Tools = () => <AudioPage />')
        self.commit("Add new controls outside the approved page")
        code, _, error = self.ui()
        self.assertEqual(code, 1, error)
        for name in ("Child.tsx", "OtherPage.tsx", launcher):
            self.assertIn(name, error)
        self.assertNotIn("trim", error)

    @unittest.skipUnless(WEB_TS.is_file(), "requires the trusted Web TypeScript install")
    def test_a_candidate_cannot_grant_itself_an_exemption(self):
        self.seed()
        self.register(record())
        self.write(PAGE, SOURCE.replace("<section />", "<button onClick={publish} />"))
        self.commit("Try to add and exempt an action together")
        code, _, error = self.ui()
        self.assertEqual(code, 1, error)
        self.assertIn("publish", error)
        self.assertIn(pages.PATH, error)

    @unittest.skipUnless(WEB_TS.is_file(), "requires the trusted Web TypeScript install")
    def test_removing_an_audit_restores_coverage_immediately(self):
        self.seed(audited=True)
        self.register()
        self.write(PAGE, SOURCE.replace("<section />", "<button onClick={publish} />"))
        self.commit("Remove the audit and add an action")
        self.assertIn("publish", self.ui()[2])
