package agypromptnotice

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPlannerFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		name, status, errText, content string
		want                           Failure
	}{
		{"status error", "ERROR", "", "", Failure{kind: FailureError, text: "Error"}},
		{"cortex status error with content", "CORTEX_STEP_STATUS_ERROR", "", "generation failed", Failure{kind: FailureError, text: "generation failed"}},
		{"error field on done", "DONE", "response encountered a generation error", "", Failure{kind: FailureError, text: "response encountered a generation error"}},
		{"cancelled status", "CORTEX_STEP_STATUS_CANCELLED", "Cancelled request", "", Failure{kind: FailureCancelled}},
		{"interrupted text", "ERROR", "The stream was interrupted. Please continue the task you were working on.", "", Failure{kind: FailureInterrupted}},
		{"normal step", "DONE", "", "Finished.", Failure{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := PlannerFailure(tc.status, tc.errText, tc.content); got != tc.want {
				t.Fatalf("PlannerFailure() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestComparableTextAndDigest(t *testing.T) {
	if got := ComparableText("/plan  Check <attached_images>\n/tmp/a.png\n</attached_images>\n"); got != "Check" {
		t.Fatalf("ComparableText() = %q", got)
	}
	if PromptTextHash("Check") != "9d60841e0a7891df0fd55b24d5c883a5d92ae544808675c2ec84537c12589c49" {
		t.Fatalf("PromptTextHash changed: %s", PromptTextHash("Check"))
	}
}

func TestReadAndMatchPersistedNotice(t *testing.T) {
	dir := t.TempDir()
	ts := "2026-01-01T00:00:05Z"
	receipt := Receipt{
		input:     2,
		startedAt: float64(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()),
		textHash:  PromptTextHash("Check the result."),
		notice: Notice{
			text: "API Error: Verification Required", ts: ts,
			err: &Error{turnError: "Verification Required", turnErrorKind: "user"},
		},
	}
	raw := map[string]any{"version": 1, "notices": []any{map[string]any{
		"input": receipt.input, "startedAt": receipt.startedAt, "textHash": receipt.textHash,
		"notice": map[string]any{"text": receipt.notice.text, "ts": receipt.notice.ts,
			"error": map[string]any{"turn_error": "Verification Required", "turn_error_kind": "user"}},
	}}}
	data, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, FileName), data, 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if Stat(root) == nil {
		t.Fatal("Stat() missed the receipt file")
	}
	receipts := Read(root)
	if len(receipts) != 1 {
		t.Fatalf("Read() = %+v", receipts)
	}
	index := NewIndex(receipts)
	created := "2026-01-01T00:00:01Z"
	match := index.Match(2, created, "Check the result.")
	if match == nil || match.Text() != "API Error: Verification Required" || match.Err() == nil ||
		match.Err().TurnErrorKind() != "user" {
		t.Fatalf("Match() = %+v", match)
	}
	if index.Match(1, created, "Check the result.") != nil {
		t.Fatal("Match() ignored the input ordinal")
	}
	if index.Match(2, created, "Another prompt") != nil {
		t.Fatal("Match() ignored the prompt digest")
	}
	if index.Match(2, "2026-01-01T00:00:06Z", "Check the result.") != nil {
		t.Fatal("Match() ignored the notice timestamp")
	}

	// A symlinked receipt file is not a regular file and is never read.
	linkDir := t.TempDir()
	if err := os.Symlink(filepath.Join(dir, FileName), filepath.Join(linkDir, FileName)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	linkRoot, err := os.OpenRoot(linkDir)
	if err != nil {
		t.Fatal(err)
	}
	defer linkRoot.Close()
	if Stat(linkRoot) != nil || len(Read(linkRoot)) != 0 {
		t.Fatal("a symlinked receipt file was read")
	}

	// Too many entries or a damaged root object are refused rather than trusted.
	many := make([]any, maxReceipts+1)
	for i := range many {
		many[i] = raw["notices"].([]any)[0]
	}
	for _, value := range []any{
		map[string]any{"version": 2, "notices": []any{}},
		map[string]any{"version": 1, "notices": many},
	} {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, FileName), data, 0o600); err != nil {
			t.Fatal(err)
		}
		if got := Read(root); len(got) != 0 {
			t.Fatalf("Read() trusted %+v", got)
		}
	}
}
