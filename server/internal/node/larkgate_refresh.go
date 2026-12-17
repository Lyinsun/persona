package node

import (
	"context"
	"slices"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/buswire"
	"github.com/nwverse/persona/server/internal/proto"
)

func init() {
	nodeRPC(assistantwire.MethodAssistantLarkInvalidate, (*Node).invalidateAssistantLark)
}

func (n *Node) invalidateAssistantLark(context.Context, buswire.None) (buswire.None, error) {
	n.mu.Lock()
	n.invalidateAssistantLarkLocked()
	n.mu.Unlock()
	return buswire.None{}, nil
}

// invalidateAssistantLarkLocked replaces the cache with command metadata and deny-only rules. Keeping the command names
// lets the hook refuse known calls explicitly instead of letting an empty configuration fall back to ordinary Bash
// permissions. No old allow rule remains usable while a fresh configuration is unavailable.
func (n *Node) invalidateAssistantLarkLocked() {
	n.larkCfgGen++
	n.larkCfgAt = time.Time{}
	n.larkCfgTryAt = time.Time{}
	n.larkCfgInvalid = true
	n.cliGrants = nil
	n.larkAllowed = nil
	n.larkCfg = denyAssistantLark(n.larkCfg)
	// Prune bound proxy grants while holding n.mu (strict n.mu -> gp.mu lock order) so a delayed
	// unlock-then-prune can never delete grants minted under a newer generation.
	if n.gp != nil {
		n.gp.pruneAllBoundGrants()
	}
}

func denyAssistantLark(cfg proto.AssistantLark) proto.AssistantLark {
	deny := []proto.LarkRule{{Method: "*", Path: "**", Action: "deny"}}
	cfg.Rules = deny
	cfg.Policy = proto.CommandGatePolicy{}
	cfg.LarkSelfDMAutoApprove = false
	cfg.ConnectorFeishuAllowRules = nil
	cfg.Gates = slices.Clone(cfg.Gates)
	for i := range cfg.Gates {
		cfg.Gates[i].Rules = deny
	}
	return cfg
}

func (n *Node) assistantLarkGen() uint64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.larkCfgGen
}

func (n *Node) assistantLarkInvalid() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.larkCfgInvalid
}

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
	if n.larkCfgTransportSeen && (n.larkCfgTransport != epoch || n.larkCfgTransportLive != live) {
		n.invalidateAssistantLarkLocked()
	}
	n.larkCfgTransport = epoch
	n.larkCfgTransportLive = live
	n.larkCfgTransportSeen = true
	n.mu.Unlock()
}
