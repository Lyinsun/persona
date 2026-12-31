package voice

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/coder/websocket"
)

func TestProviderDataRetentionValidation(t *testing.T) {
	for _, tc := range []struct {
		name, dialect, retention string
		wantErr                  bool
	}{
		{name: "omitted keeps the upstream default", dialect: DialectLive},
		{name: "none on live", dialect: DialectLive, retention: dataRetentionNone},
		{name: "other value", dialect: DialectLive, retention: "all", wantErr: true},
		{name: "codex", dialect: DialectCodex, retention: dataRetentionNone, wantErr: true},
		{name: "realtime", dialect: DialectRealtime, retention: dataRetentionNone, wantErr: true},
		{name: "volc", dialect: DialectVolc, retention: dataRetentionNone, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := Provider{ID: "rt", URL: "wss://live.example.com/v1/live", Dialect: tc.dialect, DataRetention: tc.retention}
			err := p.validate()
			if tc.wantErr && err == nil {
				t.Fatal("validate() accepted an unsupported data_retention setting")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("validate() = %v", err)
			}
		})
	}
}

func TestMergeReadsDataRetentionFromManagerJSON(t *testing.T) {
	c, err := Merge(Sources{HubJSON: json.RawMessage(
		`{"providers":[{"id":"private","url":"wss://live.example.com/v1/live","data_retention":"none"}]}`)})
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Providers[0].DataRetention; got != dataRetentionNone {
		t.Fatalf("data_retention = %q, want none", got)
	}
}

var retentionEchoCases = []struct {
	name, echo string
	missing    bool
}{
	{name: "missing echo", missing: true},
	{name: "exact none echo", echo: dataRetentionNone},
	{name: "different nonempty echo", echo: "retained"},
	{name: "empty echo"},
}

func checkRetentionStart(t *testing.T, up *fakeUpstream) {
	t.Helper()
	f := up.next("session.start")
	sess, ok := f["session"].(map[string]any)
	if !ok {
		t.Fatalf("session.start has no session object: %v", f)
	}
	if got := sess["data_retention"]; got != dataRetentionNone {
		t.Fatalf("data_retention = %v, want none; start=%v", got, sess)
	}
	if _, found := sess["store"]; found {
		t.Fatalf("start must leave store unset because data_retention implies it: %v", sess)
	}
}

func sendRetentionStarted(u *fakeUpstream, c *websocket.Conn, echo string, missing bool) {
	session := map[string]any{}
	if !missing {
		session["data_retention"] = echo
	}
	u.send(c, map[string]any{"type": "session.started", "session": session})
}

func checkRetentionConfirmation(t *testing.T, err error, wantSuccess bool) {
	t.Helper()
	if wantSuccess {
		if err != nil {
			t.Fatalf("start returned %v after the exact none echo", err)
		}
		return
	}
	if !errors.Is(err, errDataRetentionUnconfirmed) {
		t.Fatalf("start error = %v, want errDataRetentionUnconfirmed", err)
	}
}

// Calls and read-aloud both enter through startUpstream, which takes the policy from p rather than relying on each
// caller to copy it into session. An opted-in session starts only after the upstream echoes the exact policy.
func TestStartUpstreamDataRetention(t *testing.T) {
	for _, tc := range retentionEchoCases {
		t.Run(tc.name, func(t *testing.T) {
			up := newFakeUpstream(t, func(u *fakeUpstream, c *websocket.Conn, f map[string]any) {
				if f["type"] == "session.start" {
					sendRetentionStarted(u, c, tc.echo, tc.missing)
				}
			})
			p := &Provider{ID: "rt", URL: up.url(), Dialect: DialectLive, Key: "k", InputRate: 16000,
				DataRetention: dataRetentionNone}
			link, err := dialUpstream(t.Context(), p, liveWire{}, "m1")
			if err != nil {
				t.Fatal(err)
			}
			rate, err := startUpstream(t.Context(), link, liveWire{}, p, session{Model: "m1", InputRate: 16000})
			checkRetentionStart(t, up)
			wantSuccess := !tc.missing && tc.echo == dataRetentionNone
			checkRetentionConfirmation(t, err, wantSuccess)
			if !wantSuccess {
				return
			}
			if rate != 16000 {
				t.Fatalf("startUpstream() rate = %d, want 16000", rate)
			}
			_ = link.CloseNow()
		})
	}
}

func TestTranscribeStartOneDataRetention(t *testing.T) {
	for _, tc := range retentionEchoCases {
		t.Run(tc.name, func(t *testing.T) {
			up := newFakeUpstream(t, func(u *fakeUpstream, c *websocket.Conn, f map[string]any) {
				if f["type"] == "session.start" {
					sendRetentionStarted(u, c, tc.echo, tc.missing)
				}
			})
			p := &Provider{ID: "rt", URL: up.url(), Dialect: DialectLive, Key: "k", DataRetention: dataRetentionNone}
			j := &trJob{p: p, model: "m1"}
			link, started, err := j.startOne(t.Context(), false, true, "listen")
			checkRetentionStart(t, up)
			wantSuccess := !tc.missing && tc.echo == dataRetentionNone
			checkRetentionConfirmation(t, err, wantSuccess)
			if !wantSuccess {
				return
			}
			if started.dataRetention != dataRetentionNone {
				t.Fatalf("startOne() started=%+v", started)
			}
			_ = link.CloseNow()
		})
	}
}

func TestDataRetentionSurvivesCompatibilityRetries(t *testing.T) {
	t.Run("tool refusal", func(t *testing.T) {
		hub := newFakeHub(t)
		up := newFakeUpstream(t, func(u *fakeUpstream, c *websocket.Conn, f map[string]any) {
			if f["type"] != "session.start" {
				return
			}
			sess := f["session"].(map[string]any)
			if _, ok := sess["tools"]; ok {
				unknownTools(u, c)
				return
			}
			sendRetentionStarted(u, c, dataRetentionNone, false)
		})
		pl := testPlugin(t, Config{Providers: []Provider{{ID: "rt", URL: up.url(), Models: []string{"m1"},
			DataRetention: dataRetentionNone}}}, hub.server(t))
		a, _ := openCallForTest(t, pl, map[string]any{"type": "start", "model": "rt/m1"}, false)
		a.until(ofType("ready"))
		checkRetentionStart(t, up)
		checkRetentionStart(t, up)
	})

	t.Run("text-only refusal", func(t *testing.T) {
		hub := newFakeHub(t)
		up := newFakeUpstream(t, func(u *fakeUpstream, c *websocket.Conn, f map[string]any) {
			if f["type"] != "session.start" {
				return
			}
			sess := f["session"].(map[string]any)
			if _, ok := sess["output_modalities"]; ok {
				u.send(c, map[string]any{"type": "error", "error": map[string]any{
					"code": "unknown_parameter", "param": "session.output_modalities", "message": "not supported"}})
				return
			}
			sendRetentionStarted(u, c, dataRetentionNone, false)
		})
		pl := testPlugin(t, Config{Providers: []Provider{{ID: "rt", URL: up.url(), Models: []string{"m1"},
			Tools: new(false), DataRetention: dataRetentionNone}}}, hub.server(t))
		a, _ := openCallForTest(t, pl, map[string]any{"type": "start", "model": "rt/m1"}, true)
		a.until(ofType("ready"))
		checkRetentionStart(t, up)
		checkRetentionStart(t, up)
	})
}
