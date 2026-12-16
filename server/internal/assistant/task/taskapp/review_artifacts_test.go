package taskapp

import (
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/wireids"
)

func TestCriterionArtifactsRejectUnsafeEvidence(t *testing.T) {
	linkedMachine := func(wireids.MachineID) bool { return false }
	for _, bad := range []assistantwire.CriterionArtifact{
		{Kind: assistantwire.CriterionArtifactKindURL, URL: "javascript:alert(1)"},
		{Kind: assistantwire.CriterionArtifactKindURL, URL: "https://user:secret@example.com"},
		{Kind: assistantwire.CriterionArtifactKindFile, MachineID: "unrelated", Path: "/tmp/export.html"},
		{Kind: assistantwire.CriterionArtifactKindDeploy},
		{Kind: assistantwire.CriterionArtifactKind("future")},
	} {
		if _, err := CleanCriterionArtifacts([]assistantwire.CriterionArtifact{bad}, nil, linkedMachine); err == nil {
			t.Fatalf("accepted unsafe evidence: %+v", bad)
		}
	}
}

func TestCriterionArtifactsNodePaths(t *testing.T) {
	linkedMachine := func(machine wireids.MachineID) bool { return machine == "node" }
	for _, kind := range []assistantwire.CriterionArtifactKind{assistantwire.CriterionArtifactKindFile, assistantwire.CriterionArtifactKindImage} {
		for _, path := range []string{`C:\reports\result.html`, `d:/reports/result.png`, `\\server\share\result.png`, `/tmp/result.html`} {
			a := assistantwire.CriterionArtifact{Kind: kind, MachineID: "node", Path: path}
			got, err := CleanCriterionArtifacts([]assistantwire.CriterionArtifact{a}, nil, linkedMachine)
			if err != nil || len(got) != 1 || got[0].Path != path {
				t.Errorf("%s %q: %+v %v", kind, path, got, err)
			}
			a.MachineID = "unrelated"
			if _, err := CleanCriterionArtifacts([]assistantwire.CriterionArtifact{a}, nil, linkedMachine); err == nil {
				t.Errorf("accepted unrelated computer: %q", path)
			}
		}
		for _, path := range []string{`C:result.html`, `reports/result.png`, `\\server`, ""} {
			if _, err := CleanCriterionArtifacts([]assistantwire.CriterionArtifact{{Kind: kind, MachineID: "node", Path: path}}, nil, linkedMachine); err == nil {
				t.Errorf("accepted relative/incomplete path %q", path)
			}
		}
	}
}

func TestDeployArtifactDropsForgedFactsAndProvesCriterion(t *testing.T) {
	input := []assistantwire.CriterionArtifact{{Kind: assistantwire.CriterionArtifactKindDeploy, Build: "local-build", Stale: true, CurrentBuild: "forged"}}
	got, err := CleanCriterionArtifacts(input, nil, nil)
	if err != nil || got[0].Stale || got[0].CurrentBuild != "" {
		t.Fatalf("registered: %+v, %v", got, err)
	}
	if !input[0].Stale || input[0].CurrentBuild != "forged" {
		t.Fatal("mutated caller evidence")
	}
	if err := CompleteReviewCriteriaError([]string{"Preview"}, []assistantwire.ReviewCheck{{Criterion: "Preview", Met: true, Artifacts: got}}); err != nil {
		t.Fatal(err)
	}
}

func TestCriterionDeploymentPinValidation(t *testing.T) {
	for _, pin := range []string{"", strings.Repeat("A", 40), "short", "not-a-commit"} {
		got, err := CleanCriterionArtifacts([]assistantwire.CriterionArtifact{{Kind: assistantwire.CriterionArtifactKindDeploy, Build: "checked-build", HeadOid: pin, CurrentBuild: "forged"}}, nil, nil)
		valid := pin == "" || len(pin) == 40
		if (err == nil) != valid {
			t.Fatalf("pin=%q: %v", pin, err)
		}
		if valid && (got[0].HeadOid != strings.ToLower(pin) || got[0].CurrentBuild != "") {
			t.Fatalf("checked pin or forged observation: %+v", got)
		}
	}
}
