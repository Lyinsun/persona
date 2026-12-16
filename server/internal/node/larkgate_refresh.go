package node

import (
	"context"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/buswire"
)

func init() {
	nodeRPC(assistantwire.MethodAssistantLarkInvalidate, (*Node).invalidateAssistantLark)
}

func (n *Node) invalidateAssistantLark(ctx context.Context, _ buswire.None) (buswire.None, error) {
	_, _ = n.invalidateToolVisibility(ctx, struct{}{})
	n.policy.Invalidate()
	if n.runtimeWriteProfilesConnected() {
		go n.assistantLark(context.WithoutCancel(ctx))
	}
	return buswire.None{}, nil
}

func (n *Node) assistantLarkInvalid() bool { return n.policy.Snapshot().Invalid() }

// observeAssistantLarkTransport invalidates on a transport replacement or loss, including a resident connection resumed
// in place. The first observation only establishes the baseline; a new Node already starts with no cached rules.
func (n *Node) observeAssistantLarkTransport() {
	var epoch uint64
	var live bool
	if n.peer != nil {
		epoch, live = n.peer.TransportEpoch()
	}
	n.observeAssistantLarkTransportState(epoch, live)
}

func (n *Node) observeAssistantLarkTransportState(epoch uint64, live bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.larkCfgTransportSeen && (n.larkCfgTransport != epoch || n.larkCfgTransportLive != live) {
		n.policy.Invalidate()
	}
	n.larkCfgTransport = epoch
	n.larkCfgTransportLive = live
	n.larkCfgTransportSeen = true
}
