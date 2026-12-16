package node

import (
	"bytes"
	"encoding/json"

	"github.com/nwverse/persona/server/internal/proto"
)

// checkRouteEpochForCall verifies an optional manager-supplied route_epoch before any write side effects run.
// Calls without route_epoch (single-route writes or older managers) take a zero-allocation fast path (#12604).
func (n *Node) checkRouteEpochForCall(sessionID string, params json.RawMessage) error {
	if !bytes.Contains(params, []byte(`"route_epoch"`)) {
		return nil
	}
	var p struct {
		Route      *proto.SessionRouteRef  `json:"route"`
		RouteEpoch proto.SessionRouteEpoch `json:"route_epoch"`
	}
	if json.Unmarshal(params, &p) != nil {
		return staleRoute("", "", proto.SessionRouteRef{})
	}
	if p.RouteEpoch == "" {
		return nil
	}
	var route proto.SessionRouteRef
	hasRoute := false
	if p.Route != nil && p.Route.Valid() {
		route, hasRoute = *p.Route, true
	}
	return n.checkRouteEpoch(sessionID, route, hasRoute, p.RouteEpoch)
}

// cleanRuntimeRouteParams strips the manager's `route` and `route_epoch` fields before forwarding to an external
// runtime and rewrites `session_id` when the leased runtime knows the session under targetSID.
func cleanRuntimeRouteParams(params json.RawMessage, targetSID string) json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(params, &m) != nil || m == nil {
		return params
	}
	delete(m, "route")
	delete(m, "route_epoch")
	if targetSID != "" {
		m["session_id"], _ = json.Marshal(targetSID)
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return params
	}
	return raw
}
