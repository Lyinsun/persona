package assistant

import (
	"context"
	"strings"

	"github.com/nwverse/persona/server/internal/assistant/managedworkspace"
	"github.com/nwverse/persona/server/internal/assistant/spaceprofile/spaceprofileadapt"
	"github.com/nwverse/persona/server/internal/compat"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/identity"
	"github.com/nwverse/persona/server/internal/proto"
)

func (s *Service) autoTaskUsesAssistantWorkspace(ctx context.Context, t *PlanTask) bool {
	existing := ""
	if t.Workspace != nil && t.Workspace.Mode == workspaceExisting {
		existing = t.Workspace.Existing
	}
	for _, dir := range []string{t.Cwd, existing} {
		if s.agentWorkdirBlocked(ctx, Device{}, dir) {
			return true
		}
	}
	for _, d := range s.devices(ctx) {
		for _, dir := range []string{t.Cwd, existing} {
			if s.agentWorkdirBlocked(ctx, d, proto.ExpandHome(dir, d.Home)) {
				return true
			}
		}
	}
	return false
}

func workdirCatalog(m Device, tracks []trackEntry) spaceprofileadapt.Catalog {
	var cat spaceprofileadapt.Catalog
	cat.AddStateDir(".persona")
	if compat.StateDir != ".persona" {
		cat.AddStateDir(compat.StateDir)
	}
	dataDir := m.DataDir
	if dataDir == "" && identity.Getenv("PERSONA_HOME") != "" {
		dataDir = identity.HomeDir()
	}
	cat.SetDataDir(identity.NodePath(dataDir))
	for _, e := range tracks {
		cat.Add(spaceprofileadapt.Record{Slug: e.Slug, DirName: e.DirName, Supervision: e.Config.Supervision, WorkDirRoot: e.Config.WorkDirRoot})
	}
	return cat
}

func dispatchWorkdirBlocked(cat spaceprofileadapt.Catalog, m Device, cwd string) bool {
	dir := identity.NodePath(cwd)
	aliases := []string{
		dir,
		managedworkspace.HomeDirKey(dir, m.Home, m.HomeReal),
		managedworkspace.HomeDirKey(dir, m.HomeReal, m.Home),
	}
	seen := make(map[string]bool, len(aliases))
	for _, alias := range aliases {
		if alias == "" || seen[alias] {
			continue
		}
		seen[alias] = true
		if cat.JudgeWorkdir(identity.NodePath(alias)).Rejected() {
			return true
		}
	}
	return false
}

// agentWorkdirBlocked is the unified SpaceProfile workdir check (G24): refuses assistant/space roots, allows <space>/work/.
func (s *Service) agentWorkdirBlocked(ctx context.Context, m Device, cwd string) bool {
	cat := workdirCatalog(m, s.tracks(ctx))
	return dispatchWorkdirBlocked(cat, m, cwd)
}

func assistantWorkspace(m Device, cwd string) bool {
	cat := workdirCatalog(m, nil)
	return dispatchWorkdirBlocked(cat, m, cwd)
}

// checkPlanDirectory checks the submitted directory before saving a plan. An
// offline computer can be the only candidate when the task should wait for
// it to reconnect. Automatic placement cannot verify directories there.
func (s *Service) checkPlanDirectory(ctx context.Context, t PlanTask) error {
	if t.Cwd == "" || t.Workspace != nil && t.Workspace.Mode != workspaceNone {
		return nil
	}
	var target Device
	if t.Machine != "" {
		target, _ = s.machineByName(ctx, t.Machine)
	} else {
		for _, d := range s.devices(ctx) {
			if !d.Reachable {
				continue
			}
			if _, _, err := s.machineMatchesPlacementConstraintsWith(ctx, t, d, true); err != nil {
				continue
			}
			if target.ID != "" {
				return nil // another online computer could have the directory
			}
			target = d
		}
	}
	if !target.Reachable || (strings.HasPrefix(t.Cwd, "~") && target.Home == "") {
		return nil
	}
	dir := proto.ExpandHome(t.Cwd, target.Home)
	// An inferred container uses its prepared directory instead of the submitted cwd.
	if s.taskDirectoryStatus(ctx, target.ID, dir) == "directory_missing" && !s.canInferContainerWorkspace(ctx, t) {
		return i18n.Err("assistant-tasks.placement_directory_missing", i18n.Args{
			"directory": dir, "machine": firstNonEmpty(target.Name, target.ID),
		})
	}
	return nil
}
