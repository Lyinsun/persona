// Package compaction owns session budgets and local transcript checkpoints.
//
//persona:layer library
package compaction

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/compat"
	"github.com/nwverse/persona/server/internal/lazyre"
)

type CompactionProfile = assistantwire.CompactionProfile

func Delivery() CompactionProfile   { return assistantwire.DeliveryProfile() }
func Discussion() CompactionProfile { return assistantwire.DiscussionProfile() }

func Select(delivery bool) CompactionProfile {
	if delivery {
		return Delivery()
	}
	return Discussion()
}

// Ledger entries are excerpts, never permissions or inferred decisions.
type ledger struct {
	Question    []string
	Constraints []string
	Rejected    []string
	Evidence    []string
	Corrections []string
	Open        []string
}

var (
	anchor   = lazyre.New(`[^\s]+\.[a-zA-Z0-9]+(:[0-9]+|#\S+|\s+§\S+)`)
	number   = lazyre.New(`[0-9]+(\.[0-9]+)?\s*(%|[kKmMgGtT]?[bB]|ms|s\b|tokens?|万|亿|秒|件|倍)`)
	rejected = lazyre.New(`(?i)reject|ruled out|discard|否决|排除|不成立|却下|棄却`)
	decision = lazyre.New(`(?i)\b(decided?|correction|instead|must|never|approved?)\b|决定|纠正|改为|必须|禁止|同意|訂正|決定|必須`)
	open     = lazyre.New(`(?i)unresolved|pending|verify|open question|待验证|未定|待核实|未解決|要確認|[?？]$`)
)

func clip(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	end := limit - len("…")
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + "…"
}

func add(dst *[]string, line string, limit int) {
	line = clip(line, limit)
	for _, v := range *dst {
		if v == line {
			return
		}
	}
	*dst = append(*dst, line)
	for len(strings.Join(*dst, "\n")) > limit {
		*dst = (*dst)[1:]
	}
}

func (l *ledger) collect(ctx context.Context, raw []byte, id string, seq, budget int) {
	var e struct {
		Type, SessionID                       string
		IsCompactSummary, IsSidechain, IsMeta bool
		Message                               struct{ Content json.RawMessage }
	}
	if json.Unmarshal(raw, &e) != nil || e.SessionID != id || e.IsCompactSummary || e.IsSidechain || e.IsMeta || (e.Type != "assistant" && e.Type != "user") {
		return
	}
	unit := (budget - 256) / 8
	var body string
	if json.Unmarshal(e.Message.Content, &body) != nil {
		var texts strings.Builder
		var blocks []struct {
			Type, Text, Name string
			Input            json.RawMessage
		}
		if json.Unmarshal(e.Message.Content, &blocks) != nil {
			return
		}
		for _, b := range blocks {
			if b.Type == "text" {
				texts.WriteString(b.Text)
				texts.WriteByte('\n')
			} else if e.Type == "assistant" && b.Type == "tool_use" && b.Name == "Read" {
				var read struct {
					Path   string `json:"file_path"`
					Offset int    `json:"offset"`
				}
				if json.Unmarshal(b.Input, &read) == nil && read.Path != "" {
					add(&l.Evidence, fmt.Sprintf("Read L%d: %s:%d", seq, read.Path, max(1, read.Offset)), 2*unit)
				}
			}
		}
		body = texts.String()
	}
	body = strings.TrimSpace(compat.StripContextBlocks(body, "", true))
	if body == "" || strings.HasPrefix(body, "/compact") || strings.HasPrefix(body, "/clear") {
		return
	}
	for s := range strings.SplitSeq(body, "\n") {
		if ctx.Err() != nil {
			return
		}
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		line := fmt.Sprintf("%s L%d: %s", e.Type, seq, s)
		if e.Type == "user" {
			if len(l.Question) == 0 {
				add(&l.Question, line, unit)
			}
			if decision.MatchString(s) {
				add(&l.Corrections, line, unit)
			}
		}
		if anchor.MatchString(s) {
			add(&l.Evidence, line, 2*unit)
		}
		if number.MatchString(s) || (e.Type == "user" && decision.MatchString(s)) {
			add(&l.Constraints, line, unit)
		}
		if rejected.MatchString(s) {
			add(&l.Rejected, line, unit)
		}
		if open.MatchString(s) && e.Type == "assistant" {
			add(&l.Open, line, unit)
		}
	}
}

// Shrink the most expensive serialized section first. Preserve at least one
// excerpt per populated section even when markup expands into JSON escapes.
func (l *ledger) fit(p CompactionProfile) []byte {
	if len(l.Question) == 0 {
		return nil
	}
	sections := []*[]string{&l.Question, &l.Constraints, &l.Rejected, &l.Evidence, &l.Corrections, &l.Open}
	for {
		data, _ := json.Marshal(l)
		if len(data)+len(prefix)+len(suffix) <= p.Budget() {
			return data
		}
		var largest *[]string
		cost := 0
		for _, s := range sections {
			if len(*s) == 0 {
				continue
			}
			encoded, _ := json.Marshal(*s)
			if len(encoded) > cost {
				largest, cost = s, len(encoded)
			}
		}
		if largest == nil {
			return nil
		}
		entries := *largest
		if len(entries) > 1 {
			*largest = entries[1:]
			continue
		}
		if len(entries[0]) < 8 {
			return nil
		}
		entries[0] = clip(entries[0], len(entries[0])/2)
	}
}

const prefix = "<session-evidence>"
const suffix = "</session-evidence>"

func Restore(raw string, p CompactionProfile) string {
	var l ledger
	if raw == "" || len(raw) > p.Budget() || json.Unmarshal([]byte(raw), &l) != nil || len(l.Question) == 0 {
		return ""
	}
	// Marshal again so embedded markup stays escaped even for a peer-supplied checkpoint.
	b, _ := json.Marshal(l)
	block := prefix + string(b) + suffix
	if len(block) > p.Budget() {
		return ""
	}
	return block
}
