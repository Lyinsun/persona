package db

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// The assistant's chat search index (#6282, migrations/manager/0511_assistant_search.sql,
// docs/design/proposals/assistant-search.md "The index"): one row per message the user wrote or the assistant replied
// in the assistant's conversations, and per conversation how far it is read.
//
// The index is updated incrementally (migrations/manager/*_assistant_search_incremental.sql): every row keeps a
// content checksum and a rolling prefix hash over its conversation's rows in (seq, item_id) order, so a history-token
// change can verify the indexed prefix against the source and rewrite only from the first diverged seq. A full rebuild
// writes a staged generation beside the live index and swaps atomically once caught up.

// SearchItemRow is one message of a conversation as the index keeps it: Body is the text the chat shows of it, Folded
// the same after NFKC and lower case (what a search matches).
type SearchItemRow struct {
	Seq    int
	ItemID string
	Role   string
	TS     time.Time
	Body   string
	Folded string
	// Checksum is the content fingerprint of the row (SearchRowChecksum); PrefixHash is the rolling hash of the
	// conversation's rows through this one in (seq, item_id) order (SearchPrefixHash).
	Checksum   string
	PrefixHash string
}

// SearchCursorRow is how far a conversation is indexed: its transcript's history token and the last seq read.
type SearchCursorRow struct {
	MachineID  string
	SessionID  string
	History    string
	AfterSeq   int
	IndexedAt  time.Time
	PrefixHash string
}

// SearchRebuildRow is a requested or in-progress online staged rebuild: its generation, the reset count it serves,
// and when it started. It lives in assistant_search_rebuild until SwapSearchStage removes it atomically.
type SearchRebuildRow struct {
	Generation  string
	TargetReset int64
	StartedAt   time.Time
}

// SearchHitRow is a message that holds every word searched for; Hits is how many of its conversation's do.
type SearchHitRow struct {
	MachineID string
	SessionID string
	Seq       int
	ItemID    string
	Role      string
	TS        time.Time
	Body      string
	Hits      int
}

// SearchRowChecksum is the content fingerprint stored with an indexed row. The SQL migration backfill uses the same
// formula: sha256 hex of seq, item_id, role, body and folded joined by ASCII unit separator 0x1f.
func SearchRowChecksum(seq int, itemID, role, body, folded string) string {
	h := sha256.New()
	h.Write([]byte(strconv.Itoa(seq)))
	h.Write([]byte{0x1f})
	h.Write([]byte(itemID))
	h.Write([]byte{0x1f})
	h.Write([]byte(role))
	h.Write([]byte{0x1f})
	h.Write([]byte(body))
	h.Write([]byte{0x1f})
	h.Write([]byte(folded))
	return hex.EncodeToString(h.Sum(nil))
}

// SearchPrefixHash extends a conversation's rolling row hash chain with one row checksum. The SQL migration backfill
// uses the same formula: sha256 hex of prev, 0x1f and checksum (prev is empty for the first row).
func SearchPrefixHash(prev, checksum string) string {
	h := sha256.New()
	h.Write([]byte(prev))
	h.Write([]byte{0x1f})
	h.Write([]byte(checksum))
	return hex.EncodeToString(h.Sum(nil))
}

func searchItemRowChecksum(r SearchItemRow) string {
	if r.Checksum != "" {
		return r.Checksum
	}
	return SearchRowChecksum(r.Seq, r.ItemID, r.Role, r.Body, r.Folded)
}

// SearchCursors returns every conversation's cursor.
func (d *DB) SearchCursors(ctx context.Context) ([]SearchCursorRow, error) {
	return d.searchCursors(ctx, "assistant_search_cursors")
}

// SearchStageCursors returns every conversation's staged-generation cursor.
func (d *DB) SearchStageCursors(ctx context.Context) ([]SearchCursorRow, error) {
	return d.searchCursors(ctx, "assistant_search_stage_cursors")
}

func (d *DB) searchCursors(ctx context.Context, table string) ([]SearchCursorRow, error) {
	rows, err := d.pool.Query(ctx, `SELECT machine_id, session_id, history, after_seq, indexed_at, prefix_hash FROM `+table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SearchCursorRow
	for rows.Next() {
		var r SearchCursorRow
		if err := rows.Scan(&r.MachineID, &r.SessionID, &r.History, &r.AfterSeq, &r.IndexedAt, &r.PrefixHash); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PutSearchItems stores a page of a conversation's messages and moves its cursor to afterSeq, in one transaction.
// reset drops the conversation's rows first: its transcript was rewritten, so the page starts it over. New code uses
// PutSearchPage and PruneSearchTail instead, which preserve the verified common prefix.
func (d *DB) PutSearchItems(ctx context.Context, machine, session, history string, afterSeq int, items []SearchItemRow, reset bool) error {
	return pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		if err := conversationAvailableTx(ctx, tx, machine, session); err != nil {
			return err
		}
		var batch pgx.Batch
		if reset {
			batch.Queue(`DELETE FROM assistant_search_items WHERE machine_id = $1 AND session_id = $2`, machine, session)
		}
		checksums := make([]string, len(items))
		for i, r := range items {
			checksums[i] = searchItemRowChecksum(r)
			queueSearchItem(&batch, "assistant_search_items", machine, session, r, checksums[i])
		}
		batch.Queue(`INSERT INTO assistant_search_cursors (machine_id, session_id, history, after_seq, indexed_at, prefix_hash)
			VALUES ($1, $2, $3, $4, now(), $5)
			ON CONFLICT (machine_id, session_id)
			DO UPDATE SET history = EXCLUDED.history, after_seq = EXCLUDED.after_seq, indexed_at = EXCLUDED.indexed_at,
				prefix_hash = EXCLUDED.prefix_hash`,
			machine, session, history, afterSeq, lastPrefix(items))
		return tx.SendBatch(ctx, &batch).Close()
	})
}

func lastPrefix(items []SearchItemRow) string {
	if len(items) == 0 {
		return ""
	}
	return items[len(items)-1].PrefixHash
}

func queueSearchItem(b *pgx.Batch, table, machine, session string, r SearchItemRow, checksum string) {
	var ts *time.Time
	if !r.TS.IsZero() {
		ts = &r.TS
	}
	b.Queue(`INSERT INTO `+table+` (machine_id, session_id, seq, item_id, role, ts, body, folded, checksum, prefix_hash)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (machine_id, session_id, seq, item_id)
		DO UPDATE SET role = EXCLUDED.role, ts = EXCLUDED.ts, body = EXCLUDED.body, folded = EXCLUDED.folded,
			checksum = EXCLUDED.checksum, prefix_hash = EXCLUDED.prefix_hash`,
		machine, session, r.Seq, r.ItemID, r.Role, ts, r.Body, r.Folded, checksum, r.PrefixHash)
}

// PutSearchPage stores a page of a conversation's messages in the live generation and moves its cursor to afterSeq
// together with the rolling prefix hash of every indexed row of the conversation.
func (d *DB) PutSearchPage(ctx context.Context, machine, session, history string, afterSeq int, prefixHash string, items []SearchItemRow) error {
	return d.putSearchPage(ctx, "assistant_search_items", "assistant_search_cursors", machine, session, history, afterSeq, prefixHash, items)
}

// PutSearchStagePage is PutSearchPage into the staged rebuild generation.
func (d *DB) PutSearchStagePage(ctx context.Context, machine, session, history string, afterSeq int, prefixHash string, items []SearchItemRow) error {
	return d.putSearchPage(ctx, "assistant_search_stage_items", "assistant_search_stage_cursors", machine, session, history, afterSeq, prefixHash, items)
}

func (d *DB) putSearchPage(ctx context.Context, itemsTable, cursorTable, machine, session, history string, afterSeq int, prefixHash string, items []SearchItemRow) error {
	return pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		if err := conversationAvailableTx(ctx, tx, machine, session); err != nil {
			return err
		}
		b := &pgx.Batch{}
		for _, r := range items {
			queueSearchItem(b, itemsTable, machine, session, r, searchItemRowChecksum(r))
		}
		b.Queue(`INSERT INTO `+cursorTable+` (machine_id, session_id, history, after_seq, indexed_at, prefix_hash)
			VALUES ($1, $2, $3, $4, now(), $5)
			ON CONFLICT (machine_id, session_id)
			DO UPDATE SET history = EXCLUDED.history, after_seq = EXCLUDED.after_seq, indexed_at = EXCLUDED.indexed_at,
				prefix_hash = EXCLUDED.prefix_hash`,
			machine, session, history, afterSeq, prefixHash)
		return tx.SendBatch(ctx, b).Close()
	})
}

// PruneSearchTail atomically removes every row of a conversation at or after divergeSeq from the live generation and
// moves its cursor to divergeSeq-1 under the new history token, keeping the verified common prefix before it.
func (d *DB) PruneSearchTail(ctx context.Context, machine, session, history string, divergeSeq int, prefixHash string) error {
	return d.pruneSearchTail(ctx, "assistant_search_items", "assistant_search_cursors", machine, session, history, divergeSeq, prefixHash)
}

// PruneSearchStageTail is PruneSearchTail on the staged rebuild generation.
func (d *DB) PruneSearchStageTail(ctx context.Context, machine, session, history string, divergeSeq int, prefixHash string) error {
	return d.pruneSearchTail(ctx, "assistant_search_stage_items", "assistant_search_stage_cursors", machine, session, history, divergeSeq, prefixHash)
}

func (d *DB) pruneSearchTail(ctx context.Context, itemsTable, cursorTable, machine, session, history string, divergeSeq int, prefixHash string) error {
	if divergeSeq < 0 {
		divergeSeq = 0
	}
	after := max(divergeSeq-1, 0)
	return pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		if err := conversationAvailableTx(ctx, tx, machine, session); err != nil {
			return err
		}
		b := &pgx.Batch{}
		b.Queue(`DELETE FROM `+itemsTable+` WHERE machine_id = $1 AND session_id = $2 AND seq >= $3`, machine, session, divergeSeq)
		b.Queue(`INSERT INTO `+cursorTable+` (machine_id, session_id, history, after_seq, indexed_at, prefix_hash)
			VALUES ($1, $2, $3, $4, now(), $5)
			ON CONFLICT (machine_id, session_id)
			DO UPDATE SET history = EXCLUDED.history, after_seq = EXCLUDED.after_seq, indexed_at = EXCLUDED.indexed_at,
				prefix_hash = EXCLUDED.prefix_hash`,
			machine, session, history, after, prefixHash)
		return tx.SendBatch(ctx, b).Close()
	})
}

// UpdateSearchHistory updates a live conversation's history token and prefix hash without touching its indexed rows.
func (d *DB) UpdateSearchHistory(ctx context.Context, machine, session, history string, prefixHash string) error {
	return d.updateSearchHistory(ctx, "assistant_search_cursors", machine, session, history, prefixHash)
}

// UpdateSearchStageHistory updates a staged conversation's history token and prefix hash.
func (d *DB) UpdateSearchStageHistory(ctx context.Context, machine, session, history string, prefixHash string) error {
	return d.updateSearchHistory(ctx, "assistant_search_stage_cursors", machine, session, history, prefixHash)
}

func (d *DB) updateSearchHistory(ctx context.Context, table, machine, session, history string, prefixHash string) error {
	return pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		if err := conversationAvailableTx(ctx, tx, machine, session); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO `+table+` (machine_id, session_id, history, after_seq, indexed_at, prefix_hash)
			VALUES ($1, $2, $3, 0, now(), $4)
			ON CONFLICT (machine_id, session_id)
			DO UPDATE SET history = EXCLUDED.history, prefix_hash = EXCLUDED.prefix_hash, indexed_at = now()`,
			machine, session, history, prefixHash)
		return err
	})
}

// SearchIndexRowsAfter returns the live generation's rows for a conversation after the (seq, item_id) key, in
// (seq, item_id) order, at most limit. Pass afterSeq -1 and an empty item id to start at the beginning.
func (d *DB) SearchIndexRowsAfter(ctx context.Context, machine, session string, afterSeq int, afterItemID string, limit int) ([]SearchItemRow, error) {
	return d.searchIndexRowsAfter(ctx, "assistant_search_items", machine, session, afterSeq, afterItemID, limit)
}

// SearchStageIndexRowsAfter is SearchIndexRowsAfter on the staged rebuild generation.
func (d *DB) SearchStageIndexRowsAfter(ctx context.Context, machine, session string, afterSeq int, afterItemID string, limit int) ([]SearchItemRow, error) {
	return d.searchIndexRowsAfter(ctx, "assistant_search_stage_items", machine, session, afterSeq, afterItemID, limit)
}

func (d *DB) searchIndexRowsAfter(ctx context.Context, table, machine, session string, afterSeq int, afterItemID string, limit int) ([]SearchItemRow, error) {
	if limit <= 0 {
		limit = 500
	}
	rows, err := d.pool.Query(ctx, `SELECT seq, item_id, role, ts, body, folded, checksum, prefix_hash
		FROM `+table+`
		WHERE machine_id = $1 AND session_id = $2
		  AND (seq > $3 OR (seq = $3 AND item_id > $4))
		ORDER BY seq, item_id
		LIMIT $5`, machine, session, afterSeq, afterItemID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SearchItemRow
	for rows.Next() {
		var r SearchItemRow
		var ts *time.Time
		if err := rows.Scan(&r.Seq, &r.ItemID, &r.Role, &ts, &r.Body, &r.Folded, &r.Checksum, &r.PrefixHash); err != nil {
			return nil, err
		}
		if ts != nil {
			r.TS = *ts
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SearchRebuildState returns the requested or in-progress staged rebuild, false when there is none.
func (d *DB) SearchRebuildState(ctx context.Context) (SearchRebuildRow, bool, error) {
	var r SearchRebuildRow
	err := d.pool.QueryRow(ctx, `SELECT generation, target_reset, started_at FROM assistant_search_rebuild WHERE id = true`).
		Scan(&r.Generation, &r.TargetReset, &r.StartedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return SearchRebuildRow{}, false, nil
	}
	if err != nil {
		return SearchRebuildRow{}, false, err
	}
	return r, true, nil
}

// BeginSearchRebuild starts a fresh staged generation for targetReset: it clears any staged rows and cursors and
// records the generation, leaving the live generation untouched so searches keep answering while the stage builds.
func (d *DB) BeginSearchRebuild(ctx context.Context, generation string, targetReset int64) error {
	return pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		b := &pgx.Batch{}
		b.Queue(`DELETE FROM assistant_search_stage_items`)
		b.Queue(`DELETE FROM assistant_search_stage_cursors`)
		b.Queue(`INSERT INTO assistant_search_rebuild (id, generation, target_reset, started_at, completed_at)
			VALUES (true, $1, $2, now(), NULL)
			ON CONFLICT (id) DO UPDATE SET generation = EXCLUDED.generation, target_reset = EXCLUDED.target_reset,
				started_at = now(), completed_at = NULL`, generation, targetReset)
		return tx.SendBatch(ctx, b).Close()
	})
}

// SwapSearchStage atomically replaces the live generation with the staged one and removes the rebuild record. Each
// staged conversation is checked against the deletion ledger under the shared settings row lock, so a conversation
// deleted while the stage was built is never brought back by the swap.
func (d *DB) SwapSearchStage(ctx context.Context) error {
	return pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT machine_id, session_id FROM assistant_search_stage_cursors
			UNION SELECT DISTINCT machine_id, session_id FROM assistant_search_stage_items
			ORDER BY machine_id, session_id`)
		if err != nil {
			return err
		}
		type convKey struct{ machine, session string }
		var staged []convKey
		for rows.Next() {
			var k convKey
			if err := rows.Scan(&k.machine, &k.session); err != nil {
				rows.Close()
				return err
			}
			staged = append(staged, k)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		var drop []convKey
		for _, k := range staged {
			err := conversationAvailableTx(ctx, tx, k.machine, k.session)
			if err == nil {
				continue
			}
			if errors.Is(err, ErrConversationDeleted) {
				drop = append(drop, k)
				continue
			}
			return err
		}
		for _, k := range drop {
			if _, err := tx.Exec(ctx, `DELETE FROM assistant_search_stage_items WHERE machine_id = $1 AND session_id = $2`, k.machine, k.session); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM assistant_search_stage_cursors WHERE machine_id = $1 AND session_id = $2`, k.machine, k.session); err != nil {
				return err
			}
		}
		steps := []string{
			`DELETE FROM assistant_search_items`,
			`INSERT INTO assistant_search_items (machine_id, session_id, seq, item_id, role, ts, body, folded, checksum, prefix_hash)
				SELECT machine_id, session_id, seq, item_id, role, ts, body, folded, checksum, prefix_hash
				FROM assistant_search_stage_items`,
			`DELETE FROM assistant_search_cursors`,
			`INSERT INTO assistant_search_cursors (machine_id, session_id, history, after_seq, indexed_at, prefix_hash)
				SELECT machine_id, session_id, history, after_seq, indexed_at, prefix_hash
				FROM assistant_search_stage_cursors`,
			`DELETE FROM assistant_search_stage_items`,
			`DELETE FROM assistant_search_stage_cursors`,
			`DELETE FROM assistant_search_rebuild`,
		}
		for _, q := range steps {
			if _, err := tx.Exec(ctx, q); err != nil {
				return err
			}
		}
		return nil
	})
}

// DropSearchConversation removes a conversation from the index: its rows and its cursor in both the live and the
// staged generation, so a deletion takes effect immediately during an online rebuild too.
func (d *DB) DropSearchConversation(ctx context.Context, machine, session string) error {
	return pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		return dropSearchConversationTx(ctx, tx, machine, session)
	})
}

func dropSearchConversationTx(ctx context.Context, tx pgx.Tx, machine, session string) error {
	b := &pgx.Batch{}
	b.Queue(`DELETE FROM assistant_search_items WHERE machine_id = $1 AND session_id = $2`, machine, session)
	b.Queue(`DELETE FROM assistant_search_cursors WHERE machine_id = $1 AND session_id = $2`, machine, session)
	b.Queue(`DELETE FROM assistant_search_stage_items WHERE machine_id = $1 AND session_id = $2`, machine, session)
	b.Queue(`DELETE FROM assistant_search_stage_cursors WHERE machine_id = $1 AND session_id = $2`, machine, session)
	return tx.SendBatch(ctx, b).Close()
}

// PurgeSearch empties the index: every live and staged row and cursor, and any pending rebuild record.
func (d *DB) PurgeSearch(ctx context.Context) error {
	return pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		b := &pgx.Batch{}
		b.Queue(`DELETE FROM assistant_search_items`)
		b.Queue(`DELETE FROM assistant_search_cursors`)
		b.Queue(`DELETE FROM assistant_search_stage_items`)
		b.Queue(`DELETE FROM assistant_search_stage_cursors`)
		b.Queue(`DELETE FROM assistant_search_rebuild`)
		return tx.SendBatch(ctx, b).Close()
	})
}

// searchResetKey is the manager setting that counts the index's resets (ResetSearch).
const searchResetKey = "assistant_search.reset"

// ResetSearch requests an online full rebuild of the chat search index (`assistant search-reindex`, #6340): it counts
// one more reset and records a staged generation for it without touching the live index, which keeps answering searches
// until the rebuilt generation catches up and SwapSearchStage makes it active in one transaction.
func (d *DB) ResetSearch(ctx context.Context) error {
	return pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		var n int64
		err := tx.QueryRow(ctx, `INSERT INTO settings (key, value, updated_at) VALUES ($1, '1', now())
			ON CONFLICT (key) DO UPDATE SET value = to_jsonb(COALESCE((settings.value #>> '{}')::bigint, 0) + 1), updated_at = now()
			RETURNING (value #>> '{}')::bigint`, searchResetKey).Scan(&n)
		if err != nil {
			return err
		}
		b := &pgx.Batch{}
		b.Queue(`DELETE FROM assistant_search_stage_items`)
		b.Queue(`DELETE FROM assistant_search_stage_cursors`)
		b.Queue(`INSERT INTO assistant_search_rebuild (id, generation, target_reset, started_at, completed_at)
			VALUES (true, $1, $2, now(), NULL)
			ON CONFLICT (id) DO UPDATE SET generation = EXCLUDED.generation, target_reset = EXCLUDED.target_reset,
				started_at = now(), completed_at = NULL`, fmt.Sprintf("reset-%d", n), n)
		return tx.SendBatch(ctx, b).Close()
	})
}

// SearchReset is how many times the index was reset (ResetSearch): 0 before the first.
func (d *DB) SearchReset(ctx context.Context) (int64, error) {
	var n int64
	_, err := d.Setting(ctx, searchResetKey, &n)
	return n, err
}

// SearchAssistantItems returns the messages of the given conversations (machines[i]/sessions[i]) whose folded text
// holds every one of words (already folded), at most perConversation of each conversation (its newest), newest
// first. A substring scan of the text (no trigram index: docs/design/proposals/assistant-search.md "The index").
func (d *DB) SearchAssistantItems(ctx context.Context, machines, sessions, words []string, perConversation int) ([]SearchHitRow, error) {
	if len(machines) == 0 || len(machines) != len(sessions) || len(words) == 0 {
		return nil, nil
	}
	args := []any{machines, sessions, perConversation}
	match := ""
	for _, w := range words {
		args = append(args, w)
		match += fmt.Sprintf(" AND strpos(folded, $%d) > 0", len(args))
	}
	rows, err := d.pool.Query(ctx, `SELECT machine_id, session_id, seq, item_id, role, ts, body, hits FROM (
			SELECT machine_id, session_id, seq, item_id, role, ts, body,
				row_number() OVER (PARTITION BY machine_id, session_id ORDER BY seq DESC, item_id DESC) AS n,
				count(*) OVER (PARTITION BY machine_id, session_id) AS hits
			FROM assistant_search_items
			WHERE (machine_id, session_id) IN (SELECT * FROM unnest($1::text[], $2::text[]))`+match+`
		) m WHERE n <= $3 ORDER BY ts DESC NULLS LAST, seq DESC, item_id DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SearchHitRow
	for rows.Next() {
		var r SearchHitRow
		var ts *time.Time
		if err := rows.Scan(&r.MachineID, &r.SessionID, &r.Seq, &r.ItemID, &r.Role, &ts, &r.Body, &r.Hits); err != nil {
			return nil, err
		}
		if ts != nil {
			r.TS = *ts
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SearchUserItemsBetween returns what the user wrote in the indexed conversations at a time in [from, to), oldest
// first, at most limit (the weekly review's day digests, internal/modules/weekly-review). A message the index has no
// time for is left out.
func (d *DB) SearchUserItemsBetween(ctx context.Context, from, to time.Time, limit int) ([]SearchHitRow, error) {
	rows, err := d.pool.Query(ctx, `SELECT machine_id, session_id, seq, item_id, role, ts, body FROM assistant_search_items
		WHERE role = 'user' AND ts >= $1 AND ts < $2 ORDER BY ts, seq, item_id LIMIT $3`, from, to, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SearchHitRow
	for rows.Next() {
		var r SearchHitRow
		var ts *time.Time
		if err := rows.Scan(&r.MachineID, &r.SessionID, &r.Seq, &r.ItemID, &r.Role, &ts, &r.Body); err != nil {
			return nil, err
		}
		if ts != nil {
			r.TS = *ts
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
