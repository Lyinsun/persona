// Package localrpc authenticates local socket peers and routes hook requests.
//
//persona:layer application
package localrpc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"time"

	"github.com/nwverse/persona/server/internal/hooks"
	"github.com/nwverse/persona/server/internal/hooks/hookwire"
	"github.com/nwverse/persona/server/internal/nodeclient"
)

var ErrNoPeer = errors.New("the process at the other end of a socket is not known on this system")

// Read separates the plugin's HTTP transport before interpreting local JSON.
func Read(ctx context.Context, c net.Conn, isHTTP func([]byte) bool, serveHTTP func(context.Context, net.Conn, []byte, *bufio.Reader)) (*bufio.Reader, []byte, nodeclient.Request, bool) {
	var req nodeclient.Request
	r := bufio.NewReader(c)
	// An accepted client that has not spoken cannot keep the old session
	// alive. Once a request starts it can still reply as it is canceled.
	stopRead := context.AfterFunc(ctx, func() { _ = c.SetReadDeadline(time.Now()) })
	line, err := r.ReadBytes('\n')
	if !stopRead() || err != nil || ctx.Err() != nil {
		return nil, nil, req, false
	}
	if isHTTP(line) { // Persona's Claude Code plugin (ccplugin.go)
		serveHTTP(ctx, c, line, r)
		return nil, nil, req, false
	}

	if json.Unmarshal(line, &req) != nil {
		return nil, nil, req, false
	}

	return r, line, req, true
}

// Identify translates the claimed agent PID using the kernel's peer identity.
func Identify(c net.Conn, req *nodeclient.Request, peerPID func(net.Conn) (int, error), translate func(int, int, string) (int, string)) {
	if req.Kind == "hook" && req.AgentPID > 0 {
		peer, _ := peerPID(c)
		req.AgentPID, req.AgentStart = translate(peer, req.AgentPID, req.AgentStart)
	}
}

type reply struct {
	Output *any `json:"output,omitempty"`
	Retry  bool `json:"retry,omitempty"`
	OK     bool `json:"ok,omitempty"`
}

// RouteHook keeps external decision receipts out of the live authorization path.
func RouteHook(ctx context.Context, req nodeclient.Request, live func(context.Context, nodeclient.Request) (any, error), auth *hooks.Authorizer) (reply, bool) {
	switch req.Kind {
	case "hook":
		out, err := live(ctx, req)
		if errors.Is(err, hooks.ErrDisconnected) {
			return reply{Retry: true}, true
		}
		return reply{Output: &out}, true
	case "hook.decided":
		var in hookwire.Input
		if json.Unmarshal(req.Input, &in) == nil && in.HookEventName == "PermissionRequest" && nodeclient.ValidSessionID(string(in.SessionID)) {
			auth.Decide(in, time.Now())
		}
		return reply{OK: true}, true
	}
	return reply{}, false
}
