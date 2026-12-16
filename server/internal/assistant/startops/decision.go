package startops

import (
	"context"

	"github.com/nwverse/persona/server/internal/assistant/callerror"
	"github.com/nwverse/persona/server/internal/assistant/startfailure"
)

// Delivery describes one dispatch, independently of why it failed. Missing
// evidence (the zero value) never authorizes another start.
type Delivery struct{ id uint8 }

func MayHaveExecuted() Delivery { return Delivery{} }
func NotSent() Delivery         { return Delivery{1} }
func Accepted() Delivery        { return Delivery{2} }
func SiteRetained() Delivery    { return Delivery{3} }
func Terminal() Delivery        { return Delivery{4} }

type decision struct{ name string }

var (
	retry   = decision{"retry within budget"}
	correct = decision{"correct request or target"}
	wait    = decision{"wait or request a switch"}
	stop    = decision{"stop"}
	observe = decision{"observe original attempt"}
	query   = decision{"check original receipt"}
	retain  = decision{"preserve start site"}
	replay  = decision{"replay result"}
)

// Only a proven pre-start refusal lets the cause influence a new dispatch.
// A retained tab keeps its diagnostics and its own recovery path.
func decide(d Delivery, f startfailure.Fact) decision {
	switch d {
	case Accepted():
		return observe
	case SiteRetained():
		return retain
	case Terminal():
		return replay
	case NotSent():
		var duration startfailure.Persistence
		f.Accept(func(_ startfailure.Kind, _ startfailure.Scope, p startfailure.Persistence,
			_ startfailure.EvidenceLevel, _ startfailure.Command, _ startfailure.CommandProblem) {
			duration = p
		})
		switch {
		case duration == startfailure.Transient():
			return retry
		case duration == startfailure.UntilReset(), f.Is(startfailure.KindQuotaExhausted()),
			f.Is(startfailure.KindTimeout()), f.Is(startfailure.KindAgyStartTimeout()), f.Is(startfailure.KindEngineUnavailable()):
			return wait
		case duration == startfailure.Persistent(), f.Is(startfailure.KindRequestRejected()),
			f.Is(startfailure.KindDirectoryMissing()), f.Is(startfailure.KindStartLineRejected()):
			return correct
		default:
			return stop
		}
	default:
		return query
	}
}

func dispatchDecision(err error) decision {
	if err == nil {
		return decide(Terminal(), startfailure.Fact{})
	}
	f := startfailure.Classify(startfailure.Observe(err, nil, ""))
	d := MayHaveExecuted()
	switch delivered := callerror.Delivered(err); {
	case delivered == "yes":
		d = Accepted()
	case delivered != "" && delivered != "none":
		d = MayHaveExecuted()
	case f.RetainsStartSite():
		d = SiteRetained()
	case callerror.StartNotSent(err):
		d = NotSent()
	}
	return decide(d, f)
}

type attemptKey struct{}

// Attempt carries the synchronous dispatch decision to the HTTP receipt.
// Its zero value has not reached assistant.send. A later bookkeeping error
// must never turn a successful send into a retryable preparation failure.
type Attempt struct{ result decision }

// Track scopes a receipt to one invocation of the app's start handler.
func Track(ctx context.Context) (context.Context, *Attempt) {
	a := &Attempt{}
	return context.WithValue(ctx, attemptKey{}, a), a
}

func (a *Attempt) failureDecision(err error) decision {
	switch a.result {
	case decision{}: // preparation or validation failed before assistant.send
		return decide(NotSent(), startfailure.Classify(startfailure.Observe(err, nil, "")))
	case replay: // no usable session id or a local failure after the call
		return decide(MayHaveExecuted(), startfailure.Fact{})
	default:
		return a.result
	}
}

// Dispatch owns the one compatibility correction for a default profile.
// Keep the original context, operation id and every other launch constraint.
// Transient failures belong to the existing caller budget, never a loop here.
func Dispatch(ctx context.Context, params map[string]any, implicit bool, send func() error) error {
	err := send()
	result := dispatchDecision(err)
	if implicit && params["config_dir"] != nil && result == correct && callerror.ProfilePreflight(err) && ctx.Err() == nil {
		delete(params, "config_dir")
		err = send()
		result = dispatchDecision(err)
	}
	if a, ok := ctx.Value(attemptKey{}).(*Attempt); ok {
		a.result = result
	}
	return err
}
