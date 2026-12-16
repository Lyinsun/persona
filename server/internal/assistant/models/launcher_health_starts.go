package models

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/assistant/startfailure"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// The app's own starts count for launcher health too (#1642, docs/server/launcher-health.md): the hub says how one
// the node ran before answering went (StartEnded), and one answered at once ("New Agent" with async: the node starts
// it after) is followed in its machine's session list, from starting to started or failed.

// startFollowFor is how long a start seen starting is followed, and a failed one remembered as counted: longer than a
// start takes (node's startWait) and than the node lists a failed one (startFailedFor).
const startFollowFor = 20 * time.Minute

// startWatch is a start answered at once that the manager saw starting.
type startWatch struct {
	launcher string
	seen     time.Time
}

// countedStart is a failed start already counted, as kept with the records: when, by this manager's clock.
type countedStart struct {
	Machine string    `json:"machine"`
	Session string    `json:"session"`
	At      time.Time `json:"at"`
}

// StartEnded: an app's start the node ran before answering went as r says (the hub's POST /api/v1/sessions). A
// session it made in Claude's desktop app is named in the background (agentnaming/desktop_start_naming.go).
func (c *Component) StartEnded(ctx context.Context, r assistantwire.StartEnded) {
	if r.OK && r.Started != nil {
		c.host.NameDesktopStart(r.MachineID, *r.Started)
	}
	launcher := cmp.Or(r.Launcher, "claude")
	if r.OK {
		c.RecordStartSuccess(ctx, r.MachineID, launcher)
		return
	}
	c.recordStartFailure(ctx, r.MachineID, launcher, r.Error, startfailure.ObserveAppStart(r))
}

// FollowStarts follows d's starts answered at once: one that was starting and is listed now without an error worked,
// one listed with start_error failed, counted once while the node lists it. Which ones were counted is kept with the
// records, so a restart does not count them again (a start that worked since would be marked broken anew); the
// failure's updated_at is not compared with anything, being the node's clock.
func (c *Component) FollowStarts(ctx context.Context, d assistantwire.DeviceSessions) {
	var worked []string
	var failed []*proto.Session
	now := time.Now()
	// started: whether each followed start's last row says it started (neither starting nor failed). Only followed
	// ones are looked up below, and the last row of a session id is the one that left it followed or not, so the
	// rest of the list is not copied.
	var started map[string]bool
	b := &c.health
	b.Mu.Lock()
	if b.Starting == nil {
		b.Starting = map[[2]string]startWatch{}
	}
	for i := range d.Sessions {
		sess := &d.Sessions[i]
		key := [2]string{d.MachineID, sess.SessionID}
		switch {
		case sess.Starting && sess.PendingSwitch != nil:
			// A running Agent moving to another launcher (node/launcher_switch.go), listed as starting meanwhile on the
			// launcher it moves to: not followed. The row listed after it may run on either launcher (back on its own
			// one when the new one did not come up: a start of the own launcher that worked, but not of the one this
			// row names), so it says nothing of the new launcher's starts; the switch's outcome goes to the message
			// that carried it out.
		case sess.Starting:
			if _, ok := b.Starting[key]; !ok {
				b.Starting[key] = startWatch{launcher: cmp.Or(sess.Launcher, "claude"), seen: now}
			}
		case sess.StartError != "" || sess.StartErrorCode != "":
			delete(b.Starting, key)
			if len(failed) == 0 {
				c.HealthLoadLocked(ctx) // what was counted before a restart
			}
			if b.Counted == nil {
				b.Counted = map[[2]string]time.Time{}
			}
			if _, done := b.Counted[key]; !done {
				b.Counted[key] = now
				failed = append(failed, sess)
			}
		}
		if _, followed := b.Starting[key]; followed {
			if started == nil {
				started = map[string]bool{}
			}
			started[sess.SessionID] = !sess.Starting // failed starts were removed above
		}
	}
	for key, w := range b.Starting {
		if key[0] != d.MachineID {
			continue
		}
		clean, listed := started[key[1]]
		switch {
		case listed && clean:
			worked = append(worked, w.launcher)
			delete(b.Starting, key)
		case now.Sub(w.seen) > startFollowFor:
			delete(b.Starting, key)
		}
	}
	for key, at := range b.Counted {
		if now.Sub(at) > startFollowFor {
			delete(b.Counted, key)
		}
	}
	if len(failed) > 0 {
		c.healthSaveLocked(ctx) // counted, even when the failure says nothing of the launcher (recordStartFailure)
	}
	b.Mu.Unlock()
	for _, l := range worked {
		c.RecordStartSuccess(ctx, d.MachineID, l)
	}
	for _, sess := range failed {
		c.recordStartFailure(ctx, d.MachineID, cmp.Or(sess.Launcher, "claude"), sess.StartError, startfailure.Observe(nil, sess, ""))
	}
}

// SessionStartErr is a failed start's error as the node answered it: coded when it was a refusal (node/starting.go).
func SessionStartErr(sess proto.Session) error {
	e := &rpc.Error{Code: sess.StartErrorCode, Message: sess.StartError}
	if len(sess.StartErrorArgs) > 0 {
		data := make(map[string]any, len(sess.StartErrorArgs))
		for k, v := range sess.StartErrorArgs {
			data[k] = v
		}
		e.Data, _ = json.Marshal(data)
	}
	return e
}

// CodedStartRefusal is err's code and text details when it is a coded refusal the hub words itself (apierr.Sentence): a
// failed task's error_code and error_args. Stalled starts also keep their code, with the node's existing message.
func CodedStartRefusal(err error) (string, map[string]string) {
	var re *rpc.Error
	if !errors.As(err, &re) || re.Code != proto.CodeAgentStartStalled && re.Code != proto.CodeCheckoutDirty && apierr.Sentence(i18n.Default, re.Code, nil) == "" {
		return "", nil
	}
	var data map[string]any
	_ = json.Unmarshal(re.Data, &data)
	args := map[string]string{}
	for k, v := range data {
		if str, ok := v.(string); ok && k != "delivered" {
			args[k] = str
		}
	}
	if len(args) == 0 {
		args = nil
	}
	return re.Code, args
}
