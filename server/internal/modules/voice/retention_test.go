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

func retentionSessionStart(t *testing.T, up *fakeUpstream) map[string]any {
	t.Helper()
	f := up.next("session.start")
	sess, ok := f["session"].(map[string]any)
	if !ok {
		t.Fatalf("session.start has no session object: %v", f)
	}
	if _, found := sess["store"]; found {
		t.Fatalf("start must leave store unset because data_retention implies it: %v", sess)
	}
	return sess
}

func sendRetentionStarted(u *fakeUpstream, c *websocket.Conn, confirmed bool) {
	session := map[string]any{}
	if confirmed {
		session["data_retention"] = dataRetentionNone
	}
	u.send(c, map[string]any{"type": "session.started", "session": session})
}

// Calls and read-aloud both enter through startUpstream, which takes the policy from p rather than relying on each
// caller to copy it into session. An opted-in session starts only after the upstream echoes the policy.
func TestStartUpstreamDataRetention(t *testing.T) {
	for _, confirmed := range []bool{true, false} {
		name := "missing echo fails closed"
		if confirmed {
			name = "echo confirms none"
		}
		t.Run(name, func(t *testing.T) {
			up := newFakeUpstream(t, func(u *fakeUpstream, c *websocket.Conn, f map[string]any) {
				if f["type"] == "session.start" {
					sendRetentionStarted(u, c, confirmed)
				}
			})
			p := &Provider{ID: "rt", URL: up.url(), Dialect: DialectLive, Key: "k", InputRate: 16000,
				DataRetention: dataRetentionNone}
			link, err := dialUpstream(t.Context(), p, liveWire{}, "m1")
			if err != nil {
				t.Fatal(err)
			}
			rate, err := startUpstream(t.Context(), link, liveWire{}, p, session{Model: "m1", InputRate: 16000})
			sess := retentionSessionStart(t, up)
			if got := sess["data_retention"]; got != dataRetentionNone {
				t.Fatalf("data_retention = %v, want none; start=%v", got, sess)
			}
			if confirmed {
				if err != nil || rate != 16000 {
					t.Fatalf("startUpstream() rate=%d err=%v", rate, err)
				}
				_ = link.CloseNow()
				return
			}
			if !errors.Is(err, errDataRetentionUnconfirmed) {
				t.Fatalf("startUpstream() error = %v, want errDataRetentionUnconfirmed", err)
			}
		})
	}
}

func TestTranscribeStartOneDataRetention(t *testing.T) {
	for _, confirmed := range []bool{true, false} {
		name := "missing echo fails closed"
		if confirmed {
			name = "echo confirms none"
		}
		t.Run(name, func(t *testing.T) {
			up := newFakeUpstream(t, func(u *fakeUpstream, c *websocket.Conn, f map[string]any) {
				if f["type"] == "session.start" {
					sendRetentionStarted(u, c, confirmed)
				}
			})
			p := &Provider{ID: "rt", URL: up.url(), Dialect: DialectLive, Key: "k", DataRetention: dataRetentionNone}
			j := &trJob{p: p, model: "m1"}
			link, started, err := j.startOne(t.Context(), false, true, "listen")
			sess := retentionSessionStart(t, up)
			if got := sess["data_retention"]; got != dataRetentionNone {
				t.Fatalf("data_retention = %v, want none; start=%v", got, sess)
			}
			if confirmed {
				if err != nil || started.dataRetention != dataRetentionNone {
					t.Fatalf("startOne() started=%+v err=%v", started, err)
				}
				_ = link.CloseNow()
				return
			}
			if !errors.Is(err, errDataRetentionUnconfirmed) {
				t.Fatalf("startOne() error = %v, want errDataRetentionUnconfirmed", err)
			}
		})
	}
}
