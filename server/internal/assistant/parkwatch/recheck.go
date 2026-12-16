package parkwatch

import (
	"encoding/json"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

// RecheckAnswer renders the JSON receipt returned when a watch recheck is registered.
func RecheckAnswer(id string, until time.Time, state assistantwire.WaitRecheckState, instruction string) string {
	result, _ := json.Marshal(assistantwire.WaitRecheckReceipt{
		OK: true, TodoID: assistantwire.TaskID(id), Until: until.UTC(),
		State: state, WatchFallback: assistantwire.WatchFallbackApprovalRequired, Instruction: instruction,
	})
	return string(result)
}
