package watchstall

import (
	"time"

	"github.com/nwverse/persona/server/internal/db"
)

// EvaluateWatch is the admission-aware entry point for one parked command watch. The root extracts
// the neutral facts from its Todo/Supervision; the component owns the stopped/kind/watch and
// observation gates plus the until exemption. Scalar arguments avoid an exported record the domain
// ratchet would count.
func EvaluateWatch(cfg Settings, stopped bool, kind string, watch *db.ParkWatchCondition,
	observation *db.ParkWatchObservation, parkAt, until, now time.Time) (Case, bool) {
	if stopped || kind != "watch" || watch == nil || observation == nil {
		return Case{}, false
	}
	return Evaluate(cfg, parkAt, until, *watch, observation, now)
}
