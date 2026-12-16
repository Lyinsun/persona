package autocompact

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// Cache prewarms source records only. Checkpoints, live receipts and
// authorization always come from the requesting conversation.
type Cache struct {
	mu      sync.Mutex
	entries map[[2]string]cached
	busy    map[[2]string]bool
}
type cached struct {
	data  prompts.CompactRecovery
	at    time.Time
	epoch int64
}

func (c *Cache) Prepare(ctx context.Context, key [2]string, epoch int64, read func(context.Context) prompts.CompactRecovery) {
	c.mu.Lock()
	if c.busy[key] {
		c.mu.Unlock()
		return
	}
	if c.busy == nil {
		c.busy = map[[2]string]bool{}
	}
	c.busy[key] = true
	c.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		data := read(ctx)
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.busy, key)
		if ctx.Err() == nil {
			c.save(key, epoch, data)
		}
	}()
}
func (c *Cache) save(key [2]string, epoch int64, data prompts.CompactRecovery) {
	if c.entries == nil || len(c.entries) >= 512 {
		c.entries = map[[2]string]cached{}
	}
	c.entries[key] = cached{data, time.Now(), epoch}
}
func (c *Cache) Load(key [2]string, epoch int64) (prompts.CompactRecovery, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok || entry.epoch != epoch || time.Since(entry.at) >= 2*time.Minute {
		return prompts.CompactRecovery{}, false
	}
	return entry.data, true
}
func (c *Cache) Preparing(key [2]string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.busy[key]
}

func Pins(ctx context.Context, machine, sid string, call func(context.Context, string, string, any, any) error, exclude func(string) bool) []prompts.RecoveryEntry {
	var pins []prompts.RecoveryEntry
	// Recent user inputs are pins, not inferred decisions. Exclude native senders as well as injected provenance.
	var recent struct {
		Items []proto.Item `json:"items"`
	}
	readCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	if call(readCtx, machine, assistantwire.DeviceSessionItems, map[string]any{"session_id": sid, "turns": 4}, &recent) == nil {
		for i := len(recent.Items) - 1; i >= 0 && len(pins) < 3; i-- {
			it := recent.Items[i]
			if it.Role != "user" || it.Kind != proto.KindText || it.From != "" || it.FullSize > 0 || it.Stored != nil || prompts.ItemSource(it) != nil || exclude(it.Text) {
				continue
			}
			pins = append(pins, prompts.RecoveryEntry{Source: fmt.Sprintf("session/%s/%s/item/%s seq=%d", machine, sid, it.ID, it.Seq), Text: it.Text})
		}
	}
	return pins
}
