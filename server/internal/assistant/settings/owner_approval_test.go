package settings

import "testing"

func TestOwnerApprovalPhraseIsTrimmedAndCaseFoldedOnly(t *testing.T) {
	for _, text := range []string{"发", " 发\n", "Agree", "agree", " AGREE\t"} {
		if !OwnerApprovalPhrase([]string{"发", "Agree", "Yes"}, text) {
			t.Errorf("exact phrase %q did not match", text)
		}
	}
	for _, text := range []string{"", "同意", "发吧", "please Agree", "Agree now", "同 意", "YEſ", "yeſ"} {
		if OwnerApprovalPhrase([]string{"发", "Agree", "Yes"}, text) {
			t.Errorf("inexact phrase %q matched", text)
		}
	}
}
