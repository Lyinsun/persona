package extmgr

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/extension"
)

// new → test → pack, on each template: what `personad extension …` does for someone writing an extension.
func TestNewTestPackTemplates(t *testing.T) {
	if testing.Short() {
		t.Skip("builds programs")
	}
	t.Setenv("PERSONA_LANG", "en") // what the commands print reads in the terminal's language (#5520)
	for _, template := range []string{"go", "ts"} {
		t.Run(template, func(t *testing.T) {
			tool := map[string]string{"go": "go", "ts": "bun"}[template]
			if _, err := exec.LookPath(tool); err != nil {
				t.Skipf("no %s here", tool)
			}
			dir := filepath.Join(t.TempDir(), "demo")
			var out bytes.Buffer
			if err := newExtension("demo-"+template, template, "演示", dir, &out); err != nil {
				t.Fatal(err)
			}
			if err := newExtension("demo-"+template, template, "演示", dir, &out); err == nil {
				t.Fatal("new into a directory that has files")
			}
			for _, f := range []string{"persona-extension.json", "README.md", ".gitignore"} {
				if b, err := os.ReadFile(filepath.Join(dir, f)); err != nil || strings.Contains(string(b), "{{") {
					t.Fatalf("%s: %v %q", f, err, b)
				}
			}
			sdkFile := map[string]string{"go": "sdk/go/ext/ext.go", "ts": "sdk/ts/src/index.ts"}[template]
			if _, err := os.Stat(filepath.Join(dir, sdkFile)); err != nil {
				t.Fatalf("the SDK is not copied in: %v", err)
			}
			if template == "go" {
				cmd := exec.Command("go", "test", "./...")
				cmd.Dir = dir
				if b, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("go test in the new extension: %v\n%s", err, b)
				}
			}
			ctx := context.Background()
			out.Reset()
			var errs bytes.Buffer
			if err := testExtension(ctx, dir, &out, &errs); errors.Is(err, errBunUnsigned) {
				t.Skipf("the bun here cannot build for this Mac: %v", err) // the machine's bun, not the template (#2555)
			} else if err != nil {
				t.Fatalf("test: %v\n%s\n%s", err, out.String(), errs.String())
			}
			if !strings.Contains(out.String(), "✓ Manifest and package (demo-"+template) || !strings.Contains(out.String(), "✓ Protocol: handshake") {
				t.Fatalf("test said: %s", out.String())
			}
			here := runtime.GOOS + "-" + runtime.GOARCH
			out.Reset()
			if err := packExtension(ctx, dir, map[string]string{"platforms": here}, &out, &errs); err != nil {
				t.Fatalf("pack: %v\n%s", err, errs.String())
			}
			names := tarNames(t, filepath.Join(dir, "dist", "demo-"+template+"-0.1.0.tar.gz"))
			want := []string{"demo-" + template + "-0.1.0/README.md", "demo-" + template + "-0.1.0/bin/demo-" + template + "-" + here,
				"demo-" + template + "-0.1.0/persona-extension.json", "demo-" + template + "-0.1.0/persona-plugin.json"}
			if !slices.Equal(names, want) {
				t.Fatalf("the package holds %v, want %v (no source, no SDK)", names, want)
			}
			if !strings.Contains(out.String(), `"sha256"`) {
				t.Fatalf("pack printed no index entry: %s", out.String())
			}
		})
	}
}

// The package carries the manifest under both names and without its tags: hubs from before the rename read only
// persona-plugin.json, and hubs from before tags refuse a manifest with a field they don't know.
func TestPackWritesTheManifestForOlderHubs(t *testing.T) {
	dir := t.TempDir()
	src := `{"manifest_version": 1, "id": "tagged", "name": "Tagged", "version": "1.0.0", "tags": ["示例", "开发"],
 "contributes": {"prompts": [{"id": "hi", "kind": "quick", "title": "Hi", "text": "Say hi."}]}}`
	if err := os.WriteFile(filepath.Join(dir, "persona-extension.json"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errs bytes.Buffer
	if err := packExtension(context.Background(), dir, nil, &out, &errs); err != nil {
		t.Fatalf("pack: %v\n%s", err, errs.String())
	}
	files := tarFiles(t, filepath.Join(dir, "dist", "tagged-1.0.0.tar.gz"))
	extensionJSON, pluginJSON := files["tagged-1.0.0/persona-extension.json"], files["tagged-1.0.0/persona-plugin.json"]
	if extensionJSON == "" || extensionJSON != pluginJSON {
		t.Fatalf("the two manifests: %q and %q", extensionJSON, pluginJSON)
	}
	var fields map[string]any
	if err := json.Unmarshal([]byte(extensionJSON), &fields); err != nil || fields["tags"] != nil || fields["id"] != "tagged" {
		t.Fatalf("packaged manifest %v: %v", fields, err)
	}
	if src, _ := os.ReadFile(filepath.Join(dir, "persona-extension.json")); !strings.Contains(string(src), `"tags"`) {
		t.Fatal("pack changed the source manifest")
	}
}

func tarFiles(t *testing.T, path string) map[string]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		files[h.Name] = string(b)
	}
	return files
}

func tarNames(t *testing.T, path string) []string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
	}
	slices.Sort(names)
	return names
}

func TestNewRefusesBadInput(t *testing.T) {
	var out bytes.Buffer
	for _, c := range [][3]string{{"Bad ID", "go", "x"}, {"ok", "rust", "x"}, {"ok", "go", `a"b`}} {
		if err := newExtension(c[0], c[1], c[2], filepath.Join(t.TempDir(), "x"), &out); err == nil {
			t.Errorf("new %v: no error", c)
		}
	}
	// The refusals read in the terminal's language (#5520).
	for _, tt := range []struct{ lang, template, want string }{
		{"en", "rust", `The templates are go and ts; there is no "rust"`},
		{"ja", "rust", `テンプレートは go と ts だけです（"rust" はありません）`},
		{"zh-Hans", "rust", `模板只有 go 和 ts，没有 "rust"`},
	} {
		t.Setenv("PERSONA_LANG", tt.lang)
		if err := newExtension("ok", tt.template, "x", filepath.Join(t.TempDir(), "x"), &out); err == nil || err.Error() != tt.want {
			t.Errorf("%s: %v, want %q", tt.lang, err, tt.want)
		}
	}
}

// A new extension's next steps, in the terminal's language, with the commands as they are typed.
func TestNewPrintsNextStepsInTheTerminalLanguage(t *testing.T) {
	t.Setenv("PERSONA_LANG", "en")
	dir := filepath.Join(t.TempDir(), "demo")
	var out bytes.Buffer
	if err := newExtension("demo-steps", "go", "Demo", dir, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Wrote the extension demo-steps in " + dir + " (go template). Next:",
		"  go test ./...                 unit tests and conformance checks\n",
		"personad extension dev", "try it on this machine’s hub", "personad extension pack"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in:\n%s", want, out.String())
		}
	}
	if _, err := openProject(filepath.Join(t.TempDir(), "nothing")); err == nil || !strings.HasPrefix(err.Error(), "There is no persona-extension.json in ") {
		t.Errorf("no manifest: %v", err)
	}
}

// An extension of an extension repository (extensions/<id>/, one go.mod at the repository's root) is built as Go; a
// TypeScript one there is still TypeScript, and the search for a go.mod stops at the repository.
func TestOpenProjectInARepository(t *testing.T) {
	repo := t.TempDir()
	write := func(path, s string) {
		p := filepath.Join(repo, path)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	manifest := func(id string) string {
		return `{"manifest_version": 1, "id": "` + id + `", "name": "` + id + `", "version": "1.0.0", "engines": {"extension_protocol": 1},
 "runtime": {"command": "bin/` + id + `"}, "contributes": {"ui": [{"id": "` + id + `", "title": "x", "placement": "nav_page"}]}}`
	}
	write("go.mod", "module example.com/exts\n")
	write("extensions/gox/persona-extension.json", manifest("gox"))
	write("extensions/tsx/persona-extension.json", manifest("tsx"))
	write("extensions/tsx/src/main.ts", "")
	for id, kind := range map[string]string{"gox": "go", "tsx": "ts"} {
		p, err := openProject(filepath.Join(repo, "extensions", id))
		if err != nil || p.kind != kind {
			t.Fatalf("%s: %+v %v", id, p, err)
		}
	}
	write("extensions/decl/persona-extension.json", `{"manifest_version": 1, "id": "decl", "name": "Decl", "version": "1.0.0",
 "contributes": {"providers": [{"id": "decl", "name": "Decl", "base_url": "https://example.com"}]}}`)
	if p, err := openProject(filepath.Join(repo, "extensions", "decl")); err != nil || p.kind != "" {
		t.Fatalf("a declarative extension in a Go repository: %+v %v", p, err)
	}
	// a repository of its own (.git) without a go.mod: not Go, even if a directory above has one
	write("inner/.git/HEAD", "ref: refs/heads/main\n")
	write("inner/extensions/x/persona-extension.json", manifest("x"))
	if _, err := openProject(filepath.Join(repo, "inner", "extensions", "x")); err == nil {
		t.Fatal("a go.mod above the repository is not the extension's")
	}
}

func TestPackExtensionRejectsInvalidWebShellBundle(t *testing.T) {
	dir := t.TempDir()
	manifest := `{"manifest_version": 1, "id": "broken-shell", "name": "Broken Shell", "version": "1.0.0", "contributes": {"web_shells": [{"id": "main", "name": "Main", "dir": "dist"}]}}`
	if err := os.WriteFile(filepath.Join(dir, "persona-extension.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := openProject(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.tarball(nil); err == nil {
		t.Fatal("expected tarball to fail when declared web_shell dir is missing")
	}
}

func TestPackExtensionIncludesStaticWebBundle(t *testing.T) {
	dir := t.TempDir()
	const body = `<main>Example</main><script type="module" src="./assets/index-42.js"></script>`
	const entry = "web/static/page/nested/index.html"
	const chunk = "web/static/page/nested/assets/index-42.js"
	script := `const data="` + strings.Repeat("a", 512<<10) + `";`
	manifest := fmt.Sprintf(`{
  "manifest_version":1,"id":"static-web","name":"Example","version":"1.0.0",
  "contributes":{"ui":[{"id":"page","title":"Example","placement":"nav_page","web_bundle":{
    "tier":"static","entry":"nested/index.html","files":[{"path":"nested/assets/index-42.js","sha256":"%x","bytes":%d},{"path":"nested/index.html","sha256":"%x","bytes":%d}]
  }}]}
}`, sha256.Sum256([]byte(script)), len(script), sha256.Sum256([]byte(body)), len(body))
	if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, chunk)), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{entry: body, chunk: script, extension.ManifestFile: manifest} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out := t.TempDir()
	if err := packExtension(t.Context(), dir, map[string]string{"out": out}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	root, err := extension.Stage(t.Context(), extension.Source{Kind: "file", Path: filepath.Join(out, "static-web-1.0.0.tar.gz")}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(root, entry)); err != nil || string(got) != body {
		t.Fatalf("packed entry = %q, %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(root, chunk)); err != nil || string(got) != script {
		t.Fatalf("packed script chunk = %d bytes, %v", len(got), err)
	}
}

func TestTestExtensionHTTPHealthPasses(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go here")
	}
	t.Setenv("PERSONA_LANG", "en")

	t.Run("rpc_and_http", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "demo-http")
		var out, errs bytes.Buffer
		if err := newExtension("demo-http", "go", "Demo HTTP", dir, &out); err != nil {
			t.Fatal(err)
		}
		manifestPath := filepath.Join(dir, "persona-extension.json")
		raw, err := os.ReadFile(manifestPath)
		if err != nil {
			t.Fatal(err)
		}
		updated := strings.Replace(string(raw), `"runtime": {`, `"runtime": {"http": true,`, 1)
		if updated == string(raw) {
			t.Fatal("failed to enable runtime.http in template manifest")
		}
		if err := os.WriteFile(manifestPath, []byte(updated), 0o644); err != nil {
			t.Fatal(err)
		}
		mainSrc := `package main

import (
	_ "embed"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"

	"github.com/nwverse/persona/sdk/go/ext"
)

//go:embed persona-extension.json
var manifest []byte

func main() {
	_ = os.WriteFile(filepath.Join(os.Getenv("PERSONA_EXTENSION_DIR"), "socket.txt"), []byte(os.Getenv("PERSONA_EXTENSION_SOCKET")), 0o644)
	ext.Main(program())
}

func program() ext.Program {
	var m struct{ ID, Name, Version string }
	_ = json.Unmarshal(manifest, &m)
	a := &app{name: m.Name, greeting: "Hello"}
	return ext.Program{
		ID: m.ID, Version: m.Version, Manifest: manifest,
		Init: a.init,
		UI:   map[string]ext.Page{"demo-http": {Render: a.home, Action: a.homeAction}, "demo-http-today": {Render: a.today}},
		HTTP: http.NotFoundHandler(),
	}
}
`
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(mainSrc), 0o644); err != nil {
			t.Fatal(err)
		}
		out.Reset()
		if err := testExtension(context.Background(), dir, &out, &errs); err != nil {
			t.Fatalf("testExtension failed: %v\nstdout:\n%s\nstderr:\n%s", err, out.String(), errs.String())
		}
		if !strings.Contains(out.String(), "✓ HTTP: GET /health returned 200") || !strings.Contains(out.String(), "✓ Protocol: handshake") {
			t.Fatalf("unexpected output:\n%s", out.String())
		}
		sock := readRecordedSocket(t, dir)
		if sock == "" || len(sock) > maxSocketPath {
			t.Fatalf("invalid injected PERSONA_EXTENSION_SOCKET: %q (len=%d, max=%d)", sock, len(sock), maxSocketPath)
		}
		assertSocketCleanedUp(t, sock)
	})

	t.Run("http_only", func(t *testing.T) {
		dir := writeHTTPOnlyExtension(t, "http-only", `
	ln, err := net.Listen("unix", sock)
	if err != nil {
		os.Exit(3)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	_ = http.Serve(ln, mux)
`)
		for _, tt := range []struct{ lang, want string }{
			{"en", "✓ HTTP: GET /health returned 200"},
			{"zh-Hans", "✓ HTTP：GET /health 返回 200"},
			{"ja", "✓ HTTP：GET /health が 200 を返しました"},
		} {
			t.Run(tt.lang, func(t *testing.T) {
				t.Setenv("PERSONA_LANG", tt.lang)
				var out, errs bytes.Buffer
				if err := testExtension(context.Background(), dir, &out, &errs); err != nil {
					t.Fatalf("testExtension failed: %v\nstdout:\n%s\nstderr:\n%s", err, out.String(), errs.String())
				}
				if !strings.Contains(out.String(), tt.want) {
					t.Fatalf("missing localized HTTP health line %q in output:\n%s", tt.want, out.String())
				}
				sock := readRecordedSocket(t, dir)
				if sock == "" || len(sock) > maxSocketPath {
					t.Fatalf("invalid injected PERSONA_EXTENSION_SOCKET: %q", sock)
				}
				assertSocketCleanedUp(t, sock)
			})
		}
	})
}

func TestTestExtensionHTTPHealthFailures(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go here")
	}
	t.Setenv("PERSONA_LANG", "en")

	withShortHealthTimeout := func(t *testing.T) {
		t.Helper()
		origTimeout, origPoll := testHealthTimeout, testHealthPoll
		testHealthTimeout = 250 * time.Millisecond
		testHealthPoll = 20 * time.Millisecond
		t.Cleanup(func() {
			testHealthTimeout = origTimeout
			testHealthPoll = origPoll
		})
	}

	t.Run("not_listening", func(t *testing.T) {
		withShortHealthTimeout(t)
		dir := writeHTTPOnlyExtension(t, "http-silent", `
	time.Sleep(time.Minute)
`)
		var out, errs bytes.Buffer
		err := testExtension(context.Background(), dir, &out, &errs)
		if err == nil {
			t.Fatalf("expected error when HTTP extension never listens; stdout:\n%s", out.String())
		}
		if !strings.Contains(err.Error(), "HTTP /health") || !strings.Contains(err.Error(), "did not return 200") {
			t.Fatalf("unexpected error: %v", err)
		}
		assertSocketCleanedUp(t, readRecordedSocket(t, dir))
	})

	t.Run("non_200_status", func(t *testing.T) {
		withShortHealthTimeout(t)
		dir := writeHTTPOnlyExtension(t, "http-503", `
	ln, err := net.Listen("unix", sock)
	if err != nil {
		os.Exit(3)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	_ = http.Serve(ln, mux)
`)
		var out, errs bytes.Buffer
		err := testExtension(context.Background(), dir, &out, &errs)
		if err == nil {
			t.Fatalf("expected error when /health returns 503; stdout:\n%s", out.String())
		}
		if !strings.Contains(err.Error(), "HTTP /health") || !strings.Contains(err.Error(), "HTTP 503") {
			t.Fatalf("unexpected error: %v", err)
		}
		assertSocketCleanedUp(t, readRecordedSocket(t, dir))
	})

	t.Run("exits_early", func(t *testing.T) {
		dir := writeHTTPOnlyExtension(t, "http-exit", `
	os.Exit(2)
`)
		// A long probe timeout: only noticing the exit can end the probe with this error, so no wall-clock bound is needed.
		origTimeout := testHealthTimeout
		testHealthTimeout = time.Minute
		t.Cleanup(func() { testHealthTimeout = origTimeout })
		var out, errs bytes.Buffer
		err := testExtension(context.Background(), dir, &out, &errs)
		if err == nil {
			t.Fatalf("expected error when HTTP extension exits early; stdout:\n%s", out.String())
		}
		if !strings.Contains(err.Error(), "exit status 2") {
			t.Fatalf("unexpected error: %v", err)
		}
		assertSocketCleanedUp(t, readRecordedSocket(t, dir))
	})
}

func TestTestExtensionNonHTTPPreservesBehavior(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go here")
	}
	t.Setenv("PERSONA_LANG", "en")
	t.Setenv("PERSONA_EXTENSION_SOCKET", "")

	dir := filepath.Join(t.TempDir(), "demo-rpc")
	var out, errs bytes.Buffer
	if err := newExtension("demo-rpc", "go", "Demo RPC", dir, &out); err != nil {
		t.Fatal(err)
	}
	mainSrc := `package main

import (
	_ "embed"
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/nwverse/persona/sdk/go/ext"
)

//go:embed persona-extension.json
var manifest []byte

func main() {
	_ = os.WriteFile(filepath.Join(os.Getenv("PERSONA_EXTENSION_DIR"), "socket.txt"), []byte(os.Getenv("PERSONA_EXTENSION_SOCKET")), 0o644)
	ext.Main(program())
}

func program() ext.Program {
	var m struct{ ID, Name, Version string }
	_ = json.Unmarshal(manifest, &m)
	a := &app{name: m.Name, greeting: "Hello"}
	return ext.Program{
		ID: m.ID, Version: m.Version, Manifest: manifest,
		Init: a.init,
		UI:   map[string]ext.Page{"demo-rpc": {Render: a.home, Action: a.homeAction}, "demo-rpc-today": {Render: a.today}},
	}
}
`
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(mainSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := testExtension(context.Background(), dir, &out, &errs); err != nil {
		t.Fatalf("testExtension failed: %v\nstdout:\n%s\nstderr:\n%s", err, out.String(), errs.String())
	}
	if sock := readRecordedSocket(t, dir); sock != "" {
		t.Fatalf("non-HTTP extension received PERSONA_EXTENSION_SOCKET=%q, want empty", sock)
	}
	if strings.Contains(out.String(), "HTTP: GET /health") {
		t.Fatalf("non-HTTP extension should not probe /health:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "✓ Protocol: handshake") {
		t.Fatalf("missing protocol pass line:\n%s", out.String())
	}
}

func writeHTTPOnlyExtension(t *testing.T, id, body string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf(`{
  "manifest_version": 1,
  "id": %q,
  "name": %q,
  "version": "0.1.0",
  "engines": {"extension_protocol": 1},
  "runtime": {"command": "bin/%s", "rpc": "none", "http": true},
  "activation_events": ["on_startup"],
  "contributes": {"api": [{"id": %q, "prefix": %q}]}
}`, id, id, id, id, id)
	if err := os.WriteFile(filepath.Join(dir, "persona-extension.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module "+id+"\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mainSrc := fmt.Sprintf(`package main

import (
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

var (
	_ = net.Listen
	_ = http.Serve
	_ = time.Sleep
)

func main() {
	sock := os.Getenv("PERSONA_EXTENSION_SOCKET")
	_ = os.WriteFile(filepath.Join(os.Getenv("PERSONA_EXTENSION_DIR"), "socket.txt"), []byte(sock), 0o644)
%s
}
`, body)
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(mainSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func readRecordedSocket(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "socket.txt"))
	if err != nil {
		t.Fatalf("read recorded socket.txt: %v", err)
	}
	return strings.TrimSpace(string(b))
}

func assertSocketCleanedUp(t *testing.T, sock string) {
	t.Helper()
	if sock == "" {
		t.Fatal("recorded PERSONA_EXTENSION_SOCKET was empty")
	}
	if _, err := os.Stat(sock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket %q was not removed: %v", sock, err)
	}
	if _, err := os.Stat(filepath.Dir(sock)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket directory %q was not removed: %v", filepath.Dir(sock), err)
	}
}
