package commandgate

import (
	"encoding/json"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

func fingerprintTestCard(id string) proto.Interaction {
	return proto.Interaction{ID: id, MachineID: "node", SessionID: "s1", ExecutionCwd: "/workspace",
		Kind: proto.IxPermission, ToolName: "Bash", ToolInput: json.RawMessage(`{"command":"printf approved"}`)}
}

func TestFingerprintUsesTheExecutionDirectory(t *testing.T) {
	a := fingerprintTestCard("ix_cwd_a")
	b := a
	b.ID, b.ExecutionCwd = "ix_cwd_b", "/workspace/subdir"
	fa, err := Fingerprint(a)
	if err != nil {
		t.Fatal(err)
	}
	fb, err := Fingerprint(b)
	if err != nil {
		t.Fatal(err)
	}
	if fa == fb {
		t.Fatal("identical command text in different execution directories has the same grant fingerprint")
	}
}

func TestFingerprintCanonicalizesJSONKeyOrder(t *testing.T) {
	first := fingerprintTestCard("ix_canonical_fingerprint")
	first.ToolInput = json.RawMessage(`{"command":"pwd","x":1,"nested":{"z":2,"a":3}}`)
	second := first
	second.ToolInput = json.RawMessage(`{"nested":{"a":3,"z":2},"x":1,"command":"pwd"}`)
	a, err := Fingerprint(first)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Fingerprint(second)
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatal("JSON object key order changed the detached occurrence identity")
	}
	second.ToolInput = json.RawMessage(`{"nested":{"a":3,"z":2},"x":1,"command":"printf changed"}`)
	b, err = Fingerprint(second)
	if err != nil || a == b {
		t.Fatalf("a changed command kept the same fingerprint: err=%v", err)
	}
}

func TestFingerprintCanonicalizesJSONBNumbers(t *testing.T) {
	for _, tc := range []struct{ name, before, after string }{
		{"exponent", `{"command":"pwd","x":1e2}`, `{"x":100,"command":"pwd"}`},
		{"decimal scale", `{"command":"pwd","x":1.00}`, `{"x":1,"command":"pwd"}`},
		{"nested signed zero", `{"command":"pwd","x":[-0.0,0.01]}`, `{"x":[0,1e-2],"command":"pwd"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := fingerprintTestCard("ix_jsonb_number")
			first.ToolInput = json.RawMessage(tc.before)
			second := first
			second.ToolInput = json.RawMessage(tc.after)
			a, err := Fingerprint(first)
			if err != nil {
				t.Fatal(err)
			}
			b, err := Fingerprint(second)
			if err != nil || a != b {
				t.Fatalf("a JSONB numeric round trip changed identity: err=%v\nfirst  %s\nsecond %s", err, a, b)
			}
		})
	}
}

func TestFingerprintBindsGateConfigDigest(t *testing.T) {
	first := fingerprintTestCard("ix_gate_cfg_1")
	first.GateConfigDigest = "digest-v1"
	second := first
	second.GateConfigDigest = "digest-v2"
	fp1, err := Fingerprint(first)
	if err != nil {
		t.Fatal(err)
	}
	fp2, err := Fingerprint(second)
	if err != nil {
		t.Fatal(err)
	}
	if FingerprintMatches(fp1, fp2) {
		t.Fatalf("detached approval fingerprint must not match across GateConfigDigest changes:\nfp1=%s\nfp2=%s", fp1, fp2)
	}
	// Exercise canonicalStoredDetachedFingerprint with differing stored JSON key order and whitespace, keeping the same GateConfigDigest.
	storedAlt := "{\n  \"input\": { \"b\": 2, \"a\": 1 },\n  \"tool\": \"Bash\",\n  \"kind\": \"permission\",\n  \"cwd\": \"/workspace\",\n  \"session\": \"s1\",\n  \"machine\": \"node\",\n  \"gate_config_digest\": \"digest-v1\"\n}"
	first.ToolInput = json.RawMessage(`{"a":1,"b":2}`)
	fpCanon, err := Fingerprint(first)
	if err != nil {
		t.Fatal(err)
	}
	if !FingerprintMatches(storedAlt, fpCanon) {
		t.Fatalf("canonicalStoredDetachedFingerprint must preserve and match GateConfigDigest:\nstored=%s\ncanon=%s", storedAlt, fpCanon)
	}
	second.ToolInput = first.ToolInput
	fpCanonOther, err := Fingerprint(second)
	if err != nil {
		t.Fatal(err)
	}
	if FingerprintMatches(storedAlt, fpCanonOther) {
		t.Fatalf("canonicalStoredDetachedFingerprint must reject mismatched GateConfigDigest:\nstored=%s\nother=%s", storedAlt, fpCanonOther)
	}
}
