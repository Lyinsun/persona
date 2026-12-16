package vizguard_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/node/vizguard"
)

func TestReadClaudeAndAgyBrainContainment(t *testing.T) {
	tmp := t.TempDir()

	// Claude session scope: <projects>/<project>/<sid>/visualizations/
	claudeTranscript := filepath.Join(tmp, "projects", "demo", "sess-1.jsonl")
	claudeVizDir := filepath.Join(tmp, "projects", "demo", "sess-1", "visualizations")
	if err := os.MkdirAll(claudeVizDir, 0o755); err != nil {
		t.Fatal(err)
	}
	goodHTML := filepath.Join(claudeVizDir, "chart.html")
	goodSVG := filepath.Join(claudeVizDir, "diagram.svg")
	badExt := filepath.Join(claudeVizDir, "secret.txt")
	oversized := filepath.Join(claudeVizDir, "big.html")
	outside := filepath.Join(tmp, "outside.html")
	otherClaude := filepath.Join(tmp, "projects", "demo", "sess-2", "visualizations", "other.html")
	if err := os.MkdirAll(filepath.Dir(otherClaude), 0o755); err != nil {
		t.Fatal(err)
	}
	for p, body := range map[string]string{
		goodHTML:    "<div>ok</div>",
		goodSVG:     "<svg></svg>",
		badExt:      "nope",
		oversized:   strings.Repeat("x", vizguard.MaxBytes+1),
		outside:     "outside",
		otherClaude: "other",
	} {
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	escapeLink := filepath.Join(claudeVizDir, "escape.html")
	_ = os.Symlink(outside, escapeLink)

	if got, err := vizguard.ReadClaude(claudeTranscript, "sess-1", goodHTML); err != nil || got != "<div>ok</div>" {
		t.Fatalf("ReadClaude(html) = %q, %v", got, err)
	}
	if got, err := vizguard.ReadClaude(claudeTranscript, "sess-1", goodSVG); err != nil || got != "<svg></svg>" {
		t.Fatalf("ReadClaude(svg) = %q, %v", got, err)
	}
	for name, path := range map[string]string{
		"bad-ext":       badExt,
		"oversized":     oversized,
		"outside":       outside,
		"other-session": otherClaude,
		"symlink":       escapeLink,
	} {
		if _, err := vizguard.ReadClaude(claudeTranscript, "sess-1", path); err == nil {
			t.Errorf("ReadClaude(%s) unexpectedly succeeded", name)
		}
	}

	// Antigravity brain scope: <agyRoot>/brain/<conv>/
	agyRoot := filepath.Join(tmp, "agy")
	conv := "11111111-2222-4333-8444-555555555551"
	otherConv := "11111111-2222-4333-8444-555555555552"
	agyChart := filepath.Join(agyRoot, "brain", conv, "scratch", "perf.html")
	otherAgyChart := filepath.Join(agyRoot, "brain", otherConv, "perf.html")
	for _, p := range []string{agyChart, otherAgyChart} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("<h1>perf</h1>"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	agyEscape := filepath.Join(agyRoot, "brain", conv, "escape.html")
	_ = os.Symlink(otherAgyChart, agyEscape)

	if got, err := vizguard.ReadAgyBrain(agyRoot, conv, agyChart); err != nil || got != "<h1>perf</h1>" {
		t.Fatalf("ReadAgyBrain(valid) = %q, %v", got, err)
	}
	if _, err := vizguard.ReadAgyBrain(agyRoot, conv, otherAgyChart); err == nil {
		t.Error("ReadAgyBrain allowed cross-conversation file")
	}
	if _, err := vizguard.ReadAgyBrain(agyRoot, conv, agyEscape); err == nil {
		t.Error("ReadAgyBrain allowed symlink escape")
	}
}
