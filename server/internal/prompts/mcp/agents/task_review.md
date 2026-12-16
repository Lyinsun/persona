Review tasks. Use evidence.wake_on for replies. Rules: persona-work references/task-review.md.{{template "shared/proposal_follow_up" .}}{{template "shared/mcp_language" .}}

```json
{
  "type": "object",
  "required": ["todo_id", "verdict"],
  "properties": {
    "links": {
      "type": "array",
      "maxItems": 4,
      "items": {
        "type": "object",
        "required": [
          "label",
          "url"
        ],
        "properties": {
          "label": {
            "type": "string"
          },
          "url": {
            "type": "string",
            "description": "A public http(s) URL, or an absolute .md/.markdown/.txt report path (or file:// URL) strictly inside the manager scratch directory, the configured artifact root or the owner .scratch directory. The hub copies such a report into task-private storage and turns it into a rendered report page; out-of-root, missing or unsupported paths are rejected instead of dropped."
          }
        }
      }
    },
    "todo_id": {
      "type": "string"
    },
    "verdict": {
      "type": "string",
      "enum": ["accepted", "rework", "needs_user", "parked", "cancelled", "findings"]
    },
    "owner_cancel_decision_id": {
      "type":"string"
    },
    "findings_review": {
      "type": "object",
      "required": ["version"],
      "properties": {
        "version": {"type":"integer","minimum":1},
        "dispositions": {
          "type":"array",
          "items": {
            "type":"object",
            "required":["id"],
            "properties": {
              "id":{"type":"string"},
              "follow_up_todo_id":{"type":"string"},
              "follow_up_todo_ids":{"type":"array","items":{"type":"string"}},
              "needs_user_todo_id":{"type":"string"},
              "wait_target":{"type":"string"},
              "done_evidence":{"type":"string"},
              "owner_drop_decision_id":{"type":"string"}
            }
          }
        }
      }
    },
    "rework_kind": {
      "type": "string",
      "enum": ["external_input", "substantive_new", "repeated_error", "low_roi_edge"]
    },
    "quality_defect": {
      "type": "boolean",
      "description": "For substantive_new: unmet existing criterion or worker-caused defect."
    },
    "checks": {
      "type": "array",
      "items": {
        "type": "object",
        "required": ["met"],
        "properties": {
          "criterion": {"type": "string", "description": "exact text or unique prefix…"},
          "index": {"type": "integer", "minimum": 1, "description": "done_when, 1-based"},
          "met": {"type": "boolean"},
          "evidence": {"type": "string"},
          "artifacts": {"type":"array","maxItems":8,"items":{"type":"object","required":["kind"],"properties":{"kind":{"type":"string","enum":["pr","file","image","url","deploy"]},"url":{"type":"string"},"machine_id":{"type":"string"},"path":{"type":"string"},"label":{"type":"string"},"head_oid":{"type":"string"},"build":{"type":"string"}}}}
        }
      }
    },
    "note": {
      "type": "string",
      "description": "{{if eq .Lang "en"}}Rework instructions in English; else note{{else if eq .Lang `ja`}}rework は日本語の指示、他はメモ{{else}}Rework instructions in Chinese; else note{{end}}"
    },
    "outcome": {
      "type": "string",
      "enum": ["done", "cannot"]
    },
    "headline": {
      "type": "string",
      "maxLength": 120
    },
    "reason": {
      "type": "string",
      "description": "one sentence"
    },
    "evidence_detail": {
      "type": "string",
      "maxLength": 2000
    },
    "visual_evidence": {
      "type": "object",
      "properties": {
        "screenshots": {"type": "array", "maxItems": 4, "items": {"type": "object"}},
        "metrics": {"type": "array", "maxItems": 8, "items": {"type": "object"}},
        "links": {"type": "array", "maxItems": 4, "items": {"type": "object"}}
      }
    },
    "waiting_on": {
      "type": "string",
      "enum": ["someone_else", "external_event", "date"],
      "description": "parked (req); someone_else: prefer wake_on"
    },
    "until": {
      "type": "string",
      "description": "Up to 14 days. For a later date use waiting_on=date and evidence.target with the owner decision ID matching the RFC3339 date."
    },
    "recheck_url_if_approval_required": {
      "type": "string",
      "description": "job URL; set until"
    },
    "link": {
      "type": "string"
    },
    "recommend": {
      "type": "string"
    },
    "prior_decision": {
      "type": "string",
      "description": "prior owner decision/date or none"
    },
    "new_context": {
      "type": "string",
      "description": "what changed since prior decision"
    },
    "why_owner": {
      "type": "string",
      "enum": ["irreversible", "visible_to_others", "priority", "acceptance", "only_owner_knows"]
    },
    "options": {
      "type": "array",
      "minItems": 2,
      "maxItems": 4,
      "items": {
        "type": "object",
        "required": ["label", "leads_to"],
        "properties": {
          "label": {"type": "string"},
          "leads_to": {"type": "string", "maxLength": 80},
          "grants_execute": {"type": "boolean", "description": "choice allows default writes."},
          "follow_up_message": {
            "type": "object",
            "required": ["channel", "identity", "target", "text"],
            "properties": {
              "channel": {"type": "string", "enum": ["larkcli"]},
              "identity": {"type": "string", "enum": ["bot"]},
              "target": {"type": "string"},
              "text": {"type": "string"}
            }
          }
        }
      },
      "description": "recommended first"
    },
    "cost_of_waiting": {
      "type": "string",
      "maxLength": 80
    },
    "question_quote": {
      "type": "string"
    },
    "can_wait": {
      "type": "boolean",
      "description": "defer to briefing"
    },
    "deadline": {
      "type": "string",
      "description": "needs reversible"
    },
    "also_done": {
      "type": "array",
      "maxItems": 6,
      "items": {"type": "string"}
    },
    "withdraw_needs_user": {
      "type": "boolean",
      "description": "close silently"
    },
    "delivery_review_key": { "type":"string", "description":"changed-delivery key" },
    "user_check": {
      "type": "boolean",
      "description": "owner Pass"
    },
    "deferred_scope": {
      "type": "string",
      "maxLength": 600,
      "description": "accepted only"
    },
    "follow_up_todo_id": { "type": "string" },
    "follow_up_mode": {
      "type": "string",
      "enum": ["done", "fix_now", "decide", "scheduled", "dropped"]
    },
    {{if .CoveredByTask}}"covered_by_todo_id": {
      "type": "string",
      "description": "Optional: the id of another open task that is already actively carrying the remaining work. Use with accepted (name the target in note) or parked. The source is recorded as covered by that task, no postponement card is sent, and you are woken for a look-back when the covering task closes or is cancelled. The target must exist, be open and differ from this task."
    },{{end}}
    "reversible": {
      "type": "boolean"
    },
    "evidence": {
      "type": "object",
      "required": ["kind", "next_actor"],
      "properties": {
        "kind": {
          "type": "string",
          "enum": ["person_reply", "merge_review", "external_event", "date", "watch"]
        },
        "target": {"type": "string", "maxLength": 200},
        "wake": {"type": "string", "maxLength": 600},
        "next_actor": {"type": "string", "enum": ["external", "internal", "owner"], "description": "owner: card ID or needs_user"},
        "url": {"type": "string", "maxLength": 2000},
        "interaction_id": {"type": "string", "maxLength": 200},
        "pr_event": {
          "type": "string",
          "enum": ["merged", "terminal", "terminal_or_review"]
        },
        "watch": {
          "type": "object",
          "required": ["machine", "command", "trigger"],
          "properties": {
            "machine": {"type": "string"},
            "command": {"type": "string", "maxLength": 4096},
            "interval_s": {"type": "integer", "minimum": 60, "default": 300},
            "timeout_s": {"type": "integer", "minimum": 1, "maximum": 120, "default": 30},
            "max_wait_s": {"type": "integer", "minimum": -1, "maximum": 2592000, "description": "Independent stall bound shorter than until: wake the supervisor if the wait lasts this long even without a hit. 0 uses the hub default (4h); -1 disables. Use it when a job may stay running for hours with unchanged output."},
            "stall_after_s": {"type": "integer", "minimum": -1, "maximum": 2592000, "description": "Wake early when successive readings have the same output hash for this long. 0 uses the hub default (90m); -1 disables."},
            "trigger": {"type": "string", "enum": ["exit_code", "changed", "match", "match_any", "match_regex"]},
            "exit_code": {"type": "integer", "enum": [0, 1]},
            "match": {"type": "string", "maxLength": 2048, "description": "{{template "shared/watch_match" .}}"},
            "match_any": {"type":"array","items":{"type":"string"}},
            "match_regex": {"type":"string","description":"Go RE2"}
          },
          "description": "read-only check"
        },
        "deploy_contains": {
          "type": "object",
          "required": ["environment", "repository", "commit"],
          "properties": {
            "environment": {"type": "string", "enum": ["local_hub"]},
            "repository": {"type": "string", "enum": ["nwverse/persona"]},
            "commit": {"type": "string", "pattern": "^[0-9a-fA-F]{40}$"}
          }
        },
        "contact": {
          "type": "object",
          "required": ["channel", "url", "sender", "sent_at", "request", "status"],
          "properties": {
            "channel": {"type": "string", "maxLength": 100},
            "url": {"type": "string", "maxLength": 2000},
            "sender": {"type": "string", "maxLength": 200},
            "sent_at": {"type": "string", "format": "date-time"},
            "request": {"type": "string", "maxLength": 600},
            "status": {"type": "string", "enum": ["sent"]}
          }
        },
        "ready": {"type": "boolean", "enum": [true], "description": "PR ready"},
        "wake_on": {
          "type": "object",
          "required": ["source", "chat"],
          "properties": {
            "source": {"type": "string", "enum": ["lark", "larkx", "larkcli", "whatsapp"]},
            "chat": {"type": "string"},
            "thread": {"type": "string"},
            "from": {"type": "array", "items": {"type": "string"}}
          },
          "description": "reply wake; from req in groups"
        },
        "reply": {
          "type": "object",
          "required": ["source", "brand", "app_id", "account_open_id", "person_open_id", "chat_id", "thread_id", "request_message_id"],
          "properties": {
            "source": {"type": "string", "enum": ["larkcli"]},
            "brand": {"type": "string", "enum": ["feishu", "lark"]},
            "app_id": {"type": "string"},
            "account_open_id": {"type": "string"},
            "person_open_id": {"type": "string"},
            "chat_id": {"type": "string"},
            "thread_id": {"type": "string"},
            "request_message_id": {"type": "string"}
          },
          "description": "exact lark-cli ids"
        }
      },
      "description": "watch, wake_on"
    }
  }
}
```
