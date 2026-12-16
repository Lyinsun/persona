package conversationhistory

import (
	"errors"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/rpc"
)

// Read failure classes decide whether a background transcript read can ever succeed without the conversation
// changing. Transport failures stay on the ordinary retry path; a visibility refusal gets a bounded backoff so a
// retired segment is not read and logged every minute.
const (
	ReadFailureTransient = iota
	ReadFailureMissing
	ReadFailurePermanent
)

const (
	permanentReadFirstRetry = 5 * time.Minute
	permanentReadMaxRetry   = 6 * time.Hour
	permanentReadLogEvery   = time.Hour
)

// refusalCoder is implemented by the manager's logical-segment refusal. The RPC error it wraps carries only the
// public bad-request code, so the specific reason would otherwise be lost in-process.
type refusalCoder interface {
	RefusalCode() string
}

// ClassifyReadFailure separates a missing transcript, a deterministic logical-segment refusal and a machine another
// manager owns from offline, timeout, history-changed and other transient failures. key identifies the refusal class
// for log throttling.
func ClassifyReadFailure(err error) (class int, key string) {
	if errors.Is(err, assistantwire.ErrNoDevice) {
		return ReadFailurePermanent, assistantwire.CodeNoDevice
	}
	var refusal refusalCoder
	if errors.As(err, &refusal) {
		switch refusal.RefusalCode() {
		case "private_segment", "retired", devicewire.RefusalOtherManager:
			return ReadFailurePermanent, refusal.RefusalCode()
		}
	}
	var re *rpc.Error
	if errors.As(err, &re) {
		switch re.Code {
		case "not_found":
			return ReadFailureMissing, "missing"
		case "private_segment", "retired", assistantwire.CodeNoDevice:
			return ReadFailurePermanent, re.Code
		}
	}
	return ReadFailureTransient, ""
}

// PermanentReadRetryAfter doubles the previous permanent-refusal wait up to a fixed ceiling. A transient failure
// passes zero and starts at the first interval.
func PermanentReadRetryAfter(previous time.Duration) time.Duration {
	if previous < permanentReadFirstRetry {
		return permanentReadFirstRetry
	}
	if previous >= permanentReadMaxRetry/2 {
		return permanentReadMaxRetry
	}
	return min(previous*2, permanentReadMaxRetry)
}

// PermanentReadLogDue allows the first refusal and then at most one log per key and interval, including when the
// same refusal is observed again after a successful backoff.
func PermanentReadLogDue(last, now time.Time) bool {
	return last.IsZero() || now.Sub(last) >= permanentReadLogEvery
}
