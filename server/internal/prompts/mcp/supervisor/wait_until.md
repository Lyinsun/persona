Wait for CI, releases, approvals or batch jobs on your task, then end the turn. Use `changed`, `match_any` or `match_regex`; avoid Monitor/sleep polling (Monitor only <=10m, changes-only). Owner decisions and runnable work stay active. Hub checks without a model and resumes this session on hit, timeout (also notifies supervisor), repeated failure or cancel; stalled nudges are suppressed. Give one condition: `watch`, `url`+`pr_event`, or `deploy_contains`. Omit `watch.machine` for this computer or use registered id/name/UID (unknown refused). Watches keep approval rules and run >=60s apart. Repeating returns the active wait.{{template "shared/mcp_language" .}}

```json
{
  "type": "object",
  "required": ["reason"],
  "properties": {
    "reason": {"type": "string", "minLength": 1, "maxLength": 200, "description": "What external result is awaited, in one sentence."},
    "until": {"type": "string", "description": "Duration or RFC3339; default 2h, range 1m–30d."},
    "target": {"type": "string", "maxLength": 200, "description": "Optional name of the person, system or object being awaited."},
    "recheck_url_if_approval_required": {"type": "string", "description": "Job URL for timed recheck if watch needs approval. Give target and until."},
    "watch": {
      "type": "object",
      "description": "A read-only command observation. Its first changed result establishes the baseline; match and exit_code=0 require a successful command.",
      "required": ["command", "trigger"],
      "properties": {
        "machine": {"type": "string", "description": "Optional; defaults to the calling Agent's computer. Registered id, display name or node UID."},
        "command": {"type": "string", "minLength": 1, "maxLength": 4096},
        "interval_s": {"type": "integer", "minimum": 60, "maximum": 2592000, "description": "Defaults to 300."},
        "timeout_s": {"type": "integer", "minimum": 1, "maximum": 120, "description": "Defaults to 30."},
        "max_wait_s": {"type": "integer", "minimum": -1, "maximum": 2592000, "description": "<until (0=4h,-1=off)"},
        "stall_after_s": {"type": "integer", "minimum": -1, "maximum": 2592000, "description": "unchanged wake (0=90m,-1=off)"},
        "trigger": {"type": "string", "enum": ["exit_code", "changed", "match", "match_any", "match_regex"]},
        "exit_code": {"type": "integer", "enum": [0, 1], "description": "For exit_code; defaults to 0. Other exit statuses are execution failures."},
        "match": {"type": "string", "minLength": 1, "maxLength": 2048, "description": "{{template "shared/watch_match" .}}"},
        "match_any": {"type":"array","minItems":1,"maxItems":32,"items":{"type":"string","minLength":1,"maxLength":2048},"description":"Any literal substring"},
        "match_regex": {"type":"string","minLength":1,"maxLength":2048,"description":"Go RE2; output <= 1 MiB"}
      },
      "additionalProperties": false
    },
    "url": {"type": "string", "description": "PR/MR URL for pr_event."},
    "pr_event": {"type": "string", "enum": ["merged", "terminal", "terminal_or_review"], "description": "Required with url. Support depends on the existing provider; terminal_or_review requires GitHub."},
    "deploy_contains": {
      "type": "object",
      "description": "Wait until the running local hub build contains a full commit. Only local_hub / nwverse/persona is accepted.",
      "required": ["environment", "repository", "commit"],
      "properties": {
        "environment": {"type": "string", "const": "local_hub"},
        "repository": {"type": "string", "const": "nwverse/persona"},
        "commit": {"type": "string", "minLength": 40, "maxLength": 40, "pattern": "^[0-9a-fA-F]{40}$"}
      },
      "additionalProperties": false
    }
  },
  "additionalProperties": false
}
```
