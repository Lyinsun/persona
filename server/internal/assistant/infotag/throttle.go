package infotag

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/i18n"
)

// How often a conversation's turns are tagged (docs/assistant/health.md "Tagging after each turn"): the owner's
// setting ThrottleKey, a JSON document whose every field is optional.
//
//   - skip_background (default true): a background turn (supervision, a scheduled task, a notice: background) asks no
//     model at its end. A send takes the conversation's categories as they are, while everything that reads the
//     conversation as a whole still takes it as waiting to be tagged, until a tagging covers that turn's text: the
//     conversation's next one, or one merged call background_minutes after the first such turn (or once
//     mergeTurns of them wait), whichever comes first.
//   - debounce_seconds (default 30, 0 to 600): at most one tagging a turn's end starts per conversation per window.
//     The first turn after a quiet window is tagged at once, as before; turns that end inside the window wait for it to
//     end and share one call. A waiting turn is as unknown as an untagged one, and a send still tags it on the spot.
//   - background_minutes (default 10, 1 to 60): how long background turns wait at most for their merged call.

// ThrottleKey is the setting.
const ThrottleKey = "assistant.info_tag_throttle"

const (
	defaultDebounce   = 30 * time.Second
	maxDebounce       = 600 * time.Second
	defaultBackground = 10 * time.Minute
	minBackground     = time.Minute
	maxBackground     = time.Hour
	// mergeTurns is the most turns one call tags: their texts together are at most mergeTurns × TurnText runes. More
	// waiting turns are tagged in several calls.
	mergeTurns = 8
	// readTurns is the most waiting turns one tagging reads.
	readTurns = 4 * mergeTurns
)

// throttleSetting is the stored document; a field left out keeps its default.
type throttleSetting struct {
	SkipBackground    *bool `json:"skip_background,omitempty"`
	DebounceSeconds   *int  `json:"debounce_seconds,omitempty"`
	BackgroundMinutes *int  `json:"background_minutes,omitempty"`
}

// throttle is the setting in force.
type throttle struct {
	skipBackground bool
	debounce       time.Duration
	background     time.Duration
}

func defaultThrottle() throttle {
	return throttle{skipBackground: true, debounce: defaultDebounce, background: defaultBackground}
}

// merged is t with what doc sets, each field checked: an invalid one is an error.
func (t throttle) merged(doc throttleSetting) (throttle, error) {
	if doc.SkipBackground != nil {
		t.skipBackground = *doc.SkipBackground
	}
	if doc.DebounceSeconds != nil {
		d := time.Duration(*doc.DebounceSeconds) * time.Second
		if d < 0 || d > maxDebounce {
			return t, fmt.Errorf("%s debounce_seconds must be between 0 and %d", ThrottleKey, int(maxDebounce/time.Second))
		}
		t.debounce = d
	}
	if doc.BackgroundMinutes != nil {
		d := time.Duration(*doc.BackgroundMinutes) * time.Minute
		if d < minBackground || d > maxBackground {
			return t, fmt.Errorf("%s background_minutes must be between %d and %d", ThrottleKey,
				int(minBackground/time.Minute), int(maxBackground/time.Minute))
		}
		t.background = d
	}
	return t, nil
}

func (t throttle) document() throttleSetting {
	debounce, background := int(t.debounce/time.Second), int(t.background/time.Minute)
	return throttleSetting{SkipBackground: &t.skipBackground, DebounceSeconds: &debounce, BackgroundMinutes: &background}
}

// throttleNow is the setting in force: the defaults under what the owner stored. A stored document that cannot be read
// or is out of range keeps the defaults, which are the stricter values for what stays unknown.
func (c *Component) throttleNow(ctx context.Context) throttle {
	t := defaultThrottle()
	st := c.host.Store()
	if st == nil {
		return t
	}
	var doc throttleSetting
	if found, err := st.Setting(ctx, ThrottleKey, &doc); err != nil || !found {
		return t
	}
	if merged, err := t.merged(doc); err == nil {
		return merged
	}
	return t
}

// ThrottleDocument is the setting in force as JSON, every field present (persona_settings get).
func (c *Component) ThrottleDocument(ctx context.Context) (string, error) {
	raw, err := json.Marshal(c.throttleNow(ctx).document())
	return string(raw), err
}

// SetThrottle checks a sparse document for the setting and merges it over the one in force (persona_settings set). It
// answers as the settings tool's changes do: an unchanged setting only its summary; a change the card's text, for the
// owner's approval, and apply, which stores it.
func (c *Component) SetThrottle(ctx context.Context, raw json.RawMessage) (summary string, card func(i18n.Lang) string,
	apply func(context.Context) (string, error), err error) {
	var doc throttleSetting
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return "", nil, nil, fmt.Errorf("%s must be a JSON object with skip_background, debounce_seconds or background_minutes: %w", ThrottleKey, err)
	}
	before := c.throttleNow(ctx)
	after, err := before.merged(doc)
	if err != nil {
		return "", nil, nil, err
	}
	if after == before {
		return ThrottleKey + " is unchanged", nil, nil, nil
	}
	st := c.host.Store()
	if st == nil {
		return "", nil, nil, fmt.Errorf("%s needs the database", ThrottleKey)
	}
	beforeRaw, _ := json.Marshal(before.document())
	afterRaw, _ := json.Marshal(after.document())
	card = func(l i18n.Lang) string {
		return i18n.T(l, "assistant-settings_tool.change_info_tag_throttle", i18n.Args{"before": string(beforeRaw), "after": string(afterRaw)})
	}
	apply = func(ctx context.Context) (string, error) {
		if err := st.PutSetting(ctx, ThrottleKey, after.document()); err != nil {
			return "", err
		}
		return ThrottleKey + " saved; it applies from the next turn that ends", nil
	}
	return "", card, apply, nil
}
