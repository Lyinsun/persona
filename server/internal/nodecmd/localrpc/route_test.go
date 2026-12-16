package localrpc

import (
	"context"
	"encoding/json"
	"net"
	"testing"

	"github.com/nwverse/persona/server/internal/hooks"
	"github.com/nwverse/persona/server/internal/hooks/hookwire"
	"github.com/nwverse/persona/server/internal/nodeclient"
)

func TestRouteDecisionWithdrawsOnlyMatchingLiveCall(t *testing.T) {
	var auth hooks.Authorizer
	in := hookwire.Input{HookEventName: "PermissionRequest", SessionID: "33333333-3333-4333-8333-333333333333", ToolName: "Bash", ToolUseID: "first", ToolInput: hookwire.Payload(`{"command":"example"}`)}
	live, answered, stop := auth.Watch(t.Context(), in)
	defer stop()
	send := func(in hookwire.Input) {
		t.Helper()
		raw, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		r, handled := RouteHook(t.Context(), nodeclient.Request{Kind: "hook.decided", Input: raw}, nil, &auth)
		if !handled || !r.OK || r.Output != nil || r.Retry {
			t.Fatalf("decision routed to live handler: %+v", r)
		}
	}
	other := in
	other.ToolUseID = "other"
	send(other)
	if answered() || live.Err() != nil {
		t.Fatal("canceled the wrong call")
	}
	send(in)
	if !answered() || live.Err() == nil {
		t.Fatal("matching call still waiting")
	}
}

func TestLocalHookIdentityAndRetry(t *testing.T) {
	req := nodeclient.Request{Kind: "hook", AgentPID: 17, AgentStart: "original"}
	Identify(nil, &req, func(net.Conn) (int, error) { return 5, nil }, func(peer, claimed int, start string) (int, string) {
		if peer != 5 || claimed != 17 || start != "original" {
			t.Fatal("lost kernel or reported identity")
		}
		return 42, "verified"
	})
	r, handled := RouteHook(t.Context(), req, func(_ context.Context, got nodeclient.Request) (any, error) {
		if got.AgentPID != 42 || got.AgentStart != "verified" {
			t.Fatal("untranslated identity reached handler")
		}
		return nil, hooks.ErrDisconnected
	}, nil)
	if !handled || !r.Retry || r.Output != nil {
		t.Fatalf("retry response: %+v", r)
	}
}
