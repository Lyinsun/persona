package agytext_test

import (
	"encoding/json"
	"testing"

	agytext "github.com/nwverse/persona/server/internal/node/agyfulltext"
)

func TestMatchingFullToolCallsStructuredAndNestedArgs(t *testing.T) {
	t.Run("untruncated non-alphabetical JSON-stringified arg alongside truncated sibling", func(t *testing.T) {
		compact := []agytext.ToolCall{
			agytext.NewToolCall("write_to_file", json.RawMessage(
				`{"TargetFile":"\"/tmp/plan.md\"","CodeContent":"\"# Plan\n<truncated 15 bytes>","ArtifactMetadata":"{\"Summary\":\"Plan\",\"RequestFeedback\":true}"}`,
			)),
		}
		full := []agytext.ToolCall{
			agytext.NewToolCall("write_to_file", json.RawMessage(
				`{"TargetFile":"/tmp/plan.md","CodeContent":"# Plan12345678901234","ArtifactMetadata":{"Summary":"Plan","RequestFeedback":true}}`,
			)),
		}
		if !agytext.MatchingFullToolCalls(compact, full) {
			t.Fatal("MatchingFullToolCalls = false, want true for non-alphabetical stringified ArtifactMetadata")
		}
	})

	t.Run("untruncated JSON-stringified arg with whitespace and different key order", func(t *testing.T) {
		compact := []agytext.ToolCall{
			agytext.NewToolCall("write_to_file", json.RawMessage(
				`{"Meta":"{ \"z\": [1, 2], \"a\": true }","Code":"\"head\n<truncated 6 bytes>"}`,
			)),
		}
		full := []agytext.ToolCall{
			agytext.NewToolCall("write_to_file", json.RawMessage(
				`{"Meta":{"a":true,"z":[1,2]},"Code":"head12345"}`,
			)),
		}
		if !agytext.MatchingFullToolCalls(compact, full) {
			t.Fatal("MatchingFullToolCalls = false, want true for reordered/spaced JSON-stringified arg")
		}
	})

	t.Run("tail-truncated JSON-stringified array preserving wire key order", func(t *testing.T) {
		// Full wire JSON for ReplacementChunks:
		// [{"TargetContent":"old","ReplacementContent":"long123456789012345678"}]
		// Prefix kept in compact:
		// [{"TargetContent":"old","ReplacementContent":"long
		// Omitted suffix: 123456789012345678"}] (21 bytes)
		compact := []agytext.ToolCall{
			agytext.NewToolCall("multi_replace_file_content", json.RawMessage(
				`{"TargetFile":"\"/a.go\"","ReplacementChunks":"[{\"TargetContent\":\"old\",\"ReplacementContent\":\"long\n<truncated 21 bytes>"}`,
			)),
		}
		full := []agytext.ToolCall{
			agytext.NewToolCall("multi_replace_file_content", json.RawMessage(
				`{"TargetFile":"/a.go","ReplacementChunks":[{"TargetContent":"old","ReplacementContent":"long123456789012345678"}]}`,
			)),
		}
		if !agytext.MatchingFullToolCalls(compact, full) {
			t.Fatal("MatchingFullToolCalls = false, want true for tail-truncated wire-ordered JSON-stringified array")
		}
	})

	t.Run("inline-truncated JSON-stringified object preserving wire key order", func(t *testing.T) {
		// Full wire JSON for Payload: {"Summary":"alpha-1234567890-omega","Done":true}
		// Kept prefix: {"Summary":"alpha-
		// Kept suffix: -omega","Done":true}
		// Omitted middle: 1234567890 (10 bytes)
		compact := []agytext.ToolCall{
			agytext.NewToolCall("report", json.RawMessage(
				`{"Payload":"{\"Summary\":\"alpha-\n<truncated 10 bytes>\n-omega\",\"Done\":true}"}`,
			)),
		}
		full := []agytext.ToolCall{
			agytext.NewToolCall("report", json.RawMessage(
				`{"Payload":{"Summary":"alpha-1234567890-omega","Done":true}}`,
			)),
		}
		if !agytext.MatchingFullToolCalls(compact, full) {
			t.Fatal("MatchingFullToolCalls = false, want true for inline-truncated wire-ordered JSON-stringified object")
		}
	})

	t.Run("nested non-stringified array and map with truncated inner strings", func(t *testing.T) {
		compact := []agytext.ToolCall{
			agytext.NewToolCall("multi_replace_file_content", json.RawMessage(
				`{"ReplacementChunks":[{"TargetContent":"old","ReplacementContent":"head\n<truncated 10 bytes>"},{"TargetContent":"a-\n<truncated 4 bytes>\n-z","ReplacementContent":"ok"}],"Meta":{"Note":"start\n<truncated 5 bytes>"}}`,
			)),
		}
		full := []agytext.ToolCall{
			agytext.NewToolCall("multi_replace_file_content", json.RawMessage(
				`{"ReplacementChunks":[{"TargetContent":"old","ReplacementContent":"head0123456789"},{"TargetContent":"a-mid1-z","ReplacementContent":"ok"}],"Meta":{"Note":"start12345"}}`,
			)),
		}
		if !agytext.MatchingFullToolCalls(compact, full) {
			t.Fatal("MatchingFullToolCalls = false, want true for nested truncated strings")
		}
	})

	t.Run("direct MatchingFullArg handles non-alphabetical JSON string and nested maps/slices", func(t *testing.T) {
		if !agytext.MatchingFullArg(
			`{"Summary":"Plan","RequestFeedback":true}`,
			map[string]any{"Summary": "Plan", "RequestFeedback": true},
		) {
			t.Fatal("MatchingFullArg failed on non-alphabetical JSON string")
		}
		if !agytext.MatchingFullArg(
			[]any{map[string]any{"body": "head\n<truncated 5 bytes>"}},
			[]any{map[string]any{"body": "head12345"}},
		) {
			t.Fatal("MatchingFullArg failed on nested slice/map with truncated string")
		}
	})

	t.Run("mismatched, trailing-junk, and wrong-byte-count args stay rejected", func(t *testing.T) {
		cases := []struct {
			name    string
			compact string
			full    string
		}{
			{
				name:    "mismatched value in non-alphabetical stringified object",
				compact: `{"ArtifactMetadata":"{\"Summary\":\"Plan\",\"RequestFeedback\":false}"}`,
				full:    `{"ArtifactMetadata":{"Summary":"Plan","RequestFeedback":true}}`,
			},
			{
				name:    "trailing junk after JSON stringified object",
				compact: `{"ArtifactMetadata":"{\"Summary\":\"Plan\"} trailing"}`,
				full:    `{"ArtifactMetadata":{"Summary":"Plan"}}`,
			},
			{
				name:    "wrong omitted byte count on wire-ordered truncated array",
				compact: `{"ReplacementChunks":"[{\"TargetContent\":\"old\",\"ReplacementContent\":\"long\n<truncated 20 bytes>"}`,
				full:    `{"ReplacementChunks":[{"TargetContent":"old","ReplacementContent":"long123456789012345678"}]}`,
			},
			{
				name:    "wrong prefix on wire-ordered truncated array",
				compact: `{"ReplacementChunks":"[{\"TargetContent\":\"dif\",\"ReplacementContent\":\"long\n<truncated 21 bytes>"}`,
				full:    `{"ReplacementChunks":[{"TargetContent":"old","ReplacementContent":"long123456789012345678"}]}`,
			},
			{
				name:    "nested array length mismatch",
				compact: `{"Items":["head\n<truncated 5 bytes>"]}`,
				full:    `{"Items":["head12345","extra"]}`,
			},
			{
				name:    "nested map key mismatch",
				compact: `{"Meta":{"A":"head\n<truncated 5 bytes>"}}`,
				full:    `{"Meta":{"B":"head12345"}}`,
			},
			{
				name:    "nested string omitted byte count mismatch",
				compact: `{"Meta":{"A":"head\n<truncated 4 bytes>"}}`,
				full:    `{"Meta":{"A":"head12345"}}`,
			},
			{
				name:    "quoted bool string must not match bool",
				compact: `{"Flag":"\"true\""}`,
				full:    `{"Flag":true}`,
			},
			{
				name:    "number mismatch",
				compact: `{"Count":"1"}`,
				full:    `{"Count":2}`,
			},
			{
				name:    "nested string must not coerce to number inside JSON-stringified object",
				compact: `{"Meta":"{\"Count\":\"1\"}"}`,
				full:    `{"Meta":{"Count":1}}`,
			},
			{
				name:    "nested string must not coerce to number inside native array",
				compact: `{"Items":["1"]}`,
				full:    `{"Items":[1]}`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if agytext.MatchingFullToolCalls(
					[]agytext.ToolCall{agytext.NewToolCall("tool", json.RawMessage(tc.compact))},
					[]agytext.ToolCall{agytext.NewToolCall("tool", json.RawMessage(tc.full))},
				) {
					t.Fatalf("MatchingFullToolCalls(%s) = true, want false", tc.name)
				}
			})
		}
	})
}
