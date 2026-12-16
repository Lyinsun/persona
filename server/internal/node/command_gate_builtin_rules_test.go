package node

import (
	"context"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

func TestDisableBuiltinRulesStopsDynamicPathMisblockWhilePreservingExplicitRules(t *testing.T) {
	needsLarkGate(t)
	diskPowerRule := proto.CommandGateRule{
		Name:        "confirm-destructive-disk-and-power-tools",
		Executables: []string{"dd", "mkfs", "shred", "shutdown", "reboot", "poweroff", "halt"},
		Action:      proto.CommandGateActionConfirm,
		Reason:      "Confirm disk/power tool.",
	}

	// Default (disable_builtin_rules=false): dynamic PATH triggers conservative confirm even on `ls`.
	nLegacy, fhLegacy, _, workLegacy := newBypassScriptPolicyTestNode(t, proto.CommandGatePolicy{
		Rules: []proto.CommandGateRule{diskPowerRule},
	}, proto.ModeBypass, false)
	outLegacy, err := nLegacy.larkCheckOutcome(context.Background(), testThread, workLegacy,
		`PATH="$HOME/bin:$PATH" ls -la`,
		proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if len(fhLegacy.interactions()) != 1 || outLegacy.decision == "allow" {
		t.Fatalf("legacy default must retain conservative dynamic-PATH card: out=%+v cards=%d", outLegacy, len(fhLegacy.interactions()))
	}

	// With disable_builtin_rules=true (or disabled_builtin_rules=["conservative_dynamic_path"]):
	// ordinary `ls` under dynamic PATH is NOT mis-blocked, while real `dd`/`shutdown` STILL triggers confirm!
	for _, tc := range []struct {
		name   string
		policy proto.CommandGatePolicy
	}{
		{
			name: "disable_builtin_rules_all",
			policy: proto.CommandGatePolicy{
				DisableBuiltinRules: true,
				Rules:               []proto.CommandGateRule{diskPowerRule},
			},
		},
		{
			name: "disabled_builtin_rules_selective",
			policy: proto.CommandGatePolicy{
				DisabledBuiltinRules: []string{BuiltinRuleConservativeDynamicPath},
				Rules:                []proto.CommandGateRule{diskPowerRule},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, fh, _, work := newBypassScriptPolicyTestNode(t, tc.policy, proto.ModeBypass, false)

			// Ordinary command under dynamic PATH must NOT raise a false card.
			outOK, err := n.larkCheckOutcome(context.Background(), testThread, work,
				`PATH="$HOME/bin:$PATH" ls -la`,
				proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
			if err != nil {
				t.Fatal(err)
			}
			if outOK.decision == "deny" || len(fh.interactions()) != 0 {
				t.Fatalf("ordinary ls must not be mis-blocked: out=%+v cards=%d", outOK, len(fh.interactions()))
			}

			// Explicit rule match (`dd` / `reboot`) MUST still trigger confirmation card even in bypassPermissions!
			outHit, err := n.larkCheckOutcome(context.Background(), testThread, work,
				`dd if=/dev/zero of=/tmp/disk.img bs=1M count=1`,
				proto.Interaction{SessionID: testThread, ExpiresAt: time.Now().Add(time.Minute)})
			if err != nil {
				t.Fatal(err)
			}
			if len(fh.interactions()) != 1 || outHit.decision == "allow" {
				t.Fatalf("explicit dd rule must still confirm in bypass mode: out=%+v cards=%d", outHit, len(fh.interactions()))
			}
		})
	}
}
