List by importance (P0 first), relevance and recency. Topics rank by size. Recordings are newest first with minutes, day recap and transcript status. Meetings, events and recordings show local times. Transcript retention: recording_text_days. Minutes and recap retention: minutes_days. Both forever by default. Filter by tag or body state.{{template "shared/mcp_language" .}}

```json
{
  "type": "object",
  "required": ["kind"],
  "properties": {
    "kind": {
      "type": "string",
      "enum": ["projects", "chats", "people", "docs", "meetings", "events", "recordings", "topics"]
    },
    "tag": {
      "type": "string"
    },
    "include_untitled": {
      "type": "boolean",
      "description": "Include untitled items. Default false."
    },
    "body_state": {
      "type": "array",
      "items": {
        "type": "string",
        "pattern": "^(complete|pending_sync|truncated|denied_permission|restricted_l4|unsupported_type|no_minutes|not_found|too_large)?$"
      },
      "description": "Match any listed state for docs, meetings or events. An empty string matches unspecified states."
    },
    "limit": {
      "type": "integer",
      "description": "default 30"
    }
  }
}
```
