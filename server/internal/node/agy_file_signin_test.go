package node

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/node/agygeminidir"
	"github.com/nwverse/persona/server/internal/proto"
)

// An agy the node starts from the login session stays on the token file other agy sessions use: saving a token to
// the OS keyring would make agy delete that file (#19904).

// agyTokenHome is a HOME whose agy data directory holds a token file when token is true.
func agyTokenHome(t *testing.T, token bool) (home, dataDir string) {
	t.Helper()
	home = t.TempDir()
	dataDir = filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if token {
		if err := os.WriteFile(filepath.Join(dataDir, "antigravity-oauth-token"), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return home, dataDir
}

func fileSignInValues(env []string) []string {
	var out []string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, agyFileSignInEnv+"="); ok {
			out = append(out, v)
		}
	}
	return out
}

func TestAgyKeepsFileSignIn(t *testing.T) {
	_, withToken := agyTokenHome(t, true)
	_, without := agyTokenHome(t, false)
	if !agyKeepsFileSignIn(nil, withToken) {
		t.Error("a data directory with a token file must keep agy on it")
	}
	if agyKeepsFileSignIn(nil, without) {
		t.Error("without a token file agy must pick its own store")
	}
	for _, value := range []string{"", "0", "1"} {
		if agyKeepsFileSignIn([]string{agyFileSignInEnv + "=" + value}, withToken) {
			t.Errorf("an explicit %q must win", value)
		}
	}

	if runtime.GOOS == "windows" {
		return // creating a symlink needs a privilege there
	}
	_, linked := agyTokenHome(t, false)
	target := filepath.Join(withToken, "antigravity-oauth-token")
	if err := os.Symlink(target, filepath.Join(linked, "antigravity-oauth-token")); err != nil {
		t.Fatal(err)
	}
	if !agyKeepsFileSignIn(nil, linked) {
		t.Error("a linked token file counts")
	}
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if agyKeepsFileSignIn(nil, linked) {
		t.Error("a dangling link does not count")
	}
}

// agyTokenIso is a model.run folder whose data directory links a token file when token is true.
func agyTokenIso(t *testing.T, token, byFlag bool) agygeminidir.Isolation {
	t.Helper()
	_, data := agyTokenHome(t, token)
	iso, err := agygeminidir.Prepare(t.TempDir(), data, "", agySignInFiles, byFlag)
	if err != nil {
		t.Fatal(err)
	}
	return iso
}

func TestAgyWarmProcessEnvKeepsFileSignIn(t *testing.T) {
	withToken, without := agyTokenIso(t, true, true), agyTokenIso(t, false, false)
	base := []string{"PATH=/usr/bin", "HOME=/real-home"}
	if got := fileSignInValues(agyWarmProcessEnv(base, withToken)); !slices.Equal(got, []string{"1"}) {
		t.Errorf("isolated home with a token file: %v, want [1]", got)
	}
	if got := fileSignInValues(agyWarmProcessEnv(base, without)); len(got) != 0 {
		t.Errorf("isolated home without a token file: %v, want none", got)
	}
	explicit := append(slices.Clone(base), agyFileSignInEnv+"=0")
	if got := fileSignInValues(agyWarmProcessEnv(explicit, withToken)); !slices.Equal(got, []string{"0"}) {
		t.Errorf("explicit value: %v, want [0]", got)
	}
	if !slices.Contains(agyWarmProcessEnv(base, withToken), "HOME=/real-home") || !slices.Contains(agyWarmProcessEnv(base, without), "HOME="+without.Home()) {
		t.Error("HOME is replaced only for an agy without the folder flag")
	}
}

func TestAgyWarmShellLauncherKeepsFileSignIn(t *testing.T) {
	t.Setenv(agyFileSignInEnv, "")
	os.Unsetenv(agyFileSignInEnv)
	for _, token := range []bool{true, false} {
		cmd, err := (&Node{}).buildAgyWarmCmd(proto.ModelRunParams{Launcher: "agy"}, false, agyWarmLaunch{}, t.TempDir(), agyTokenIso(t, token, token))
		if err != nil {
			t.Fatal(err)
		}
		script := strings.Join(cmd.Args, " ")
		if got := strings.Contains(script, agyFileSignInEnv+`="${`); got != token {
			t.Errorf("token file %v: script sets %s: %v\n%s", token, agyFileSignInEnv, got, script)
		}
	}
}

func TestAgyUsageCommandKeepsFileSignIn(t *testing.T) {
	t.Setenv("ANTIGRAVITY_CLI_CONFIG_DIR", "")
	os.Unsetenv("ANTIGRAVITY_CLI_CONFIG_DIR")
	t.Setenv(agyFileSignInEnv, "")
	os.Unsetenv(agyFileSignInEnv)
	launcher := agyUsageLauncher{name: "agy", path: "/bin/true"}
	dir := t.TempDir()

	home, _ := agyTokenHome(t, true)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	withToken := agyUsageCommand(context.Background(), launcher, "log", dir)
	if got := fileSignInValues(withToken.Env); !slices.Equal(got, []string{"1"}) {
		t.Errorf("default data directory with a token file: %v, want [1]", got)
	}
	if runtime.GOOS != "windows" && !slices.Contains(withToken.Env, "PWD="+dir) {
		t.Errorf("an environment set for the variable must still carry PWD=%s", dir)
	}

	home, _ = agyTokenHome(t, false)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	cmd := agyUsageCommand(context.Background(), launcher, "log", dir)
	if cmd.Env != nil {
		t.Errorf("without a token file the command must inherit the environment, got Env %v", fileSignInValues(cmd.Env))
	}

	_, configured := agyTokenHome(t, true)
	t.Setenv("ANTIGRAVITY_CLI_CONFIG_DIR", configured)
	if got := fileSignInValues(agyUsageCommand(context.Background(), launcher, "log", dir).Environ()); !slices.Equal(got, []string{"1"}) {
		t.Errorf("configured data directory with a token file: %v, want [1]", got)
	}
}

func TestAgyFileSignInAssignmentLetsAnExplicitValueWin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh")
	}
	_, dataDir := agyTokenHome(t, true)
	a := agyFileSignInAssignment(dataDir)
	if a == "" {
		t.Fatal("a data directory with a token file needs the assignment")
	}
	for _, c := range []struct{ preset, want string }{{"unset " + agyFileSignInEnv, "1"}, {agyFileSignInEnv + "=0", "0"}, {agyFileSignInEnv + "=", ""}} {
		out, err := exec.Command("/bin/sh", "-c", c.preset+"; export "+a+"; printf %s \"$"+agyFileSignInEnv+"\"").Output()
		if err != nil {
			t.Fatal(err)
		}
		if string(out) != c.want {
			t.Errorf("%s: got %q, want %q", c.preset, out, c.want)
		}
	}
	_, without := agyTokenHome(t, false)
	if a := agyFileSignInAssignment(without); a != "" {
		t.Errorf("without a token file: %q, want none", a)
	}
}

func TestAgyLauncherModelsKeepsFileSignIn(t *testing.T) {
	t.Setenv("ANTIGRAVITY_CLI_CONFIG_DIR", "")
	os.Unsetenv("ANTIGRAVITY_CLI_CONFIG_DIR")
	for _, token := range []bool{true, false} {
		home, _ := agyTokenHome(t, token)
		cmd, err := (&Node{home: home}).agentModelsCommand(context.Background(), "agy", agyAgent, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		script := strings.Join(cmd.Args, " ")
		if got := strings.Contains(script, "export "+agyFileSignInEnv+`="${`); got != token {
			t.Errorf("token file %v: models script keeps the file sign-in: %v\n%s", token, got, script)
		}
	}
}

func TestAgyUnifiedTokenFileSupport(t *testing.T) {
	home, dataDir := agyTokenHome(t, false)
	unifiedPath := filepath.Join(dataDir, agyUnifiedTokenFile)
	sessionPath := filepath.Join(dataDir, agyUnifiedSessionFile)
	legacyPath := filepath.Join(dataDir, agyLegacyTokenFile)

	unifiedJSON := `{"id_token_email":"unified@example.com","unified":true,"token":{"access_token":"at-u","refresh_token":"rt-u"}}`
	legacyJSON := `{"id_token_email":"legacy@example.com","token":{"access_token":"at-l","refresh_token":"rt-l"}}`

	// Unified token without session marker is inactive in agy 1.5.31.
	if err := os.WriteFile(unifiedPath, []byte(unifiedJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if agyKeepsFileSignIn(nil, dataDir) {
		t.Fatal("unified token without session marker must not activate file sign-in")
	}
	if _, _, exists := readAgyTokenFileState(legacyPath); exists {
		t.Fatal("unified token without session marker must not resolve as active")
	}

	// Adding the session marker activates antigravity-oauth-token-unified.
	if err := os.WriteFile(sessionPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if !agyKeepsFileSignIn(nil, dataDir) {
		t.Fatal("unified token + session marker must keep agy on file storage")
	}
	wantUnified := agySignInIdentity(unifiedJSON)
	if id, valid, exists := readAgyTokenFileState(legacyPath); !exists || !valid || id != wantUnified {
		t.Fatalf("readAgyTokenFileState(unified) = (%q, %v, %v), want (%q, true, true)", id, valid, exists, wantUnified)
	}

	// Unified + session takes precedence over legacy when both exist.
	if err := os.WriteFile(legacyPath, []byte(legacyJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if id, valid, exists := readAgyTokenFileState(legacyPath); !exists || !valid || id != wantUnified {
		t.Fatalf("readAgyTokenFileState(both) = (%q, %v, %v), want (%q, true, true)", id, valid, exists, wantUnified)
	}

	// The model.run folder links both unified files so agy 1.5.31 reads them.
	n := &Node{home: home}
	for _, byFlag := range []bool{false, true} {
		iso, err := agygeminidir.Prepare(t.TempDir(), dataDir, home, agySignInFiles, byFlag)
		for _, name := range []string{agyUnifiedTokenFile, agyUnifiedSessionFile} {
			if _, statErr := os.Stat(filepath.Join(iso.DataDir(), name)); err != nil || statErr != nil {
				t.Errorf("flag=%v: missing %s in the model.run folder: %v %v", byFlag, name, err, statErr)
			}
		}
	}

	// Secret and path guards protect unified token files just like the legacy file.
	for _, name := range []string{agyUnifiedTokenFile, agyUnifiedSessionFile} {
		p := filepath.Join(dataDir, name)
		if !n.agentSecret(p) {
			t.Errorf("agentSecret(%s) = false, want true", name)
		}
		if err := n.offLimits(p); err == nil {
			t.Errorf("offLimits(%s) = nil, want error", name)
		}
	}
	denyEntries := n.inboxSecretDenyEntries(true)
	for _, name := range []string{agyUnifiedTokenFile, agyUnifiedSessionFile} {
		want := filepath.Join(dataDir, name)
		if !slices.ContainsFunc(denyEntries, func(e inboxSecretEntry) bool { return e.path == want }) {
			t.Errorf("inboxSecretDenyEntries missing %s", want)
		}
	}
}
