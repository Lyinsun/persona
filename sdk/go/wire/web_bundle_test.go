package wire

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestWebBundleFileLimits(t *testing.T) {
	page := WebBundle{Tier: WebBundleTierStatic, Entry: "index.html"}
	file := WebBundleFile{Path: page.Entry, Bytes: WebBundleFileBytesMost, Sha256: strings.Repeat("a", 64)}
	page.Files = append(page.Files, file)
	check := func(valid bool) {
		t.Helper()
		raw, err := json.Marshal(page)
		if err != nil {
			t.Fatal(err)
		}
		if err := ValidateJSON("WebBundle", raw); (err == nil) != valid {
			t.Fatalf("%d files, %d entry bytes: %v, want valid=%t", len(page.Files), page.Files[0].Bytes, err, valid)
		}
	}
	check(true)
	page.Files[0].Bytes++
	check(false)
	page.Files[0].Bytes = 1
	file.Bytes = 0
	for index := 1; index <= WebBundleFilesMost; index++ {
		file.Path = fmt.Sprintf("scripts/%03d.js", index)
		page.Files = append(page.Files, file)
		if len(page.Files) == WebBundleFilesMost {
			check(true)
		}
	}
	check(false)
}
