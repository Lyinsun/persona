package node

import (
	"reflect"
	"testing"
)

func TestClaudeTrustRepositoryDialog(t *testing.T) {
	screen := "Trust this repository?\n  ❯ 1. Yes, I trust this repository\n     2. No, exit"
	if got := trustKeys(screen); !reflect.DeepEqual(got, []string{"enter"}) {
		t.Fatalf("trustKeys did not accept the repository wording: %#v", got)
	}
	dialog, keys := matchStartDialog(claudeStartDialogs, screen, startDialogPolicy{})
	if dialog == nil || dialog.Name != "claude_folder_trust" || !reflect.DeepEqual(keys, []string{"enter"}) {
		t.Fatalf("repository trust dialog was not handled: %+v %#v", dialog, keys)
	}
	if unknownStartDialog(screen, startDialogPolicy{}) != nil {
		t.Fatal("repository trust dialog was reported as unknown")
	}
}
