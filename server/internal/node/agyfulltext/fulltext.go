package agytext

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"

	"github.com/nwverse/persona/server/internal/lazyre"
)

var (
	truncation     = lazyre.New(`\n<truncated (\d+) bytes>\n`)
	tailTruncation = lazyre.New(`\n<truncated (\d+) bytes>$`)
)

// HasTruncation reports an inline truncation marker.
func HasTruncation(text string) bool { return truncation.MatchString(text) }

// HasTailTruncation reports a trailing truncation marker.
func HasTailTruncation(text string) bool { return tailTruncation.MatchString(text) }

// MatchingFullText says the full text matches every omitted byte count from the preview's markers.
func MatchingFullText(preview, full string) bool {
	for _, m := range truncation.FindAllStringSubmatchIndex(preview, -1) {
		omitted, err := strconv.Atoi(preview[m[2]:m[3]])
		prefix, suffix := preview[:m[0]], preview[m[1]:]
		if err == nil && omitted > 0 && len(full)-len(prefix)-len(suffix) == omitted &&
			strings.HasPrefix(full, prefix) && strings.HasSuffix(full, suffix) {
			return true
		}
	}
	return false
}

// MatchingTailTruncation is MatchingFullText for a tail truncation marker.
func MatchingTailTruncation(preview, full string) bool {
	m := tailTruncation.FindStringSubmatchIndex(preview)
	if m == nil {
		return false
	}
	omitted, err := strconv.Atoi(preview[m[2]:m[3]])
	prefix := preview[:m[0]]
	return err == nil && omitted > 0 && len(full)-len(prefix) == omitted && strings.HasPrefix(full, prefix)
}

// MarshalArg encodes an argument value compactly without HTML escaping.
func MarshalArg(v any) (string, bool) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", false
	}
	return strings.TrimSuffix(buf.String(), "\n"), true
}

// DecodeToolArgs decodes a JSON object argument map preserving numbers as json.Number.
func DecodeToolArgs(raw json.RawMessage) (map[string]any, bool) {
	var args map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&args) != nil || args == nil {
		return nil, false
	}
	return args, true
}

// MatchingFullArg says a compact argument value matches its full-export value,
// including through a truncation marker or a fuller JSON encoding.
func MatchingFullArg(compactVal, fullVal any) bool {
	if compactStr, ok := compactVal.(string); ok {
		if fullStr, ok := fullVal.(string); ok {
			if compactStr == fullStr || MatchingFullText(compactStr, fullStr) || MatchingTailTruncation(compactStr, fullStr) {
				return true
			}
		}
		if fullJSON, ok := MarshalArg(fullVal); ok {
			if compactStr == fullJSON || MatchingFullText(compactStr, fullJSON) || MatchingTailTruncation(compactStr, fullJSON) {
				return true
			}
		}
		return false
	}
	compactJSON, ok1 := MarshalArg(compactVal)
	fullJSON, ok2 := MarshalArg(fullVal)
	return ok1 && ok2 && compactJSON == fullJSON
}

// ReadAt reads [start, end) of f in one bounded allocation.
func ReadAt(f *os.File, start, end int64) ([]byte, error) {
	size := end - start
	if size < 0 || int64(int(size)) != size {
		return nil, errors.New("invalid Antigravity export size")
	}
	raw := make([]byte, int(size))
	_, err := f.ReadAt(raw, start)
	return raw, err
}

// ToolCall is a tool call's name and arguments for full-text comparison.
type ToolCall struct {
	name string
	args json.RawMessage
}

// NewToolCall builds a ToolCall.
func NewToolCall(name string, args json.RawMessage) ToolCall {
	return ToolCall{name: name, args: append(json.RawMessage(nil), args...)}
}

// MatchingFullToolCalls says each compact call matches its full-export call.
func MatchingFullToolCalls(compact, full []ToolCall) bool {
	if len(compact) == 0 || len(compact) != len(full) {
		return false
	}
	for i := range compact {
		c, f := compact[i], full[i]
		if c.name != f.name {
			return false
		}
		cArgs, cOK := DecodeToolArgs(c.args)
		fArgs, fOK := DecodeToolArgs(f.args)
		if !cOK || !fOK {
			if !bytes.Equal(bytes.TrimSpace(c.args), bytes.TrimSpace(f.args)) {
				return false
			}
			continue
		}
		if len(cArgs) != len(fArgs) {
			return false
		}
		for k, cv := range cArgs {
			fv, ok := fArgs[k]
			if !ok || !MatchingFullArg(cv, fv) {
				return false
			}
		}
	}
	return true
}

// ArgPreview splits a clipped argument at the exporter's trailing or inline
// truncation marker. A zero omitted count means no valid marker.
func ArgPreview(value string) (head, tail string, omitted int) {
	match := tailTruncation.FindStringSubmatchIndex(value)
	if match == nil {
		match = truncation.FindStringSubmatchIndex(value)
	}
	if match != nil {
		if n, err := strconv.Atoi(value[match[2]:match[3]]); err == nil && n > 0 {
			return value[:match[0]], value[match[1]:], n
		}
	}
	return value, "", 0
}
