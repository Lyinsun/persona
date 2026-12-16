"""Exact, audited page bodies. Ownership and directory names grant no exemptions."""
import json
from pathlib import PurePosixPath
import re

from . import slots
from .lexical import tokens


PATH = "spec/ui-governance/page-exemptions.json"
# Use the production root as the client. Only page implementation files are eligible.
SUFFIXES = {
    "web": (".tsx", ".jsx"), "apple": (".swift", ".loom"), "android": (".kt",),
    "harmony": (".ets",), "desktop": (".tsx", ".jsx"), "browser-extension": (".html", ".jsx", ".tsx"),
}
# Applied only to proposed exceptions, never to discover controls across the tree.
SHARED = re.compile(r"chat|conversation|message|timeline|composer|sidebar|navigation|navigator|"
                    r"tabbar|router|shell|root|^nav|^appbar|^mainactivity|^settings(home|categor|entries)")
SHARED_SYMBOLS = {"ConversationContent", "ChatView", "ConversationTimeline", "MessageStream",
                  "MessageList", "RootView", "AppShell", "NavigationRoot", "ShellHeaderSlots"}


def parse(text, hosts):
    try:
        data = json.loads(text, object_pairs_hook=lambda pairs: slots.unique(pairs, PATH))
    except json.JSONDecodeError as error:
        raise ValueError(f"{PATH}: {error}") from error
    if not isinstance(data, dict) or set(data) != {"pages"} or not isinstance(data["pages"], list):
        raise ValueError(f"{PATH}: expected a pages array")
    paths = set()
    for row in data["pages"]:
        if (not isinstance(row, dict) or set(row) != {"client", "path", "rationale"} or
                any(not isinstance(field, str) or not field.strip() for field in row.values())):
            raise ValueError(f"{PATH}: invalid page, expected client, path and rationale")
        path, client = row["path"], row["client"]
        if (not slots.valid_source(path) or re.search(r"[*?\[\]{}]", path) or client != path.partition("/")[0]
                or not path.endswith(SUFFIXES.get(client, ()))):
            raise ValueError(f"{PATH}: invalid page source for {client}: {path!r}")
        if path in paths:
            raise ValueError(f"{PATH}: duplicate page {path}")
        file = PurePosixPath(path)
        if (path in hosts or file.stem.lower() in {"app", "main", "index"} or
                any(SHARED.search(re.sub("[-_.]", "", part.lower())) for part in file.parts)):
            raise ValueError(f"{PATH}: protected UI source {path}")
        paths.add(path)
    return paths


def check_source(path, data):
    words = tokens(data.decode()) if data else []
    if not words:
        raise ValueError(f"{PATH}: missing or empty page {path}")
    # A shared body cannot become a page by renaming its file.
    if any(SHARED_SYMBOLS.intersection(word[0].split(".")) for word in words):
        raise ValueError(f"{PATH}: protected UI content in {path}")
