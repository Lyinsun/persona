// Package triagepace decides when the Inbox asks the triage model (the inbox.triage purpose) about an item again, so
// it asks less often without delaying what is aimed at the owner (docs/assistant/inbox.md "AI triage", Triage pacing).
//
//   - An item the model already sorted waits a cooldown (inbox.triage_cooldown_minutes, 10 by default) before new
//     activity is sorted again. A direct message, an @ of the owner or a message that names the owner or one of their
//     aliases is sorted at once. A group chat's FYI or noise without an @ of the owner keeps the item's grade by rule.
//   - The recheck of open "Needs you" items for being handled elsewhere runs every inbox.recheck_minutes (60 by
//     default), and asks the model only when what came after concerns the owner (inboxcontext.SettleConcernsOwner).
//   - Failed asks back off exponentially with a cap: the rule-tiered retries, and (with some jitter) the new items held
//     back from admission and the external routing events.
//
// Book is the memory of all three, in memory only: a restarted hub asks once more and starts again.
//
//persona:layer application
package triagepace
