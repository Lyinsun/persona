package node

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nwverse/persona/server/internal/node/codexdesktop"
)

// Revert keeps the abandoned rows. A continuation's session_meta names the retained base and its exclusive
// rollout ordinal. Each physical segment has its own history-database key, the final UUID in its filename.
type codexHistorySegment struct {
	id  string
	end *int64
}

func codexContinuationPath(path string) bool { return codexdesktop.IsContinuationPath(path) }

// codexHistoryPreviewThread returns the current physical key only when the App and
// the retained history agree. A missing continuation can leave indexed stale rows.
func codexHistoryPreviewThread(src codexSource, t codexAppThread) string {
	if current, ok := codexPaginatedThreadOf(src); ok && current.RolloutPath != t.RolloutPath {
		return ""
	}
	if !codexContinuationPath(t.RolloutPath) {
		return src.thread
	}
	segments, err := codexHistorySegments(src.home, t)
	if err != nil || len(segments) < 2 {
		return ""
	}
	return segments[len(segments)-1].id
}

func codexHistorySegments(home string, t codexAppThread) ([]codexHistorySegment, error) {
	if !t.Paginated || t.RolloutPath == "" {
		return []codexHistorySegment{{id: t.ID}}, nil
	}
	p := t.RolloutPath
	var out []codexHistorySegment
	seen := map[string]bool{}
	var end *int64
	for {
		name, ok := codexdesktop.StripRolloutExtension(filepath.Base(p))
		if !ok || len(name) < 36 {
			return nil, fmt.Errorf("invalid Codex history segment")
		}
		id := name[len(name)-36:]
		if !validID(id) || seen[id] {
			return nil, fmt.Errorf("invalid Codex history lineage")
		}
		seen[id] = true
		out = append(out, codexHistorySegment{id: id, end: end})
		f, err := os.Open(p)
		if err != nil && os.IsNotExist(err) && strings.HasSuffix(p, ".jsonl") {
			f, err = os.Open(p + ".zst")
		}
		if err != nil {
			// App-only histories may have already discarded the rollout.
			if len(out) == 1 && os.IsNotExist(err) {
				return []codexHistorySegment{{id: t.ID}}, nil
			}
			return nil, err
		}
		reader, closeReader, rerr := codexRolloutReader(f)
		if rerr != nil {
			f.Close()
			return nil, rerr
		}
		line, err := bufio.NewReader(io.LimitReader(reader, codexHeaderLineMax)).ReadBytes('\n')
		closeReader()
		f.Close()
		if err != nil && len(line) == 0 {
			return nil, err
		}
		var header struct {
			Type    string `json:"type"`
			Payload struct {
				Base *struct {
					Thread string `json:"thread_id"`
					End    int64  `json:"end_ordinal_exclusive"`
				} `json:"history_base"`
			} `json:"payload"`
		}
		if err := json.Unmarshal(line, &header); err != nil || header.Type != "session_meta" {
			return nil, fmt.Errorf("invalid Codex segment header")
		}
		base := header.Payload.Base
		if base == nil {
			break
		}
		if !validID(base.Thread) || base.End < 0 {
			return nil, fmt.Errorf("invalid Codex history base")
		}
		paths, _ := filepath.Glob(filepath.Join(home, "sessions", "*", "*", "*", "rollout-*"+base.Thread+".jsonl*"))
		archived, _ := filepath.Glob(filepath.Join(home, "archived_sessions", "rollout-*"+base.Thread+".jsonl*"))
		paths = slices.DeleteFunc(append(paths, archived...), func(candidate string) bool { return rolloutID(candidate) == "" })
		paths = newestFirst(paths)
		if len(paths) == 0 {
			// A removed base rollout has no further lineage to follow. Its indexed rows still supply the prefix.
			out = append(out, codexHistorySegment{id: base.Thread, end: &base.End})
			break
		}
		p, end = paths[0], &base.End
	}
	slices.Reverse(out)
	return out, nil
}

func codexHistoryTurnsSQL(home string, t codexAppThread) (string, error) {
	if !t.Paginated {
		return fmt.Sprintf("WITH history AS (SELECT *, rollout_ordinal AS history_ordinal FROM thread_turns WHERE thread_id = '%s') ", t.ID), nil
	}
	segments, err := codexHistorySegments(home, t)
	if err != nil {
		return "", err
	}
	var parts []string
	for i, segment := range segments {
		where := fmt.Sprintf("thread_id = '%s'", segment.id)
		if segment.end != nil {
			where += fmt.Sprintf(" AND rollout_ordinal < %d", *segment.end)
		}
		parts = append(parts, fmt.Sprintf("SELECT *, %d AS segment FROM thread_turns WHERE %s", i, where))
	}
	return "WITH segments AS (" + strings.Join(parts, " UNION ALL ") +
		"), history AS (SELECT *, ROW_NUMBER() OVER (ORDER BY segment, rollout_ordinal) - 1 AS history_ordinal FROM segments) ", nil
}
