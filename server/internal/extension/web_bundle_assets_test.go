package extension

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/nwverse/persona/sdk/go/wire"
	"github.com/nwverse/persona/server/internal/extwire"
)

func TestWebBundleModernBuild(t *testing.T) {
	files := map[string]string{
		"index.html":          `<link rel="stylesheet" href="./assets/style-42.css"><img src="assets/icon.svg"><script type="module" src="./assets/index-42.js"></script>`,
		"assets/index-42.js":  `import {chart} from "./chart-12.mjs";chart()`,
		"assets/chart-12.mjs": `import data from "./chart.json";export function chart(){return "` + strings.Repeat("abcdefgh", 96<<10) + `"}`,
		"assets/style-42.css": `@import "./fonts.css";main{background:url(icon.webp)}`,
		"assets/fonts.css":    `@font-face{font-family:Local;src:url(./ui.woff2)}`,
	}
	media := map[string]struct{ kind, body string }{
		"icon.svg":   {"image/svg+xml", `<svg xmlns="http://www.w3.org/2000/svg"><path fill="url(#sky)" d="M0 0"/></svg>`},
		"icon.png":   {"image/png", "\x89PNG\r\n\x1a\n"},
		"icon.jpg":   {"image/jpeg", "\xff\xd8\xff\xe0"},
		"icon.jpeg":  {"image/jpeg", "\xff\xd8\xff\xe1"},
		"icon.webp":  {"image/webp", "RIFF\x06\x00\x00\x00WEBPVP8L"},
		"icon.gif":   {"image/gif", "GIF89a"},
		"icon.avif":  {"image/avif", "\x00\x00\x00\x18ftypmif1\x00\x00\x00\x00mif1avif"},
		"ui.woff2":   {"font/woff2", "wOF2\x00\x01\x00\x00"},
		"ui.woff":    {"font/woff", "wOFF\x00\x01\x00\x00"},
		"chart.json": {"application/json", `{"series":[4,8,15]}`},
	}
	for name, resource := range media {
		files["assets/"+name] = resource.body
	}
	registry, _, _ := newTestRegistry(t)
	installed, preview := installWebFixture(t, registry, webPackageFixture(t, "1.0.0", "static", files))
	snapshot := installed.WebBundleSnapshot("page")
	writeWebTestFile(t, installed.Dir, "web/static/page/assets/ui.woff2", "changed after sealing")
	intent := extwire.WebBundleIntent{Digest: extwire.PageDigest(preview.WebBundleSnapshot("page").Digest()), PageRevision: "revision"}
	payload := snapshot.Payload(extwire.WebBundleInstance{WebBundleIntent: intent})
	if len(snapshot.Files()) != len(files) || string(payload.Digest) != snapshot.Digest() || payload.Revision != intent.PageRevision || payload.HTML != files["index.html"] {
		t.Fatal("installed payload lost sealed contents or identity")
	}
	for _, file := range snapshot.Files() {
		if file.Sha256 != fmt.Sprintf("%x", sha256.Sum256([]byte(files[file.Path]))) {
			t.Fatalf("digest changed for %s", file.Path)
		}
	}
	if payload.Resources.Scripts["assets/index-42.js"] != files["assets/index-42.js"] || payload.Resources.Scripts["assets/chart-12.mjs"] != files["assets/chart-12.mjs"] ||
		payload.Resources.Styles["assets/style-42.css"] != files["assets/style-42.css"] || payload.Resources.Styles["assets/fonts.css"] != files["assets/fonts.css"] {
		t.Fatal("lost a script or stylesheet chunk")
	}
	for name, resource := range media {
		if payload.Assets["assets/"+name] != "data:"+resource.kind+";base64,"+base64.StdEncoding.EncodeToString([]byte(resource.body)) {
			t.Errorf("missing or mistyped resource %s", name)
		}
	}
}

func TestWebBundleRejectsUnsafeResources(t *testing.T) {
	for _, test := range []struct{ name, body string }{
		{"bad.woff2", "\x7fELF\x02\x01"}, {"bad.png", "alert(1)"}, {"bad.jpg", "GIF89a"},
		{"bad.avif", "\x00\x00\x00\x10ftypmp42\x00\x00\x00\x00"}, {"bad.json", `console.log(1)`},
		{"bad.js", "\x00asm\x01\x00\x00\x00"}, {"bad.wasm", "\x00asm"}, {"bad.bin", "\x7fELF"},
		{"bad.js", "\x7fELF"}, {"bad.css", "\x00asm"}, {"bad.png", "\x00asm"}, {"bad.woff", "wOF2"},
		{"bad.svg", `<svg><script>alert(1)</script></svg>`}, {"bad.svg", `<svg onload="alert(1)"/>`},
		{"bad.svg", `<svg><use href="&#x68;ttps://example.com/i.svg#icon"/></svg>`},
		{"bad.svg", `<svg><foreignObject><div/></foreignObject></svg>`}, {"bad.svg", `<html/>`},
		{"bad.svg", `<svg><style>@import 'remote.css';</style></svg>`},
		{"bad.svg", `<svg><path fill="url(//example.com/ink)"/></svg>`},
		{"bad.css", `@import "https://example.com/theme.css";`}, {"bad.js", `fetch("https://example.com/data")`},
		{"index.html", `<img src="//example.com/icon.png">`}, {"index.html", `<script src="/absolute.js"></script>`},
		{"index.html", `<script src="missing.js"></script>`}, {"assets/app.js", `import "../main.js"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			files := map[string]string{"index.html": "<main>Example</main>", "main.js": ""}
			files[test.name] = test.body
			registry, _, _ := newTestRegistry(t)
			if _, err := registry.Preview(t.Context(), webPackageFixture(t, "1.0.0", "static", files), ""); err == nil {
				t.Fatalf("accepted unsafe %s", test.name)
			}
		})
	}
}

func TestWebBundlePageBudget(t *testing.T) {
	files := []wire.WebBundleFile{{Path: "app.js", Bytes: wire.WebBundlePageBytesMost - 1}, {Path: "index.html", Bytes: 1}}
	for index := range files {
		files[index].Sha256 = strings.Repeat("a", 64)
	}
	for _, valid := range []bool{true, false} {
		raw, err := json.Marshal(wire.WebBundle{Tier: wire.WebBundleTierStatic, Entry: "index.html", Files: files})
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, new(WebBundleSpec)); (err == nil) != valid {
			t.Fatalf("combined page budget: %v, want valid=%t", err, valid)
		}
		files[1].Bytes++
	}
}
