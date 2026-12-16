package node

import (
	"strings"

	"github.com/nwverse/persona/server/internal/node/larkgateport"
	"github.com/nwverse/persona/server/internal/proto"
)

// A static argument list still has to pass the configured gate's parser,
// route rules and bypass checks before a read-only dispatch can run it.
func proveGateReadOnlyArgs(cfg proto.AssistantLark, gateIdx int, args []string, cwd string, literal func(int) bool) bool {
	gate := cfg.Gates[gateIdx]
	if !larkgateport.LocalQuery(gate.Command, args, nil, literal) && !larkgateport.StaticReadRequest(args) {
		return false
	}
	c, deny, ok := parseGateCall(gate, args, nil, nil, cwd, literal)
	if !ok || deny != "" || c.fileBody || c.queryUnknown || c.dataInQuery {
		return false
	}
	c.Gate = gateIdx
	return larkCallRead(cfg.Gates, c) && larkDecision(cfg, c) == "allow" && larkCallCanBypass(cfg.Gates, c)
}

// Both hook commands and actual runtime argv must prove a read. Preserve the
// distinction between an unproven read and a read refused by the user's rules.
func proveLarkCLIReadOnlyArgs(cfg proto.AssistantLark, args []string, risk larkRisk, remote, actual bool) string {
	if !larkgateport.ReadonlyArgs(args, larkCLIKnownBoolFlags, larkCLIKnownValueFlags, larkCLIRead) {
		return "node-larkgate.readonly_required"
	}
	c, deny, ok := parseLarkCLIArgs(args, risk, remote, actual)
	if !ok || deny != "" || c.Risk == larkCLIMissing || larkInvalidClientIDReason(c) != "" ||
		!c.cliRead() || !larkCallRead(cfg.Gates, c) || c.isCLIResourceDownload() || larkDeletionCall(c) ||
		c.Method == "CLI" && larkCLIKnownWrites[strings.Trim(c.Path, "/")] {
		return "node-larkgate.readonly_required"
	}
	if larkDecision(cfg, c) != "allow" {
		return "node-larkgate.runtime_denied"
	}
	return ""
}
