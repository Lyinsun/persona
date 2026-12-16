package settings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/nwverse/persona/server/internal/assistant/platform"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/kb"
)

// KBRewritePacingKey is the knowledge base's rewrite pacing (kb/pacing.go): how often its background steps may rewrite
// chat, project and topic summaries. The document lives in the settings table on its own row, which the knowledge
// component reads (knowledge/kb_pacing.go), so the assistant's root package keeps no field for it; this file holds its
// get and its change for persona_settings. A literal, as the catalog's guards read its keys from the source; it is
// kb.PacingSettingKey (TestKBRewritePacingSetting).
const KBRewritePacingKey = "assistant.kb_rewrite_pacing"

// KBRewritePacing is the pacing in force as its document, every field filled in.
func KBRewritePacing(ctx context.Context, st platform.Store) (string, error) {
	pace, err := storedKBPacing(ctx, st)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(pace)
	return string(raw), err
}

// storedKBPacing is the stored document over the defaults (the defaults without a database or a document).
func storedKBPacing(ctx context.Context, st platform.Store) (kb.Pacing, error) {
	if st == nil {
		return kb.DefaultPacing(), nil
	}
	var raw json.RawMessage
	found, err := st.Setting(ctx, KBRewritePacingKey, &raw)
	if err != nil {
		return kb.Pacing{}, err
	}
	if !found {
		return kb.DefaultPacing(), nil
	}
	return kb.ParsePacing(raw)
}

// SetKBRewritePacing builds the change for assistant.kb_rewrite_pacing (adaptSettingsChange's shape): the document
// replaces the stored one, and a field it leaves out takes its default. On a no-op it returns a summary and no card.
func SetKBRewritePacing(ctx context.Context, raw json.RawMessage, st platform.Store) (summary string, cardText func(i18n.Lang) string, apply func(context.Context) (string, error), err error) {
	next, err := kb.ParsePacing(raw)
	if err != nil {
		return "", nil, nil, err
	}
	before, err := storedKBPacing(ctx, st)
	if err != nil {
		before = kb.DefaultPacing() // a stored document this version cannot read is replaced
	}
	was, _ := json.Marshal(before)
	will, _ := json.Marshal(next)
	if bytes.Equal(was, will) {
		return KBRewritePacingKey + " is unchanged", nil, nil, nil
	}
	if st == nil {
		return "", nil, nil, errors.New("no database on this hub")
	}
	cardText = func(l i18n.Lang) string {
		return i18n.T(l, "assistant-settings_tool.change_kb_rewrite_pacing", i18n.Args{"before": string(was), "after": string(will)})
	}
	apply = func(ctx context.Context) (string, error) {
		if err := st.PutSetting(ctx, KBRewritePacingKey, json.RawMessage(will)); err != nil {
			return "", err
		}
		return KBRewritePacingKey + " saved; the knowledge base goes by it within five minutes.", nil
	}
	return "", cardText, apply, nil
}

// KBRewritePacingGet is persona_settings' get of assistant.kb_rewrite_pacing over the store store returns.
func KBRewritePacingGet(store func() platform.Store) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) { return KBRewritePacing(ctx, store()) }
}

// KBRewritePacingSet is persona_settings' set of assistant.kb_rewrite_pacing: SetKBRewritePacing over the store store
// returns, its change made by adapt (the root's adaptSettingsChange, whose change type this package does not name).
func KBRewritePacingSet[C any](store func() platform.Store, adapt func(string, func(i18n.Lang) string, func(context.Context) (string, error), error) (C, error)) func(context.Context, json.RawMessage) (C, error) {
	return func(ctx context.Context, raw json.RawMessage) (C, error) {
		return adapt(SetKBRewritePacing(ctx, raw, store()))
	}
}
