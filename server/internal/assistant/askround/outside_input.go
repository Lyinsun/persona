package askround

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/textfmt"
	"github.com/nwverse/persona/server/internal/wireids"
	"strings"
	"unicode"
	"unicode/utf8"
)

// OutsideNormalized carries the existing rich validator's normalized wire values.
type OutsideNormalized struct {
	Options                                                                       []assistantwire.OutsideDecisionOption
	Reason, WhyOwner, Recommend, CostOfWaiting, CostOfWaitingFull, EvidenceDetail string
}

func NormalizeOutside[D any](in assistantwire.OutsideDecisionRequest, read func(assistantwire.OutsideDecisionRequest) (D, OutsideNormalized, error)) (D, string, bool, string, error) {
	if in.Reversible == nil {
		return *new(D), "", false, "", (errors.New("reversible is required"))
	}
	reversible := *in.Reversible
	in.Title = textfmt.StripTerminalEscapes(in.Title)
	in.Background = textfmt.StripTerminalEscapes(in.Background)
	in.WhyOwner = textfmt.StripTerminalEscapes(in.WhyOwner)
	in.Recommend = textfmt.StripTerminalEscapes(in.Recommend)
	in.CostOfWaiting = textfmt.StripTerminalEscapes(in.CostOfWaiting)
	seenIDs := make(map[string]bool, len(in.Options))
	for i := range in.Options {
		in.Options[i].Label = textfmt.StripTerminalEscapes(in.Options[i].Label)
		in.Options[i].LeadsTo = textfmt.StripTerminalEscapes(in.Options[i].LeadsTo)
		id := string(in.Options[i].ID)
		if id == "" {
			continue
		}
		if strings.TrimSpace(id) != id || len(id) > 64 || seenIDs[id] {
			return *new(D), "", false, "", (errors.New("option ids must be unique, trimmed and at most 64 characters"))
		}
		for _, r := range id {
			if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.' {
				continue
			}
			return *new(D), "", false, "", (errors.New("option ids use only ASCII letters, digits, '.', '_' and '-'"))
		}
		seenIDs[id] = true
	}
	// An existing exact label keeps its legacy meaning. Otherwise recommend may
	// name the stable id while the owner sees and answers the localized label.
	labelRecommended := false
	for _, option := range in.Options {
		labelRecommended = labelRecommended || option.Label == in.Recommend
	}
	if !labelRecommended {
		for _, option := range in.Options {
			if option.ID != "" && string(option.ID) == in.Recommend {
				in.Recommend = option.Label
				break
			}
		}
	}
	d, shape, err := read(in)
	if err != nil {
		return *new(D), "", false, "", err
	}
	seen := make(map[string]bool, len(shape.Options))
	for _, option := range shape.Options {
		// Owner replies and polling identify an option by label. Use the same
		// whitespace/punctuation-insensitive comparison as exactDecisionOption.
		key := strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) || unicode.IsPunct(r) {
				return -1
			}
			return r
		}, option.Label)
		if seen[key] {
			return *new(D), "", false, "", (errors.New("option labels must be distinct ignoring whitespace and punctuation"))
		}
		seen[key] = true
	}
	background := textfmt.Clip(textfmt.OneLine(in.Background), 500)
	if background == "" {
		return *new(D), "", false, "", (errors.New("background is required"))
	}
	if strings.Contains(in.Ref, "#") || utf8.RuneCountInString(in.Ref) > 200 {
		return *new(D), "", false, "", (fmt.Errorf("ref must be at most %d characters without '#'", 200))
	}
	allowDefault := in.AllowDefault == nil || *in.AllowDefault
	in.TodoID = wireids.TodoID(strings.TrimSpace(string(in.TodoID)))
	in.Ref = strings.TrimSpace(in.Ref)
	in.Title, in.Background, in.WhyOwner = shape.Reason, background, shape.WhyOwner
	in.Recommend, in.CostOfWaiting, in.Options = shape.Recommend, cmp.Or(shape.CostOfWaitingFull, shape.CostOfWaiting), nil
	for i, o := range shape.Options {
		in.Options = append(in.Options, assistantwire.OutsideDecisionOption{
			ID:      o.ID,
			Label:   o.Label,
			LeadsTo: shape.Options[i].LeadsTo,
		})
	}
	in.AllowDefault = &allowDefault
	in.Reversible = &reversible
	raw, _ := json.Marshal(in)
	if shape.EvidenceDetail != "" {
		raw = append(raw, 0)
		raw = append(raw, shape.EvidenceDetail...)
	}
	sum := sha256.Sum256(raw)
	return d, background, allowDefault, hex.EncodeToString(sum[:]), nil
}
