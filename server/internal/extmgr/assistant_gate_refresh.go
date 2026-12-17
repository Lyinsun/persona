package extmgr

import (
	"context"
	"errors"
	"strings"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/buswire"
	"github.com/nwverse/persona/server/internal/extension"
	"github.com/nwverse/persona/server/internal/rpc"
)

func extensionHasAssistantGate(p *extension.Extension) bool {
	if p == nil || p.Manifest == nil {
		return false
	}
	for _, contribution := range p.Manifest.Assistants() {
		if contribution.Gate != "" {
			return true
		}
	}
	return false
}

func extensionHasConnectors(p *extension.Extension) bool {
	return p != nil && p.Manifest != nil && len(p.Manifest.Connectors()) > 0
}

// notifyAssistantGateChange runs after the replacement has been published. Waiting briefly for readiness prevents the
// next node pull from routinely racing the new process; failure still invalidates old rules and uses static fallbacks.
// Extensions declaring connector contributions (even without their own assistant gate) also invalidate caches so
// connector registry ownership changes take effect immediately across nodes.
func (ps *extensions) notifyAssistantGateChange(ctx context.Context, change extension.Change, current *extension.Extension, hp *hubExtension) {
	hasGate := extensionHasAssistantGate(change.Old) || extensionHasAssistantGate(current)
	hasConn := extensionHasConnectors(change.Old) || extensionHasConnectors(current)
	if ps.h == nil || (!hasGate && !hasConn) {
		return
	}
	if hasGate && hp != nil && hp.proc != nil {
		wctx, cancel := context.WithTimeout(ctx, assistantGateRulesTimeout)
		if err := hp.proc.Wait(wctx); err != nil {
			ps.logf("plugin %s: assistant gate replacement is not ready", change.ID)
		}
		cancel()
	}
	err := ps.h.callAssistant(ctx, assistantwire.MethodAssistantLarkInvalidate, buswire.None{}, nil)
	if err == nil || isUnknownAssistantGateRefresh(err) || errors.Is(err, errAssistantOffline) {
		return
	}
	ps.logf("plugin %s: assistant gate invalidation failed", change.ID)
}

func isUnknownAssistantGateRefresh(err error) bool {
	var re *rpc.Error
	if errors.As(err, &re) && re.Code == extension.CodeUnknownMethod {
		return true
	}
	text := strings.TrimSpace(err.Error())
	return text == "unknown method" || text == "unknown method "+assistantwire.MethodAssistantLarkInvalidate
}
