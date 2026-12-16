package tokenuse

import (
	"bytes"
	"encoding/json"
	"strconv"
	"time"
)

// Codex and the CLIs that write its rollouts (traex): each model request ends with an event_msg token_count whose
// info has the request's usage (last_token_usage) and the session's running total (total_token_usage); the model is
// the latest turn_context's. Codex repeats a token_count with a rate-limit update (same totals): only a grown total
// is a new request.

// CodexCounts are a token_count's usage as Codex writes it. Its input includes what was read from and written to the
// cache (Codex takes both out for its own count of fresh input); its output includes the reasoning.
type CodexCounts struct {
	Input      int64 `json:"input_tokens"`
	Cached     int64 `json:"cached_input_tokens"`
	CacheWrite int64 `json:"cache_write_input_tokens"`
	Output     int64 `json:"output_tokens"`
	Reasoning  int64 `json:"reasoning_output_tokens"`
	Total      int64 `json:"total_tokens"`
}

// Tokens are the counts in the four kinds: input without the cached and cache-written parts, cached input as cache
// reads, cache writes, output (reasoning included).
func (c CodexCounts) Tokens() Tokens {
	return Tokens{Input: max(c.Input-c.Cached-c.CacheWrite, 0), CacheRead: max(c.Cached, 0), CacheWrite: max(c.CacheWrite, 0),
		Output: max(c.Output, 0), Reasoning: max(c.Reasoning, 0)}
}

// CodexInfo is a token_count's info.
type CodexInfo struct {
	Total              CodexCounts `json:"total_token_usage"`
	Last               CodexCounts `json:"last_token_usage"`
	ModelContextWindow int         `json:"model_context_window"`
}

// CodexTotal keeps a rollout's running total: Grew says whether a token_count's total is a new request's.
type CodexTotal struct{ last int64 }

// Grew takes a token_count's running total: true when it grew, a new request (and it is the latest now).
func (c *CodexTotal) Grew(total int64) bool {
	if total <= c.last {
		return false
	}
	c.last = total
	return true
}

// CodexTotalFrom is a rollout's running total known to be last so far (read back from the lines before a window).
func CodexTotalFrom(last int64) CodexTotal { return CodexTotal{last: last} }

// Last is the latest running total.
func (c CodexTotal) Last() int64 { return c.last }

var (
	tokenCountMark  = []byte(`"token_count"`)
	turnContextMark = []byte(`"turn_context"`)
)

// CodexParser reads a rollout of agent's (Codex, or a CLI that writes its rollouts): a record for each request.
func CodexParser(agent string) Parser { return &codexParser{agent: agent} }

type codexParser struct {
	agent string
	model string // the latest turn_context's
	total CodexTotal
}

func (p *codexParser) Line(line []byte) (Record, bool) {
	if !bytes.Contains(line, tokenCountMark) && !bytes.Contains(line, turnContextMark) {
		return Record{}, false
	}
	if rec, ok, handled := codexLineFast(p, line); handled {
		return rec, ok
	}
	return codexLineSlow(p, line)
}

func codexLineSlow(p *codexParser, line []byte) (Record, bool) {
	var l struct {
		Timestamp time.Time `json:"timestamp"`
		Type      string    `json:"type"`
		Payload   struct {
			Type  string     `json:"type"`
			Model string     `json:"model"`
			Info  *CodexInfo `json:"info"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &l) != nil {
		return Record{}, false
	}
	return finishCodex(p, l.Timestamp, l.Type, l.Payload.Type, l.Payload.Model, l.Payload.Info)
}

func finishCodex(p *codexParser, ts time.Time, outerType, payloadType, payloadModel string, info *CodexInfo) (Record, bool) {
	if outerType == "turn_context" {
		if payloadModel != "" {
			p.model = payloadModel
		}
		return Record{}, false
	}
	if payloadType != "token_count" || info == nil || !p.total.Grew(info.Total.Total) {
		return Record{}, false
	}
	model := p.model
	if model == "" {
		model = "codex"
	}
	// The time and the running total name the request: a fork's copy of it has both.
	var buf [96]byte
	kb := append(buf[:0], "codex:"...)
	kb = ts.UTC().AppendFormat(kb, time.RFC3339Nano)
	kb = append(kb, ':')
	kb = strconv.AppendInt(kb, info.Total.Total, 10)
	return Record{Time: ts, Agent: p.agent, Model: model, Key: string(kb), Tokens: info.Last.Tokens()}, true
}

func codexLineFast(p *codexParser, line []byte) (Record, bool, bool) {
	i, okObj := jsonEnterObject(line, 0)
	if !okObj {
		return Record{}, false, false
	}
	var (
		ts           time.Time
		outerTypeRaw []byte
		payloadType  []byte
		payloadModel []byte
		hasInfo      bool
		info         CodexInfo
	)
	first := true
	for {
		key, next, more, okKey := jsonNextKey(line, i, &first)
		if !okKey {
			return Record{}, false, false
		}
		i = next
		if !more {
			break
		}
		switch string(key) {
		case "timestamp":
			raw, n, isNull, ok := jsonReadPlainString(line, i)
			if !ok {
				return Record{}, false, false
			}
			i = n
			if isNull {
				ts = time.Time{}
			} else {
				parsed, okTS := parseRFC3339Fast(raw)
				if !okTS {
					return Record{}, false, false
				}
				ts = parsed
			}
		case "type":
			raw, n, isNull, ok := jsonReadPlainString(line, i)
			if !ok {
				return Record{}, false, false
			}
			i = n
			if !isNull {
				outerTypeRaw = raw
			}
		case "payload":
			if n, isNull := jsonIsNullAt(line, i); isNull {
				i = n
				continue
			}
			n, ok := scanCodexPayload(line, i, &payloadType, &payloadModel, &hasInfo, &info)
			if !ok {
				return Record{}, false, false
			}
			i = n
		default:
			n, ok := jsonSkipValue(line, i)
			if !ok {
				return Record{}, false, false
			}
			i = n
		}
	}
	if !jsonFinish(line, i) {
		return Record{}, false, false
	}
	if string(outerTypeRaw) == "turn_context" {
		if len(payloadModel) > 0 {
			p.model = string(payloadModel)
		}
		return Record{}, false, true
	}
	if string(payloadType) != "token_count" || !hasInfo {
		return Record{}, false, true
	}
	rec, ok := finishCodex(p, ts, "", "token_count", "", &info)
	return rec, ok, true
}

func scanCodexPayload(b []byte, i int, payloadType, payloadModel *[]byte, hasInfo *bool, info *CodexInfo) (int, bool) {
	var ok bool
	i, ok = jsonEnterObject(b, i)
	if !ok {
		return i, false
	}
	first := true
	for {
		key, next, more, okKey := jsonNextKey(b, i, &first)
		if !okKey {
			return next, false
		}
		i = next
		if !more {
			return i, true
		}
		switch string(key) {
		case "type":
			raw, n, isNull, okRead := jsonReadPlainString(b, i)
			if !okRead {
				return n, false
			}
			i = n
			if !isNull {
				*payloadType = raw
			}
		case "model":
			raw, n, isNull, okRead := jsonReadPlainString(b, i)
			if !okRead {
				return n, false
			}
			i = n
			if !isNull {
				*payloadModel = raw
			}
		case "info":
			if n, isNull := jsonIsNullAt(b, i); isNull {
				i = n
				*hasInfo = false
				*info = CodexInfo{}
				continue
			}
			n, okInfo := scanCodexInfo(b, i, info)
			if !okInfo {
				return n, false
			}
			i = n
			*hasInfo = true
		default:
			n, okSkip := jsonSkipValue(b, i)
			if !okSkip {
				return n, false
			}
			i = n
		}
	}
}

func scanCodexInfo(b []byte, i int, info *CodexInfo) (int, bool) {
	var ok bool
	i, ok = jsonEnterObject(b, i)
	if !ok {
		return i, false
	}
	first := true
	for {
		key, next, more, okKey := jsonNextKey(b, i, &first)
		if !okKey {
			return next, false
		}
		i = next
		if !more {
			return i, true
		}
		switch string(key) {
		case "total_token_usage":
			n, okC := scanCodexCounts(b, i, &info.Total)
			if !okC {
				return n, false
			}
			i = n
		case "last_token_usage":
			n, okC := scanCodexCounts(b, i, &info.Last)
			if !okC {
				return n, false
			}
			i = n
		default:
			n, okSkip := jsonSkipValue(b, i)
			if !okSkip {
				return n, false
			}
			i = n
		}
	}
}

func scanCodexCounts(b []byte, i int, c *CodexCounts) (int, bool) {
	if n, isNull := jsonIsNullAt(b, i); isNull {
		return n, true
	}
	var ok bool
	i, ok = jsonEnterObject(b, i)
	if !ok {
		return i, false
	}
	first := true
	for {
		key, next, more, okKey := jsonNextKey(b, i, &first)
		if !okKey {
			return next, false
		}
		i = next
		if !more {
			return i, true
		}
		switch string(key) {
		case "input_tokens":
			v, n, isNull, okRead := jsonReadInt64(b, i)
			if !okRead {
				return n, false
			}
			i = n
			if !isNull {
				c.Input = v
			}
		case "cached_input_tokens":
			v, n, isNull, okRead := jsonReadInt64(b, i)
			if !okRead {
				return n, false
			}
			i = n
			if !isNull {
				c.Cached = v
			}
		case "cache_write_input_tokens":
			v, n, isNull, okRead := jsonReadInt64(b, i)
			if !okRead {
				return n, false
			}
			i = n
			if !isNull {
				c.CacheWrite = v
			}
		case "output_tokens":
			v, n, isNull, okRead := jsonReadInt64(b, i)
			if !okRead {
				return n, false
			}
			i = n
			if !isNull {
				c.Output = v
			}
		case "reasoning_output_tokens":
			v, n, isNull, okRead := jsonReadInt64(b, i)
			if !okRead {
				return n, false
			}
			i = n
			if !isNull {
				c.Reasoning = v
			}
		case "total_tokens":
			v, n, isNull, okRead := jsonReadInt64(b, i)
			if !okRead {
				return n, false
			}
			i = n
			if !isNull {
				c.Total = v
			}
		default:
			n, okSkip := jsonSkipValue(b, i)
			if !okSkip {
				return n, false
			}
			i = n
		}
	}
}
