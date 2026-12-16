Monitor one history import for this supervisor. Shadow records observations silently. Use a short title without secrets.{{template "shared/mcp_language" .}}

```json
{
  "type": "object",
  "required": [
    "title",
    "probe_kind",
    "probe_target",
    "probe_spec"
  ],
  "properties": {
    "probe_kind": {
      "type": "string",
      "enum": [
        "builtin"
      ]
    },
    "probe_target": {
      "type": "string",
      "enum": [
        "kb_history"
      ]
    },
    "probe_spec": {
      "type": "object",
      "required": [
        "source"
      ],
      "properties": {
        "source": {
          "type": "string"
        }
      },
      "additionalProperties": false
    },
    "title": {
      "type": "string"
    },
    "todo_id": {
      "type": "string"
    },
    "poll_interval_sec": {
      "type": "integer"
    },
    "step_timeout_sec": {
      "type": "integer"
    },
    "max_rest_sec": {
      "type": "integer"
    },
    "escalate_after_sec": {
      "type": "integer"
    },
    "require_cursor_move": {
      "type": "boolean"
    },
    "shadow": {
      "type": "boolean"
    },
    "enabled": {
      "type": "boolean"
    }
  },
  "additionalProperties": false
}
```
