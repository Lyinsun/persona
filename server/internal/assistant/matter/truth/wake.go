package truth

import (
	"context"
	"time"

	"github.com/nwverse/persona/server/internal/prompts"
)

const (
	Unattended = "matter_unattended"
	Escalated  = "matter_escalated"
)

type WakeReader interface {
	MatterWakeCount(context.Context, string, string, time.Time) (int, error)
}

// WakeEntry discards stale notices after a recovery or reassignment. The
// main escalation never carries source identifiers, even in the outbox.
func WakeEntry(ctx context.Context, st WakeReader, id, kind, key, to, main, language string) (prompts.SuperviseEntry, bool, bool) {
	var empty prompts.SuperviseEntry
	at, err := time.Parse(time.RFC3339Nano, key)
	if err != nil || to == "" || kind == Escalated && (id != "" || to != main) || kind == Unattended && id == "" {
		return empty, false, false
	}
	if st == nil {
		return empty, false, true
	}
	count, err := st.MatterWakeCount(ctx, id, to, at)
	if err != nil || count == 0 {
		return empty, false, err != nil
	}
	return prompts.SuperviseEntry{Kind: kind, ID: id, Title: prompts.RenderMatterWake(language, count, kind == Escalated)}, true, false
}
