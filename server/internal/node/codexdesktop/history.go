package codexdesktop

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/nodeclient"
)

// HistoryReply tracks the last preview published for a watched Codex desktop chat.
type HistoryReply struct {
	stamp string
	text  string
}

// Poll reads a changed history revision. The WAL can change without the App's thread metadata moving.
// An empty first read clears text the hub may still hold from an earlier watch.
func (p *HistoryReply) Poll(ctx context.Context, db, thread string, read func(context.Context, string, string, any) error) (string, bool) {
	if db == "" {
		return "", false
	}
	stamp := db + ";" + thread + ";" + FileStamp(db) + FileStamp(db+"-wal")
	if stamp == p.stamp {
		return "", false
	}
	text, err := readCodexHistoryReply(ctx, db, thread, read)
	if err != nil {
		return "", false
	}
	changed := text != p.text || p.stamp == ""
	*p = HistoryReply{stamp: stamp, text: text}
	return text, changed
}

// readCodexHistoryReply reads at most one text block. Completed turns use the ordinary transcript
// projection. The newest turn must still be running, so an older interrupted turn cannot reappear.
func readCodexHistoryReply(ctx context.Context, db, thread string, read func(context.Context, string, string, any) error) (string, error) {
	if !nodeclient.ValidSessionID(thread) {
		return "", fmt.Errorf("invalid Codex history thread")
	}
	query := fmt.Sprintf(`
		WITH latest AS (
			SELECT turn_id, status FROM thread_turns WHERE thread_id = '%[1]s'
			ORDER BY rollout_ordinal DESC LIMIT 1
		)
		SELECT substr(json_extract(i.item_json, '$.text'), 1, 32768) AS text
		FROM latest t JOIN thread_items i ON i.thread_id = '%[1]s' AND i.turn_id = t.turn_id
		WHERE t.status = 'inProgress' AND i.item_type = 'agentMessage'
			AND COALESCE(json_extract(i.item_json, '$.delivery'), '') <> 'async'
			AND trim(COALESCE(json_extract(i.item_json, '$.text'), '')) <> ''
		ORDER BY i.rollout_ordinal DESC LIMIT 1`, thread)
	var rows []struct {
		Text string `json:"text"`
	}
	if err := read(ctx, db, query, &rows); err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "", nil
	}
	return rows[0].Text, nil
}

// ReadArchivedIDs reads thread ids marked archived in state_*.sqlite.
// Returns nil when the database, sqlite3, or archived column is unavailable.
func ReadArchivedIDs(ctx context.Context, db string, read func(context.Context, string, string, any) error) map[string]bool {
	var rows []struct {
		ID string `json:"id"`
	}
	if err := read(ctx, db, `SELECT id FROM threads WHERE archived != 0`, &rows); err != nil || len(rows) == 0 {
		return nil
	}
	out := make(map[string]bool, len(rows))
	for _, r := range rows {
		if r.ID != "" {
			out[r.ID] = true
		}
	}
	return out
}

// FileStamp identifies a database file revision by its timestamp and size.
func FileStamp(path string) string {
	st, err := os.Stat(path)
	if err != nil {
		return "-;"
	}
	return fmt.Sprintf("%d.%d;", st.ModTime().UnixNano(), st.Size())
}

// LatestDatabase finds the database with the largest numeric suffix.
func LatestDatabase(home, prefix string, glob func(string) ([]string, error)) string {
	paths, _ := glob(filepath.Join(home, prefix+"*.sqlite"))
	best, bestN := "", -1
	for _, p := range paths {
		n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(filepath.Base(p), prefix), ".sqlite"))
		if err == nil && n > bestN {
			best, bestN = p, n
		}
	}
	return best
}

// PruneHistory removes the files of home's chats the App no longer lists, and temporary files a stopped write left
// behind.
func PruneHistory(dir, tag string, keep func(string) bool) {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".write-") {
			if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > time.Hour {
				os.Remove(filepath.Join(dir, name))
			}
			continue
		}
		if !strings.HasPrefix(name, tag+"-") {
			continue
		}
		thread := strings.TrimPrefix(name, tag+"-")
		for _, ext := range []string{".lock", ".mark", ".jsonl"} {
			thread = strings.TrimSuffix(thread, ext)
		}
		if !keep(thread) {
			os.Remove(filepath.Join(dir, name))
		}
	}
}
