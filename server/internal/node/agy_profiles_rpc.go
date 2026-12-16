package node

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

const agyPoolModeFile = "pool-mode.json"

func init() {
	for _, method := range []string{assistantwire.AgyProfilesListRPC, assistantwire.AgyProfilesAddRPC, assistantwire.AgyProfilesPatchRPC, assistantwire.AgyProfilesDeleteRPC} {
		nodeRPC(methodName(method), func(n *Node, _ context.Context, raw json.RawMessage) (any, error) {
			return n.agyProfilesCall(method, raw)
		})
	}
}

func agyProfilesRefusal(code, message string) error {
	return &rpc.Error{Code: code, Message: message}
}

func (n *Node) agyProfilesCall(method string, raw json.RawMessage) (any, error) {
	if method != assistantwire.AgyProfilesListRPC {
		var change assistantwire.AgyProfileChange
		if json.Unmarshal(raw, &change) != nil || change.ID != "" && !validAgyProfileID(string(change.ID)) ||
			change.DisplayName != nil && !validAgyProfileName(*change.DisplayName) {
			return nil, agyProfilesRefusal("invalid_request", "Invalid Antigravity profile ID or display name.")
		}
		if err := n.changeAgyProfiles(method, change); err != nil {
			var refusal *rpc.Error
			if errors.As(err, &refusal) {
				return nil, refusal
			}
			return nil, agyProfilesRefusal("agy_profile_change_failed", "The Antigravity profile change failed.")
		}
		if n.peer != nil {
			_ = n.peer.Notify("launchers.changed", map[string]any{})
		}
	}
	view, err := n.agyProfilesView()
	if err != nil {
		return nil, agyProfilesRefusal("agy_profiles_unavailable", "Antigravity profiles could not be read.")
	}
	return view, nil
}

func (n *Node) changeAgyProfiles(method string, change assistantwire.AgyProfileChange) error {
	if change.PoolMode != "" {
		if method != assistantwire.AgyProfilesPatchRPC || change.ID != "" || change.DisplayName != nil || change.Enabled != proto.BoolUnset ||
			(change.PoolMode != assistantwire.AgyPoolExplicit && !change.PoolMode.CrossAccount()) {
			return agyProfilesRefusal("invalid_request", "Invalid Antigravity scheduling mode change.")
		}
		if change.PoolMode.CrossAccount() && !change.ConfirmNonIsolated {
			return agyProfilesRefusal("confirmation_required", "Confirm the risks of cross-account scheduling.")
		}
	} else if !validAgyProfileID(string(change.ID)) {
		return agyProfilesRefusal("invalid_request", "Invalid Antigravity profile ID or display name.")
	}
	switch method {
	case assistantwire.AgyProfilesAddRPC:
		return AddAgyProfile(n.home, string(change.ID), agyProfileLabel(change.DisplayName), 0)
	case assistantwire.AgyProfilesPatchRPC:
		return patchAgyProfiles(n.home, change, n.drainAgyProfile)
	case assistantwire.AgyProfilesDeleteRPC:
		return removeAgyProfile(n.home, string(change.ID), n.drainAgyProfile, clearAgyProfileSignInAndIndex)
	default:
		return agyProfilesRefusal("invalid_request", "Unknown Antigravity profile operation.")
	}
}

func clearAgyProfileSignInAndIndex(root *os.Root, id string) error {
	home, err := openAgyVirtualHome(root, id, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer home.Close()
	data, err := openAgyProfileData(home, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer data.Close()
	for _, name := range []string{agyProfileToken, agyUnifiedTokenFile, agyUnifiedSessionFile, "conversations", "conversation_summaries.db", "conversation_summaries.db-shm", "conversation_summaries.db-wal", "conversation_summaries.db-journal"} {
		if err := data.RemoveAll(name); err != nil {
			return err
		}
	}
	return nil
}

func agyProfileLabel(label *string) string {
	if label == nil {
		return ""
	}
	return strings.TrimSpace(*label)
}

func patchAgyProfiles(home string, change assistantwire.AgyProfileChange, drain func(string) error) error {
	root, err := openAgyProfileRegistry(home, change.PoolMode != "")
	if err != nil {
		return err
	}
	defer root.Close()
	lock, err := lockAgyProfiles(root, ".profiles.lock")
	if err != nil {
		return err
	}
	defer lock.Close()
	if change.PoolMode != "" {
		return writeAgyProfileFile(root, agyPoolModeFile, change.PoolMode)
	}
	profiles, err := readAgyProfiles(root)
	if err != nil {
		return err
	}
	idx := slices.IndexFunc(profiles, func(p agyProfile) bool { return p.ID == string(change.ID) })
	if idx < 0 {
		return agyProfilesRefusal("not_found", "Antigravity profile not found.")
	}
	if change.DisplayName != nil {
		profiles[idx].DisplayName = cmp.Or(agyProfileLabel(change.DisplayName), string(change.ID))
	}
	if change.Enabled != proto.BoolUnset {
		profiles[idx].Enabled = change.Enabled == proto.BoolTrue
	}
	if err := writeAgyProfiles(root, profiles); err != nil {
		return err
	}
	if change.Enabled == proto.BoolFalse && drain != nil {
		return drain(string(change.ID))
	}
	return nil
}

func (n *Node) agyProfilesView() (assistantwire.AgyProfiles, error) {
	profiles, err := loadAgyProfiles(n.home)
	if err != nil {
		return assistantwire.AgyProfiles{}, err
	}
	mode := readAgyPoolMode(n.home)
	out := assistantwire.AgyProfiles{PoolMode: mode}
	seen := map[string]string{}
	dataDir, _ := n.agyDataRootForEnv(nil)
	identity, signedIn, _ := readAgyTokenFileState(filepath.Join(dataDir, agyProfileToken))
	isolation := "file"
	if !signedIn {
		if keychain, ok := strings.CutPrefix(agyKeychainStampFn(), "keychain:"); ok && keychain != "none" && keychain != "" {
			identity, signedIn, isolation = keychain, true, "keychain"
		}
	}
	out.Profiles = append(out.Profiles, assistantwire.AgyProfileView{
		Launcher: "agy", Enabled: proto.BoolTrue, SignedIn: proto.BoolOf(signedIn), PoolMode: mode, IsolationMode: isolation,
	})
	if key := agyProfileBinding(identity, signedIn); key != "" {
		seen[key] = "agy"
	}
	slices.SortFunc(profiles, func(a, b agyProfile) int {
		return cmp.Or(cmp.Compare(a.Priority, b.Priority), cmp.Compare(a.ID, b.ID))
	})
	for _, profile := range profiles {
		identity, signedIn, _ := readAgyProfileSignIn(n.home, profile.ID)
		name := agyProfilePrefix + profile.ID
		login := "personad node agy-profile login " + profile.ID
		view := assistantwire.AgyProfileView{
			ID: proto.AgyProfileID(profile.ID), DisplayName: profile.DisplayName, Launcher: name, Enabled: proto.BoolOf(profile.Enabled),
			SignedIn: proto.BoolOf(signedIn), PoolMode: mode, IsolationMode: "file", LoginCommand: login,
			HeadlessLoginCommand: login + " --no-browser",
		}
		if key := agyProfileBinding(identity, signedIn); key != "" {
			view.DuplicateOf = seen[key]
			if view.DuplicateOf == "" {
				seen[key] = name
			}
		}
		out.Profiles = append(out.Profiles, view)
	}
	return out, nil
}

func readAgyPoolMode(home string) assistantwire.AgyPoolMode {
	if root, err := openAgyProfileRegistry(home, false); err == nil {
		defer root.Close()
		if info, err := root.Lstat(agyPoolModeFile); err == nil && info.Mode().IsRegular() && info.Size() <= 64 {
			var mode assistantwire.AgyPoolMode
			if data, err := root.ReadFile(agyPoolModeFile); err == nil && json.Unmarshal(data, &mode) == nil && mode.CrossAccount() {
				return mode
			}
		}
	}
	return assistantwire.AgyPoolExplicit
}
