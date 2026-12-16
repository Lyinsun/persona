package codexdesktop

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLatestDatabaseTakesTheNewest(t *testing.T) {
	home := t.TempDir()
	for _, name := range []string{"thread_history_1.sqlite", "thread_history_3.sqlite", "thread_history_x.sqlite", "state_5.sqlite"} {
		os.WriteFile(filepath.Join(home, name), nil, 0o600)
	}
	if got := LatestDatabase(home, "thread_history_", filepath.Glob); !strings.HasSuffix(got, "thread_history_3.sqlite") {
		t.Fatalf("db = %s", got)
	}
}
