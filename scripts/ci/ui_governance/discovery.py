"""Production client boundaries and the small, shared interaction allowlist."""
from collections import Counter
from html.parser import HTMLParser
import json
from pathlib import Path
import re
import sys

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "test"))
import module_classification as classification


CLASSIFICATION = "schema/module-classification.txt"
SCRIPTS = (".ts", ".tsx", ".js", ".jsx", ".mjs", ".cts")
ROOTS = ("web/src/", "apple/", "android/", "harmony/", "desktop/", "browser-extension/")
TEST = re.compile(r"(?:^|/)(?:__tests__|tests?|androidTest|ohosTest|testdata|fixtures|node_modules|build|e2e|"
                  r"[^/]*Tests)/|(?:[.](?:spec|test)|Tests?)\.[^.]+$", re.I)
SETTINGS = re.compile(r"^web/src/views/settings(?:-v2)?/|^apple/Persona/Views/Settings/|"
                      r"^android/feature/settings/|^harmony/.*/settings/", re.I)
CATEGORY = re.compile(r"^Settings(?:Home|Entries|Navigation|View|V2|Categor)|^Categor|^registry\.", re.I)


def loom_screen(path):
    return (path.startswith("apple/Mac/Sources/PersonaMacLoom/Screens/") and path.endswith(".loom")
            and not TEST.search(path))


def production(path):
    return (path.startswith(ROOTS) and not TEST.search(path) and
            (path.endswith(SCRIPTS + (".swift", ".kt", ".ets", ".html", ".xml")) or
             loom_screen(path) or path == "browser-extension/manifest.json"))


class Ownership:
    def __init__(self, text, pages=()):
        self.pages = pages
        self.modules, self.rules = classification.parse(text)

    def internal(self, path):
        """Identify cross-owner mounts and moves. Never skip a source based on ownership."""
        if SETTINGS.match(path) and not CATEGORY.match(path.rsplit("/", 1)[-1]):
            return True
        kind = path.partition("/")[0]
        if kind == "android":
            unit = ":" + path.partition("/src/")[0].partition("/")[2].replace("/", ":")
            target, _ = classification.classify(unit, "gradle", self.rules)
            return target in self.modules
        unit = path.rpartition("/")[0]
        while unit:
            target, _ = classification.classify(unit, kind, self.rules)
            if target is not None:
                return target in self.modules
            unit = unit.rpartition("/")[0]
        return False


# Match the operation, never a substring of an action ID, a test selector or translated copy.
REQUIRED = re.compile(r"(?:on|handle)?(?:confirm|cancel|close|dismiss|expand|collapse|toggleExpanded|"
                      r"copy(?:Text|ToClipboard|Message|Link)?|writeText|(?:go|navigate)?back|retry|"
                      r"send(?:Message)?|stop(?:Generation)?|approve(?:Request)?|pair(?:Device)?|"
                      r"recover|restore|openSettings|showSettings)(?:Button)?", re.I)


def atomic(target):
    if not re.fullmatch(r"[\w.:]+", target):
        return False
    return bool(REQUIRED.fullmatch(re.split(r"[.:]", target)[-1]))


class Markup(HTMLParser):
    def __init__(self, path):
        super().__init__()
        self.ids = set()
        self.entries = Counter()
        self.preferences = ({"toggle-selection-btn", "toggle-annotate-btn", "toggle-inpage-hotkeys",
                             "toggle-context-menus"} if path == "browser-extension/popup.html" else set())

    def handle_starttag(self, tag, attrs):
        fields = dict(attrs)
        if fields.get("id"):
            self.ids.add(fields["id"])
        if (tag == "input" and fields.get("type") == "checkbox" and fields.get("id") in self.preferences
                and "checked" not in fields and "role" not in fields and not any(k.startswith("on") for k in fields)):
            self.preferences.remove(fields["id"])
            return
        if (tag in {"button", "a", "option", "switch", "imagebutton", "togglebutton", "shortcut"}
                or tag == "input" and fields.get("type") in {"button", "checkbox", "radio"}
                or tag == "item" and "android:id" in fields
                or fields.get("role") in {"button", "link", "switch", "menuitem"} or "onclick" in fields):
            target = fields.get("onclick") or fields.get("android:onclick") or ""
            if not atomic(target.removesuffix("()")):
                key = tuple(fields.get(k) or "" for k in ("id", "href", "value", "android:id", "android:shortcutid"))
                self.entries[tag, key, target] += 1


def system_entries(path, text):
    if path == "browser-extension/manifest.json":
        manifest = json.loads(text or "{}")
        entries = Counter(("command", name) for name in manifest.get("commands", {}))
        for name in ("action", "side_panel", "options_ui"):
            if name in manifest:
                value = manifest[name]
                entries[name, value.get("default_popup") or value.get("default_path") or value.get("page")] += 1
        return entries
    parser = Markup(path)
    parser.feed(text)
    parser.close()
    return parser.entries
