package schedule

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

type lifecycleHost struct {
	*transientTestHost
	history http.HandlerFunc
}

func (h *lifecycleHost) Handle(pattern string, handler http.HandlerFunc) {
	if pattern == "GET /api/v1/assistant/runs" {
		h.history = handler
	}
}
func (h *lifecycleHost) RequestLang(*http.Request) i18n.Lang { return i18n.En }

func (h *lifecycleHost) readPhase(t *testing.T, want string) string {
	t.Helper()
	rr := httptest.NewRecorder()
	h.history(rr, httptest.NewRequest("GET", "/api/v1/assistant/runs?ref=job", nil))
	var result struct {
		Runs   []ScheduleRun `json:"runs"`
		States []ScheduleRun `json:"run_states"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	rows := result.Runs
	if want == "accepted" || want == "running" || want == "unconfirmed" {
		if len(result.Runs) > 0 {
			t.Fatalf("exposed %s to legacy readers", want)
		}
		rows = result.States
	}
	if len(rows) != 1 || string(rows[0].Phase) != want {
		t.Fatalf("want %s: %s", want, rr.Body.String())
	}
	if rows[0].SessionID != "chat-1" && rows[0].OriginSessionID != "chat-1" {
		t.Fatal("no conversation")
	}
	return rows[0].ID
}

func TestRunHistoryPhases(t *testing.T) {
	for _, tc := range []string{"success", "failure", "lost", "late", "late-error", "manual-restart", "interrupted", "waiting", "stale-error", "disconnect", "no-end", "lagging-input"} {
		t.Run(tc, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				sess := proto.Session{MachineID: "mac", SessionID: "chat-1", Assistant: true, Status: proto.StatusDone, State: proto.StateIdle}
				_, host, base := newTransientHarness(t, "job", ctx, sess)
				h := &lifecycleHost{transientTestHost: host}
				c := NewWithFeatures(h, nil, nil, h.PushRoutine)
				c.ScheduleRoutes()
				at := time.Now().UTC()
				task := Task{ID: "job", Title: "Example", Prompt: "Check", Repeat: RepeatOnce, Enabled: true, At: at, MachineID: "mac", SessionID: "chat-1"}
				if err := base.MemStore().PutSetting(ctx, TasksKey, []Task{task}); err != nil {
					t.Fatal(err)
				}
				var source *proto.MessageSource
				host.onSend = func(_ int, args map[string]any) error {
					source, _ = args["message_source"].(*proto.MessageSource)
					if tc == "lost" {
						return context.DeadlineExceeded
					}
					return nil
				}
				if tc == "manual-restart" {
					if _, err := c.RunTaskNow(ctx, task.ID, at); err != nil {
						t.Fatal(err)
					}
				} else {
					c.RunDue(ctx, at)
				}
				synctest.Wait()
				defer func() {
					if times, ids := host.sendRecords(); len(times) != 1 || len(ids) != 1 {
						t.Errorf("sends=%d, keys=%d", len(times), len(ids))
					}
				}()
				if tc == "lost" {
					<-time.After(2 * RunRetryDelay)
					synctest.Wait()
					h.readPhase(t, "unconfirmed")
					host.setItems(proto.Item{ID: "ask", Role: "user", Kind: proto.KindText, Text: "Check", Source: source},
						proto.Item{ID: "reply", Kind: proto.KindText, Role: "assistant", Text: "Result"},
						proto.Item{ID: "end", Kind: "turn_duration", Role: "assistant"})
					c.ReconcileRun(t.Context(), "mac", "chat-1")
					h.readPhase(t, "succeeded")
					return
				}
				id := h.readPhase(t, "accepted")
				if !time.Now().Equal(at) || len(base.Events()) < 2 {
					t.Fatal("receipt was not immediately visible")
				}
				if source == nil || source.ScheduleRunID != id {
					t.Fatal("missing run identity")
				}
				ask := proto.Item{ID: "ask", Role: "user", Kind: proto.KindText, Text: "Check", Source: source}
				sess.Status, sess.State = proto.StatusWorking, proto.StateWorking
				if tc == "lagging-input" {
					base.SetSessions("mac", sess)
					<-time.After(3 * time.Second)
					synctest.Wait()
					h.readPhase(t, "accepted")
					sess.Rev++
				}
				host.setItems(ask)
				base.SetSessions("mac", sess)
				<-time.After(3 * time.Second)
				synctest.Wait()
				h.readPhase(t, "running")
				if tc == "manual-restart" {
					cancel()
					synctest.Wait()
					host.runCtx = t.Context()
					c = NewWithFeatures(h, nil, nil, h.PushRoutine)
					c.ScheduleRoutes()
					if !c.RestoreDelayedWaits(t.Context()) {
						t.Fatal("restore failed")
					}
					synctest.Wait()
					<-time.After(3 * time.Second)
					synctest.Wait()
				}
				if tc == "disconnect" {
					base.SetSessions("mac")
					<-time.After(time.Minute)
					synctest.Wait()
					h.readPhase(t, "running")
				}
				late := tc == "late" || tc == "late-error"
				if late {
					<-time.After(RunWatchTimeout)
					synctest.Wait()
					h.readPhase(t, "unconfirmed")
				}
				sess.Status, sess.State = proto.StatusDone, proto.StateIdle
				want := "succeeded"
				if tc == "failure" || tc == "late-error" || tc == "manual-restart" {
					sess.TurnError = "model_not_found"
					sess.TurnErrorCode = proto.TurnErrorModelRoute
					want = "failed"
				}
				if tc == "interrupted" {
					sess.Status = proto.StatusInterrupted
					want = "unconfirmed"
				}
				if tc == "waiting" {
					sess.State = proto.StateNeedsYou
					sess.AwaitsReply = true
					want = "unconfirmed"
				}
				base.SetSessions("mac", sess)
				answer := proto.Item{ID: "reply", Kind: proto.KindText, Role: "assistant", Text: "Result"}
				end := proto.Item{ID: "end", Kind: "turn_duration", Role: "assistant"}
				host.setItems(ask, answer, end)
				if tc == "stale-error" {
					other := ask
					other.Source = &proto.MessageSource{Kind: source.Kind, ScheduleRunID: "other"}
					sess.TurnError = "API Error: 503"
					base.SetSessions("mac", sess)
					host.setItems(other, answer, end)
					want = "unconfirmed"
				}
				if tc == "no-end" {
					host.setItems(ask, answer)
					want = "unconfirmed"
				}
				<-time.After(5 * time.Second)
				synctest.Wait()
				if late {
					other := ask
					other.Source = &proto.MessageSource{Kind: source.Kind, ScheduleRunID: "other"}
					host.setItems(other, answer, end)
					c.ReconcileRun(t.Context(), "mac", "chat-1")
					h.readPhase(t, "unconfirmed")
					host.setItems(ask, answer, end)
					if tc == "late" {
						newer := time.Now()
						c.sched.Mu.Lock()
						c.sched.Tasks[0].Started(newer)
						c.sched.Tasks[0].ended(RunSkipped, "later", newer)
						c.sched.Mu.Unlock()
					}
					c.ReconcileRun(t.Context(), "mac", "chat-1")
					if tc == "late" && c.sched.Tasks[0].LastStatus != RunSkipped {
						t.Fatal("older result replaced a newer summary")
					}
					before := len(base.Events())
					c.ReconcileRun(t.Context(), "mac", "chat-1")
					if len(host.pushList()) != 1 {
						t.Fatal("late result duplicated the timeout notice")
					}
					if len(base.Events()) != before {
						t.Fatal("duplicate result rebroadcast")
					}
				}
				if got := h.readPhase(t, want); got != id {
					t.Fatal("history identity changed")
				}
			})
		})
	}
}

var _ Host = (*lifecycleHost)(nil)

func TestRunHistoryMixedVersions(t *testing.T) {
	for _, tc := range []struct{ phase, want string }{
		{"accepted", "accepted"}, {"running", "running"}, {"unconfirmed", "unconfirmed"}, {"future", "future"},
	} {
		var rows []ScheduleRun
		if err := json.Unmarshal([]byte(`[{"id":"pending","phase":"`+tc.phase+`","status":"ok"},{"id":"legacy","status":"ok"}]`), &rows); err != nil {
			t.Fatal(err)
		}
		rows[0].WatchExtendedUntil, rows[1].WatchExtendedUntil = time.Now(), time.Now()
		reply := historyResponse(rows)
		legacy := reply["runs"].([]ScheduleRun)
		full := reply["run_states"].([]ScheduleRun)
		if len(legacy) != 1 || legacy[0].ID != "legacy" || len(full) != 2 || string(full[0].Phase) != tc.want {
			t.Fatal(reply)
		}
		if !legacy[0].WatchExtendedUntil.IsZero() || !full[0].WatchExtendedUntil.IsZero() {
			t.Fatal("schedule history exposed the internal watch cutoff")
		}
		if Counted(full[0]) {
			t.Fatalf("%s changed the failure streak", tc.phase)
		}
	}
}

func TestConfirmedRunWinsOverStaleProgress(t *testing.T) {
	at := time.Now().UTC()
	base := ScheduleRun{ID: "run", RefID: "job", Phase: "accepted", Status: RunOK, Of: at}
	working, done := base, base
	working.Phase = "running"
	done.Phase, done.Status = "failed", RunFailed
	merged := mergeRunsDelta([]ScheduleRun{base}, []ScheduleRun{working}, []ScheduleRun{done}, nil)
	if len(merged) != 1 || merged[0].Phase != "failed" {
		t.Fatal(merged)
	}
	task := Task{ID: "job", LastPhase: "accepted", LastStatus: RunOK, LastRun: at, StatusRun: at}
	active, final := task, task
	active.LastPhase = "running"
	final.LastPhase, final.LastStatus = "failed", RunFailed
	tasks := mergeTasksDelta([]Task{task}, []Task{active}, []Task{final})
	if len(tasks) != 1 || tasks[0].LastPhase != "failed" || tasks[0].LastStatus != RunFailed {
		t.Fatal(tasks)
	}
}
