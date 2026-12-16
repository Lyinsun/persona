package searchindex

import (
	"context"
	"fmt"

	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

// Online rebuild with a staged generation (Discord online-rebuild discipline): a true full rebuild (search-reindex, an
// incompatible reset) writes into assistant_search_stage_* while the live tables keep serving searches. Once every
// listed conversation has caught up in the stage, SwapSearchStage replaces the live generation in one transaction.
// Deletions remove a conversation from both generations immediately; the search response still filters by the live
// conversation list and deletion ledger, and staged pages pass through spaceborrow.Without, so deletion, permission
// and space-borrow boundaries hold throughout the rebuild.

func rebuildGeneration(reset int64) string {
	return fmt.Sprintf("reset-%d", reset)
}

// searchLoadIncremental loads the working generation's cursors: the stage's when an online rebuild is pending or in
// progress (resuming from its persisted stage cursors), else the live generation's. The live index is never emptied
// for a rebuild.
func (c *Component) searchLoadIncremental(ctx context.Context, st searchStore, ist indexStore, reset int64, loaded bool) bool {
	rb, hasRebuild, err := ist.SearchRebuildState(ctx)
	if err != nil {
		c.host.Logf("assistant: search index: read rebuild state: %v", err)
		return false
	}
	expected := rebuildGeneration(reset)
	staging := false
	freshStart := false
	switch {
	case hasRebuild:
		if rb.TargetReset != reset || rb.Generation != expected {
			wctx, cancel := backgroundWriteCtx(ctx)
			err = ist.BeginSearchRebuild(wctx, expected, reset)
			cancel()
			if err != nil {
				c.host.Logf("assistant: search index: start staged rebuild: %v", err)
				return false
			}
			rb = db.SearchRebuildRow{Generation: expected, TargetReset: reset}
			freshStart = true
		} else if loaded {
			freshStart = true // a new reset under a running manager
		}
		staging = true
	case loaded:
		// A reset happened without a persisted rebuild row (an older command or raw migration): start the staged
		// rebuild now so the live generation keeps serving searches.
		wctx, cancel := backgroundWriteCtx(ctx)
		err = ist.BeginSearchRebuild(wctx, expected, reset)
		cancel()
		if err != nil {
			c.host.Logf("assistant: search index: start staged rebuild: %v", err)
			return false
		}
		rb = db.SearchRebuildRow{Generation: expected, TargetReset: reset}
		staging = true
		freshStart = true
	}

	var rows []db.SearchCursorRow
	if staging {
		rows, err = ist.SearchStageCursors(ctx)
	} else {
		rows, err = st.SearchCursors(ctx)
	}
	if err != nil {
		c.host.Logf("assistant: search index: read cursors: %v", err)
		return false
	}
	for _, r := range rows {
		deleted, err := c.host.ConversationDeleted(ctx, r.MachineID, r.SessionID)
		if err != nil {
			return false
		}
		if deleted {
			if err := c.dropSearchIndex(ctx, st, r.MachineID, r.SessionID); err != nil {
				return false
			}
		}
	}
	c.host.DeletionFence().Lock()
	defer c.host.DeletionFence().Unlock()
	c.search.mu.Lock()
	defer c.search.mu.Unlock()
	c.search.cursors, c.search.readRev, c.search.readAt, c.search.retry, c.search.refusal, c.search.gone = nil, nil, nil, nil, nil, nil
	c.search.prefix, c.search.verify = map[searchKey]string{}, map[searchKey]*verifyState{}
	c.search.init()
	for _, r := range rows {
		if c.host.ConversationAvailable(ctx, r.MachineID, r.SessionID) != nil {
			continue
		}
		k := searchKey{r.MachineID, r.SessionID}
		c.search.cursors[k] = searchCursor{history: r.History, afterSeq: r.AfterSeq}
		c.search.prefix[k] = r.PrefixHash
	}
	c.search.loaded, c.search.reset = true, reset
	c.search.rebuild = staging
	c.search.rebuildGen = ""
	if staging {
		c.search.rebuildGen = rb.Generation
		if freshStart {
			c.host.Logf("assistant: search index: reset requested (search-reindex): online rebuild started; the live index keeps serving searches")
		} else {
			c.host.Logf("assistant: search index: rebuilding online (%s); the live index keeps serving searches", rb.Generation)
		}
	}
	return true
}

// stageCaughtUp reports whether every listed conversation has a staged cursor read through its current version.
func (c *Component) stageCaughtUp(list []proto.Session) bool {
	c.search.mu.Lock()
	defer c.search.mu.Unlock()
	if !c.search.rebuild || len(list) == 0 {
		// An empty inventory (all computers offline or no listed chats) cannot prove a rebuild caught up: never let
		// a staged swap wipe a live generation because the list happened to be empty.
		return false
	}
	for _, cs := range list {
		k := searchKey{cs.MachineID, cs.SessionID}
		if _, ok := c.search.cursors[k]; !ok {
			return false
		}
		if c.search.readRev[k] != searchVersion(cs) {
			return false
		}
	}
	return true
}

// swapStaged atomically makes the caught-up staged generation the live one and leaves staging mode.
func (c *Component) swapStaged(ctx context.Context, st searchStore) error {
	ist, ok := st.(indexStore)
	if !ok {
		return nil
	}
	writeCtx, cancel := backgroundWriteCtx(ctx)
	defer cancel()
	if err := ist.SwapSearchStage(writeCtx); err != nil {
		c.notePressure(err)
		return err
	}
	c.search.mu.Lock()
	wasRebuild := c.search.rebuild
	c.search.rebuild, c.search.rebuildGen = false, ""
	c.search.verify = map[searchKey]*verifyState{}
	c.search.mu.Unlock()
	if wasRebuild {
		c.host.Logf("assistant: search index: staged rebuild caught up; swapped into the live index")
	}
	return nil
}
