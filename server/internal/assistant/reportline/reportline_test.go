package reportline

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/ai"
	"github.com/nwverse/persona/server/internal/assistant/callwindow/callwindowtest"
	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
)

// countingModel is the line's model in these tests: it counts its calls and answers each with the report it was given.
type countingModel struct {
	mu      sync.Mutex
	reports []string
}

func (m *countingModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	report := ""
	if len(in.Messages) > 0 {
		report = in.Messages[0].Content
	}
	m.mu.Lock()
	m.reports = append(m.reports, report)
	m.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{"content": []any{map[string]any{"type": "text", "text": "「Line.」"}}})
}

func (m *countingModel) calls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.reports)
}

// paced is Lines on a fake clock, with what each task's reports got: the report each line was written for, by task.
type paced struct {
	lines Lines
	clk   *callwindowtest.Clock
	store *platformtest.MemStore
	wrote map[string][]string
}

func newPaced(t *testing.T) *paced {
	p := &paced{clk: callwindowtest.New(time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)), store: &platformtest.MemStore{},
		wrote: map[string][]string{}}
	p.lines.SetClock(p.clk)
	t.Cleanup(p.lines.Stop)
	return p
}

// report is a report of task: its line is written (here: noted) when Lines lets it.
func (p *paced) report(t *testing.T, task, text string) {
	p.lines.Report(t.Context(), p.store, task, func() { p.wrote[task] = append(p.wrote[task], text) })
}

func (p *paced) set(t *testing.T, doc string) {
	t.Helper()
	if err := p.store.PutSetting(t.Context(), Key, json.RawMessage(doc)); err != nil {
		t.Fatal(err)
	}
}

// By default a task's first report gets its line at once; the reports in the next 60 seconds get one line, the
// newest's, when the window ends; another task's window is its own.
func TestLinesPacePerTask(t *testing.T) {
	p := newPaced(t)
	p.report(t, "task-a", "a1")
	p.report(t, "task-b", "b1")
	p.clk.Advance(10 * time.Second)
	p.report(t, "task-a", "a2")
	p.clk.Advance(10 * time.Second)
	p.report(t, "task-a", "a3")
	if got := strings.Join(p.wrote["task-a"], ","); got != "a1" || len(p.wrote["task-b"]) != 1 {
		t.Fatalf("inside the window: a %q, b %q", got, p.wrote["task-b"])
	}
	p.clk.Advance(40 * time.Second)
	if got := strings.Join(p.wrote["task-a"], ","); got != "a1,a3" {
		t.Fatalf("the window's end wrote %q, want a1 then the newest, a3", got)
	}
	p.clk.Advance(time.Hour)
	p.report(t, "task-a", "a4")
	if got := strings.Join(p.wrote["task-a"], ","); got != "a1,a3,a4" {
		t.Fatalf("a report after a quiet window: %q", got)
	}
}

// debounce_seconds 0 writes every report's line at once; enabled false writes none, and turning it back on writes again.
func TestLinesSwitchAndZeroWindow(t *testing.T) {
	p := newPaced(t)
	p.set(t, `{"debounce_seconds":0}`)
	for _, r := range []string{"r1", "r2", "r3"} {
		p.report(t, "task", r)
	}
	if got := strings.Join(p.wrote["task"], ","); got != "r1,r2,r3" {
		t.Fatalf("with no window: %q", got)
	}
	p.set(t, `{"enabled":false}`)
	p.report(t, "task", "r4")
	p.clk.Advance(time.Hour)
	if len(p.wrote["task"]) != 3 {
		t.Fatalf("report lines off still wrote: %q", p.wrote["task"])
	}
	p.set(t, `{"enabled":true}`)
	p.report(t, "task", "r5")
	if got := p.wrote["task"]; got[len(got)-1] != "r5" {
		t.Fatalf("turned back on: %q", got)
	}
}

// Paraphrase calls the model once for a report and cleans its answer; a report Lines holds back asks it nothing.
func TestParaphraseCallsTheModelOncePerLine(t *testing.T) {
	model := &countingModel{}
	srv := httptest.NewServer(model)
	t.Cleanup(srv.Close)
	m := ai.New(ai.Config{BaseURL: srv.URL, APIKey: "fixture-key", Model: "qa-triage"})
	p := newPaced(t)
	var lines []string
	write := func(text string) func() {
		return func() { lines = append(lines, Paraphrase(t.Context(), m, "en", "Migrate", "progress", text, t.Logf)) }
	}
	for _, text := range []string{"copied 10 tables", "copied 20 tables", "copied 30 tables"} {
		p.lines.Report(t.Context(), p.store, "task", write(text))
	}
	if model.calls() != 1 || len(lines) != 1 || lines[0] != "Line" {
		t.Fatalf("three reports in a window: %d calls, lines %q", model.calls(), lines)
	}
	p.clk.Advance(time.Minute)
	if model.calls() != 2 || !strings.Contains(model.reports[1], "copied 30 tables") {
		t.Fatalf("the window's end: %d calls, asked %q", model.calls(), model.reports)
	}
	if Max("en") != 60 || Max("zh-Hans") != 30 || Max("ja") != 30 {
		t.Fatal("line lengths by language changed")
	}
}

func TestClean(t *testing.T) {
	for in, want := range map[string]string{
		"迁移完成，在补测试。":                 "迁移完成，在补测试",
		"\n  \"Tables copied.\"  \n": "Tables copied",
		"**Waiting on CI**":          "Waiting on CI",
		"「」":                         "",
		strings.Repeat("长", 70):      strings.Repeat("长", 60) + "…",
	} {
		if got := Clean(in, 30); got != want {
			t.Errorf("Clean(%q) = %q, want %q", in, got, want)
		}
	}
}

// The setting: its defaults, a sparse change merged over them, the range checks, and an unchanged value.
func TestSetting(t *testing.T) {
	p := newPaced(t)
	ctx := t.Context()
	if doc, err := Document(ctx, p.store); err != nil || doc != `{"enabled":true,"debounce_seconds":60}` {
		t.Fatalf("defaults: %s %v", doc, err)
	}
	if doc, _ := Document(ctx, nil); doc != `{"enabled":true,"debounce_seconds":60}` {
		t.Fatalf("defaults with no database: %s", doc)
	}
	summary, card, apply, err := Set(ctx, p.store, json.RawMessage(`{"enabled":false}`))
	if err != nil || summary != "" || card == nil || apply == nil {
		t.Fatalf("a change: %q %v", summary, err)
	}
	if _, err := apply(ctx); err != nil {
		t.Fatal(err)
	}
	if doc, _ := Document(ctx, p.store); doc != `{"enabled":false,"debounce_seconds":60}` {
		t.Fatalf("after the change: %s", doc)
	}
	if summary, card, _, err := Set(ctx, p.store, json.RawMessage(`{"enabled":false}`)); err != nil || card != nil || !strings.Contains(summary, "unchanged") {
		t.Fatalf("an unchanged value: %q %v", summary, err)
	}
	for _, bad := range []string{`{"debounce_seconds":-1}`, `{"debounce_seconds":3601}`, `{"other":true}`, `"on"`} {
		if _, _, _, err := Set(ctx, p.store, json.RawMessage(bad)); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
}
