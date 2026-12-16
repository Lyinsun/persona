package askround

import (
	"context"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"slices"
	"strings"
	"time"
)

func Questions(ctx context.Context, a TodoRecord, st Recorder) []proto.Question {
	if len(a.QuestionDetails) > 0 {
		return a.QuestionDetails
	}
	if st != nil {
		rec, err := st.InteractionRecord(ctx, a.Interaction)
		if err == nil && rec != nil && rec.Status == "expired" && rec.Interaction.MachineID == string(a.MachineID) &&
			rec.Interaction.SessionID == string(a.SessionID) && len(rec.Interaction.Questions) == len(a.Questions) {
			matches := true
			for i, q := range rec.Interaction.Questions {
				matches = matches && strings.TrimSpace(q.Question) == a.Questions[i]
			}
			if matches {
				return rec.Interaction.Questions
			}
		}
	}
	var questions []proto.Question
	for _, q := range a.Questions {
		questions = append(questions, proto.Question{Question: q})
	}
	return questions
}

func ExpiredDeadline(a TodoRecord) (time.Time, string) {
	switch {
	case a.Deadline.IsZero():
		return time.Time{}, ""
	case !a.Reversible || !a.DueAt.IsZero():
		return a.Deadline, "never"
	case len(a.Recommends) > 0:
		return a.Deadline, "taken"
	default:
		return a.Deadline, ""
	}
}

func Snapshot(list []TodoRecord, loc *time.Location, limit int, open func(string) bool, clipLine func(string) string) []prompts.SnapshotAsked {
	var out []prompts.SnapshotAsked
	for _, a := range list {
		ok := open(string(a.TodoID))
		if !ok || !a.ClaimedAt.IsZero() || !a.AnsweredAt.IsZero() || !a.DroppedAt.IsZero() {
			continue // over, or its answer is on its way (the to-do closes once it went)
		}
		out = append(out, prompts.SnapshotAsked{TodoID: string(a.TodoID), Question: clipLine(strings.Join(a.Questions, " / ")),
			At: a.AskedAt.In(loc)})
	}
	slices.SortStableFunc(out, func(x, y prompts.SnapshotAsked) int { return x.At.Compare(y.At) })
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

func Prune(list []TodoRecord, now time.Time, keep time.Duration, limit int) []TodoRecord {
	list = slices.DeleteFunc(list, func(a TodoRecord) bool {
		return a.ClaimedAt.IsZero() && now.Sub(a.AskedAt) > keep
	})
	if n := len(list) - limit; n > 0 {
		slices.SortStableFunc(list, func(x, y TodoRecord) int {
			// Keep actively claimed records at the tail so cap eviction never drops an in-flight claim.
			xc, yc := !x.ClaimedAt.IsZero(), !y.ClaimedAt.IsZero()
			if xc != yc {
				if xc {
					return 1
				}
				return -1
			}
			return x.AskedAt.Compare(y.AskedAt)
		})
		drop := 0
		for drop < n && list[drop].ClaimedAt.IsZero() {
			drop++
		}
		if drop > 0 {
			list = slices.Delete(list, 0, drop)
		}
	}

	return list
}
func Recommend(a DeadlineArgs, i int, options []proto.QuestionOption) string {
	if i >= len(a.Questions) {
		return ""
	}
	rec := strings.TrimSpace(a.Questions[i].Recommend)
	if rec == "" || !slices.ContainsFunc(options, func(o proto.QuestionOption) bool { return strings.TrimSpace(o.Label) == rec }) {
		return ""
	}
	return rec
}

func KeepDecision(ix *proto.Interaction, a DeadlineArgs, d Deadline) {
	if !d.At.IsZero() {
		at := d.At.UTC()
		ix.Deadline = &at
	}
	if a.Reversible.Known() {
		r := a.Reversible.Bool()
		ix.Reversible = &r
	}
}

func ExpiredResult(id, title string, d Deadline, now time.Time, loc *time.Location, slack time.Duration, due func(time.Time) []prompts.AskTodoChoice, logDone func()) string {
	moved := prompts.QuestionMovedToTodo{TodoID: id, Title: title}
	if d.At.IsZero() {
		return prompts.RenderQuestionMovedToTodo(moved)
	}
	if now.Add(slack).Before(d.At) { // the card's wait ended first: the sweep takes it at the deadline
		if d.Reversible {
			moved.DefaultAt = d.At.In(loc).Format("01-02 15:04")
		}
		return prompts.RenderQuestionMovedToTodo(moved)
	}
	// The card waited until the deadline (it may end a moment before it).
	choices := due(MaxTime(now, d.At))
	if choices == nil {
		moved.Overdue = !d.Reversible
		return prompts.RenderQuestionMovedToTodo(moved)
	}
	q := prompts.QuestionDefaulted{Deadline: d.At.In(loc).Format("01-02 15:04"), TodoID: id}
	for _, c := range choices {
		q.Choices = append(q.Choices, prompts.AskTodoChoice{Question: c.Question, Choice: c.Choice})
	}
	logDone()
	return prompts.RenderQuestionDefaulted(q)
}

func ExpiredResolution(ix proto.Interaction, r proto.Resolution, fleet bool, now time.Time) bool {
	if !r.Dismiss || r.Cancel || len(r.Answers) > 0 || r.AnsweredBy != "" {
		return false
	}
	if r.Reason == proto.DismissedExpired {
		return true
	}
	return r.Reason == "" && !fleet && !now.Before(ix.ExpiresAt)
}
