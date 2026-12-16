package node

import (
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/modelretry"
	"github.com/nwverse/persona/server/internal/node/agypromptnotice"
	"github.com/nwverse/persona/server/internal/nodeclient"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/transcript"
)

// A companion snapshot can advance for a delivery marker while retaining the previous words.
type agyPreview struct {
	text string
	at   time.Time
}

// nextAgyPreviews remembers when the text last changed, only for rows still in this snapshot.
func nextAgyPreviews(previous map[string]agyPreview, rows []proto.Session) map[string]agyPreview {
	current := make(map[string]agyPreview, len(rows))
	for i := range rows {
		row := &rows[i]
		if row.LastText == "" {
			continue
		}
		preview := agyPreview{row.LastText, row.UpdatedAt}
		if old := previous[row.SessionID]; old.text == preview.text && old.at.Before(preview.at) {
			preview.at = old.at
		}
		current[row.SessionID] = preview
	}
	return current
}

type agyTurnEvidence struct {
	inputDigest  string
	inputAt      time.Time
	inputSeq     int
	lastSeq      int
	replyAt      time.Time
	lastTextAt   time.Time
	finalSeq     int
	cancelledSeq int
	lastText     string
	// activity / activityAt / activityWords: the newest landed tool call no assistant text or new prompt came after
	// (transcript.Activity's wording and transcript.ActivityWords' quoted words), for the row's step-level progress
	// while a terminal agy writes its reply (#26900). Bounded where they are read, so a long call costs a line.
	activity           string
	activityAt         time.Time
	activityWords      string
	turnError          string
	turnErrorKind      string
	turnErrorCode      string
	turnErrorResetsAt  *time.Time
	turnErrorAfterWork bool
	turnErrorResumes   bool
}

func classifyAgyTurnErrorKind(text string) string {
	if assistantwire.UsageLimitText(text) {
		return proto.TurnErrorUsageLimit
	}
	switch kind, _ := proto.CLIErrorKind(text); kind {
	case proto.CLIErrorQuota:
		return proto.TurnErrorUsageLimit
	case proto.CLIErrorSignedOut:
		return proto.TurnErrorUser
	}
	switch {
	case modelretry.Temporary(text):
		return proto.TurnErrorTransient
	case assistantwire.UserTurnErrorText(text):
		return proto.TurnErrorUser
	case modelretry.Permanent(text):
		lower := strings.ToLower(text)
		if strings.Contains(lower, "usage limit") || strings.Contains(lower, "usage_limit") ||
			strings.Contains(lower, "quota_exhausted") || strings.Contains(lower, "insufficient_quota") {
			return proto.TurnErrorUsageLimit
		}
		return proto.TurnErrorUser
	default:
		return ""
	}
}

// summarizeAgyTurn uses the same explicit inputs, visible assistant text, and trailing error steps as the pane history.
// It also keeps the newest landed tool call the row shows as its activity, in transcript.Activity's wording.
func summarizeAgyTurn(steps []agyStep) agyTurnEvidence {
	steps = agyPrepareInputs(steps, nil)
	var input, reply, final, turnErrStep, promptErrStep *agyStep
	var afterWork, turnErrAfterWork, inCompactTurn bool
	var cancelledSeq int
	var out agyTurnEvidence
	// activity is the newest tool call no assistant text or new prompt came after (as transcript.trackActivity keeps
	// LastTool): a reported step lands within the list's next pass, without any polling of its own. Only the call
	// that survives is decoded and worded, once, so a long transcript costs no more than the evidence beside it.
	var actStep *agyStep
	var actCall *agyToolCall
	clearActivity := func() { actStep, actCall = nil, nil }
	for i := range steps {
		step := &steps[i]
		out.lastSeq = step.seq
		switch step.Type {
		case "USER_INPUT":
			// A system wake or a new input invalidates earlier terminal turn evidence.
			// A standalone /compact command keeps the prior reply preview intact, including if agy emits a
			// post-checkpoint PLANNER_RESPONSE inside the /compact turn.
			text := agyUserText(step.Content)
			explicit := step.Source == "" || step.Source == "USER_EXPLICIT"
			if explicit && step.Steered && !isAgyCompactCommand(text) {
				if step.PromptNotice != nil && step.PromptNotice.Err() != nil && strings.TrimSpace(step.PromptNotice.Err().TurnError()) != "" {
					promptErrStep = step
				}
				continue
			}
			if explicit && isAgyCompactCommand(text) {
				inCompactTurn = true
				input, final, turnErrStep, promptErrStep, cancelledSeq = step, nil, nil, nil, 0
				afterWork, turnErrAfterWork = false, false
				clearActivity()
				continue
			}
			inCompactTurn = false
			input, reply, final, turnErrStep, promptErrStep, cancelledSeq = nil, nil, nil, nil, nil, 0
			afterWork, turnErrAfterWork = false, false
			clearActivity()
			if explicit {
				input = step
				if step.PromptNotice != nil && step.PromptNotice.Err() != nil && strings.TrimSpace(step.PromptNotice.Err().TurnError()) != "" {
					promptErrStep = step
				}
			}
		case "PLANNER_RESPONSE":
			final, turnErrStep, turnErrAfterWork, cancelledSeq = nil, nil, false, 0
			if failure := agypromptnotice.PlannerFailure(step.Status, step.Error, step.Content); failure.Kind() != "" {
				clearActivity()
				if failure.Kind() == agypromptnotice.FailureError {
					turnErrStep, turnErrAfterWork = step, afterWork
				} else {
					cancelledSeq = step.seq
				}
				continue
			}
			if strings.TrimSpace(step.Content) != "" {
				if !inCompactTurn {
					reply = step
				}
				afterWork = true
				clearActivity() // the reply's words came after the tool call
				if !inCompactTurn && step.Status == "DONE" && len(step.ToolCalls) == 0 {
					final = step
				}
			}
			if len(step.ToolCalls) != 0 {
				afterWork = true
			}
			for _, call := range step.ToolCalls {
				if call == nil {
					continue
				}
				actStep, actCall = step, call
			}
		case "GENERIC":
			final, cancelledSeq = nil, 0
			afterWork = true
		case "ERROR_MESSAGE":
			final = nil
			clearActivity()
			if isAgyCancelledErrorStep(*step) || isAgyInterruptedStep(*step) {
				cancelledSeq = step.seq
				continue
			}
			turnErrStep = step
			turnErrAfterWork = afterWork
		case "SYSTEM_MESSAGE":
			final = nil
		case "CHECKPOINT":
			if final != nil {
				inCompactTurn = true
			}
			final = nil
		}
	}
	if actCall != nil {
		actName, actArgs := agyToolInput(actCall.Name, actCall.Args, slices.Contains(actStep.TruncatedFields, "tool_calls"))
		out.activity, out.activityWords = transcript.ActivityWords(actName, actArgs)
		out.activityAt, _ = time.Parse(time.RFC3339Nano, actStep.CreatedAt)
	}
	if reply != nil {
		out.lastText = snippet(agyAssistantText(reply.Content))
		out.lastTextAt, _ = time.Parse(time.RFC3339Nano, reply.CreatedAt)
		if edited, err := time.Parse(time.RFC3339Nano, reply.UpdatedAt); err == nil && edited.After(out.lastTextAt) {
			out.lastTextAt = edited
		}
	}
	if turnErrStep == nil && promptErrStep != nil {
		e := promptErrStep.PromptNotice.Err()
		turnErrStep = &agyStep{Error: e.TurnError(), TurnError: &agyStepTurnError{TurnError: e.TurnError(),
			TurnErrorKind: e.TurnErrorKind(), TurnErrorCode: e.TurnErrorCode(), TurnErrorResetsAt: e.TurnErrorResetsAt(),
			TurnErrorAfterWork: e.TurnErrorAfterWork(), TurnErrorResumes: e.TurnErrorResumes()}}
		turnErrAfterWork = afterWork
	}
	if turnErrStep != nil {
		out.noteTurnError(turnErrStep, turnErrAfterWork)
	}
	if input != nil && input.Index != nil {
		out.inputAt, _ = time.Parse(time.RFC3339Nano, input.CreatedAt)
		out.inputDigest = nodeclient.AgyPromptDigest(agyUserText(input.Content))
		out.inputSeq = input.seq
	}
	if final != nil && final.Index != nil && out.lastText != "" {
		out.replyAt, _ = time.Parse(time.RFC3339Nano, final.CreatedAt)
		out.finalSeq = final.seq
	}
	out.cancelledSeq = cancelledSeq
	return out
}

// noteTurnError takes step, the error step that ended the turn, as the turn's error; afterWork: the turn worked (replied
// or called a tool) before it.
func (out *agyTurnEvidence) noteTurnError(step *agyStep, afterWork bool) {
	text := strings.TrimSpace(step.Error)
	if text == "" {
		text = strings.TrimSpace(step.Content)
	}
	if step.TurnError != nil && strings.TrimSpace(step.TurnError.TurnError) != "" {
		text = strings.TrimSpace(step.TurnError.TurnError)
	}
	if text == "" {
		text = "Error"
	}
	out.turnError = text
	out.turnErrorAfterWork = afterWork
	if step.TurnError != nil {
		out.turnErrorKind = strings.TrimSpace(step.TurnError.TurnErrorKind)
		out.turnErrorCode = strings.TrimSpace(step.TurnError.TurnErrorCode)
		if step.TurnError.TurnErrorAfterWork {
			out.turnErrorAfterWork = true
		}
		out.turnErrorResumes = step.TurnError.TurnErrorResumes
		if ts, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(step.TurnError.TurnErrorResetsAt)); err == nil {
			out.turnErrorResetsAt = &ts
		}
	}
	if out.turnErrorKind == "" {
		out.turnErrorKind = classifyAgyTurnErrorKind(text)
	}
	if out.turnErrorCode == "" && assistantwire.InlineMediaBudgetErrorText(text) {
		out.turnErrorKind, out.turnErrorCode = proto.TurnErrorUser, proto.TurnErrorMediaBudgetExceeded
	}
	if out.turnErrorCode == "" && out.turnErrorKind == proto.TurnErrorTransient && modelretry.CapacityUnavailable(text) {
		out.turnErrorCode = proto.TurnErrorCapacityUnavailable
	}
}

// withScreenError is the turn with step, an error Antigravity showed only on its screen (agyscreenerror.go), as its
// last step: a turn whose input is still the transcript's last step ends on it as on an exported error step, without
// work. Any other turn is as it was.
func (out agyTurnEvidence) withScreenError(step agyStep) agyTurnEvidence {
	if out.inputSeq == 0 || out.lastSeq != out.inputSeq || step.seq <= out.inputSeq || step.seq-out.inputSeq > agyScreenErrorGap || out.turnError != "" {
		return out
	}
	out.lastSeq = step.seq
	out.noteTurnError(&step, false)
	return out
}

// applyAgyActivity puts the newest landed tool call on the row as its activity, as putActivity does for a Claude
// transcript's row: the line is transcript.Activity's wording (a tool name and a few bounded words, never a command's
// output), and ActivityOriginal the words it quotes (#26900). The machine's live replies switch covers it: off, the row
// says no step, as before the switch existed.
func (n *Node) applyAgyActivity(s *proto.Session, turn agyTurnEvidence) {
	if n.live.agyOff.Load() {
		s.Activity, s.ActivityAt = "", nil
		s.SetActivityParts("", "")
		return
	}
	s.Activity, s.ActivityAt = turn.activity, nil
	if s.Activity == "" {
		s.SetActivityParts("", "")
		return
	}
	if !turn.activityAt.IsZero() {
		at := turn.activityAt.UTC()
		s.ActivityAt = &at
	}
	s.SetActivityParts(transcript.ActivityParts(turn.activity, turn.activityWords))
}

// applyAgyTurnEvidence annotates the engine state for readers. The engine still supplies the control state.
func (n *Node) applyAgyTurnEvidence(s *proto.Session, conversation string, turn agyTurnEvidence) {
	if conversation == "" || n.agyConversation(s.SessionID, s.PaneID) != conversation {
		return
	}
	s.LastText = turn.lastText
	n.applyAgyActivity(s, turn)
	if s.Status != proto.StatusWorking && (turn.turnError != "" || turn.turnErrorKind != "") {
		s.TurnError = firstNonEmpty(s.TurnError, turn.turnError)
		s.TurnErrorKind = firstNonEmpty(s.TurnErrorKind, turn.turnErrorKind)
		s.TurnErrorCode = firstNonEmpty(s.TurnErrorCode, turn.turnErrorCode)
		if s.TurnErrorResetsAt == nil && turn.turnErrorResetsAt != nil {
			t := *turn.turnErrorResetsAt
			s.TurnErrorResetsAt = &t
		}
		s.TurnErrorAfterWork = s.TurnErrorAfterWork || turn.turnErrorAfterWork
		s.TurnErrorResumes = s.TurnErrorResumes || turn.turnErrorResumes
	}
	n.mu.Lock()
	report := n.agyReports[s.PaneID]
	n.mu.Unlock()
	if report.conversation != conversation || turn.inputDigest == "" || report.promptDigest != turn.inputDigest ||
		turn.inputSeq == 0 || turn.inputAt.IsZero() || turn.inputAt.After(report.at) ||
		report.invocationSteps < turn.inputSeq || report.invocationSteps > turn.lastSeq {
		return
	}
	switch s.Status {
	case proto.StatusWorking:
		s.NativeTurnVerified = report.event == "PreInvocation" && turn.finalSeq <= report.invocationSteps && turn.cancelledSeq <= report.invocationSteps
	case proto.StatusDone:
		s.NativeTurnVerified = report.event == "Stop" && report.settled && turn.finalSeq > report.invocationSteps &&
			!turn.replyAt.IsZero() && !turn.replyAt.After(report.at)
	}
}
