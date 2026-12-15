package truth

import (
	"sync/atomic"

	"github.com/nwverse/persona/server/internal/lazyre"
)

var unsupported atomic.Uint64
var ownerClaim = lazyre.New(`(?i)(waiting (?:on|for) (?:the )?(?:user|owner)|等(?:待)?用户|用户待确认|ユーザー待ち)\s*[:：]?\s*([^\n]*)`) // i18n-ignore: Match multilingual summary input verbatim.
var empty = lazyre.New(`(?i)^(none|无|なし|0)[.。 ]*$`)                                                                       // i18n-ignore: Match multilingual summary input verbatim.

// AuditSummary counts suspect segment summaries without logging their contents.
func (p Projection) AuditSummary(summary string, logf func(string, ...any)) {
	if logf == nil || !p.Complete() || len(p.cards) != 0 {
		return
	}
	for _, m := range ownerClaim.FindAllStringSubmatch(summary, -1) {
		if !empty.MatchString(m[2]) {
			logf("event=unsupported_owner_wait source=segment_summary mode=shadow count=%d", unsupported.Add(1))
			return
		}
	}
}
