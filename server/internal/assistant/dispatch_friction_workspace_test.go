//go:build !assistant_shard || assistant_task

package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/nwverse/persona/server/internal/i18n"
)

func TestDispatchWorkspaceHomeAliases(t *testing.T) {
	for _, tc := range []struct {
		name    string
		dataDir string
		cwd     string
	}{
		{"real cwd with home data dir", "/home/me/.persona-hub", "/data00/home/me/.persona-hub/assistant"},
		{"home cwd with real data dir", "/data00/home/me/.persona-hub", "/home/me/.persona-hub/assistant"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			device := Device{ID: "box", Home: "/home/me", HomeReal: "/data00/home/me", DataDir: tc.dataDir}
			if !assistantWorkspace(device, tc.cwd) {
				t.Fatalf("assistantWorkspace(%q) allowed an assistant data directory", tc.cwd)
			}
			s, f := newTaskService(t)
			f.devices = []Device{device}
			for _, tool := range []string{"task_plan", "agent_start"} {
				args := map[string]any{"role": "worker", "title": "Inspect project", "prompt": "Inspect the source", "machine": "box", "cwd": tc.cwd}
				var input any = args
				if tool == "task_plan" {
					input = map[string]any{"tasks": []any{args}}
				}
				raw, _ := json.Marshal(input)
				_, err := s.runTool(context.Background(), "server", "conv9", tool, raw)
				var message *i18n.Message
				if !errors.As(err, &message) || message.Key != "rpc-errors.agent_assistant_workspace" {
					t.Fatalf("%s did not refuse before queueing: %v", tool, err)
				}
			}
			if len(f.starts) != 0 || len(s.todosOf(t.Context(), "conv9")) != 0 {
				t.Fatalf("refused alias created dispatch state: starts=%d todos=%d", len(f.starts), len(s.todosOf(t.Context(), "conv9")))
			}
		})
	}
}
