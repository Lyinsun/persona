package node

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

// resetAgyGeminiDirAnswers forgets every folder-flag answer for the test: fixtures reuse launcher names.
func resetAgyGeminiDirAnswers(t *testing.T) {
	t.Helper()
	clear := func() {
		agyGeminiDirAnswers.Range(func(k, _ any) bool {
			agyGeminiDirAnswers.Delete(k)
			return true
		})
	}
	clear()
	t.Cleanup(clear)
}

func stubAgyGeminiDirProbe(t *testing.T, probe func(agyGeminiDirTarget) (string, bool)) *int {
	t.Helper()
	resetAgyGeminiDirAnswers(t)
	calls := 0
	old := agyGeminiDirProbeFn
	agyGeminiDirProbeFn = func(_ context.Context, target agyGeminiDirTarget) (string, bool) {
		calls++
		return probe(target)
	}
	t.Cleanup(func() { agyGeminiDirProbeFn = old })
	return &calls
}

func TestAgyTakesGeminiDirAsksOncePerBinary(t *testing.T) {
	help, finished := "  --gemini-dir  Path where Gemini files are stored", true
	calls := stubAgyGeminiDirProbe(t, func(agyGeminiDirTarget) (string, bool) { return help, finished })
	bin := filepath.Join(t.TempDir(), "agy")
	if err := os.WriteFile(bin, []byte("v1"), 0o700); err != nil {
		t.Fatal(err)
	}
	target := agyGeminiDirTarget{bin: bin}
	ctx := context.Background()

	if !agyTakesGeminiDir(ctx, target) || !agyTakesGeminiDir(ctx, target) || *calls != 1 {
		t.Fatalf("listed flag: want yes from one probe, probes=%d", *calls)
	}
	// An updated agy (another size and mtime) is asked again.
	help = "  --agent  Agent for the session"
	if err := os.WriteFile(bin, []byte("version 0"), 0o700); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(bin, later, later); err != nil {
		t.Fatal(err)
	}
	if agyTakesGeminiDir(ctx, target) || *calls != 2 {
		t.Fatalf("replaced agy without the flag: want no from a new probe, probes=%d", *calls)
	}
	// Forgetting the answer (agy refused the flag) asks again.
	forgetAgyGeminiDir(target)
	if agyTakesGeminiDir(ctx, target) || *calls != 3 {
		t.Fatalf("after forget: probes=%d", *calls)
	}
	// A probe that did not finish answers no and is not kept.
	other := agyGeminiDirTarget{bin: filepath.Join(t.TempDir(), "agy")}
	help, finished = "  --gemini-dir", false
	if agyTakesGeminiDir(ctx, other) || agyTakesGeminiDir(ctx, other) || *calls != 5 {
		t.Fatalf("unfinished probe: want no, asked every time, probes=%d", *calls)
	}
	if agyTakesGeminiDir(ctx, agyGeminiDirTarget{}) || *calls != 5 {
		t.Fatal("no target: no probe, no flag")
	}
}

func TestAgyTakesGeminiDirShellLauncherExpires(t *testing.T) {
	calls := stubAgyGeminiDirProbe(t, func(agyGeminiDirTarget) (string, bool) { return "--gemini_dir", true })
	target := agyGeminiDirTarget{shell: "agy-wrapper"}
	if !agyTakesGeminiDir(context.Background(), target) || !agyTakesGeminiDir(context.Background(), target) || *calls != 1 {
		t.Fatalf("shell launcher: probes=%d", *calls)
	}
	key, ttl := target.key()
	agyGeminiDirAnswers.Store(key, agyGeminiDirAnswer{takes: false, at: time.Now().Add(-ttl - time.Second), ttl: ttl})
	if !agyTakesGeminiDir(context.Background(), target) || *calls != 2 {
		t.Fatalf("an expired shell answer is asked again: probes=%d", *calls)
	}
}

func TestRunAgyGeminiDirProbeReadsAcpHelp(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixtures are POSIX scripts")
	}
	dir := t.TempDir()
	write := func(name, body string) agyGeminiDirTarget {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
			t.Fatal(err)
		}
		return agyGeminiDirTarget{bin: p}
	}
	cases := []struct {
		name, body   string
		takes, known bool
	}{
		{"new", `[ "$1 $2" = "acp --help" ] && [ "$AGY_CLI_DISABLE_AUTO_UPDATE" = true ] && echo '  --gemini-dir  Path'`, true, true},
		{"old", `echo '  --agent  Agent'`, false, true},
		{"nonzero", `echo '  --gemini_dir  Path'; exit 2`, true, true},
		{"missing", `echo "$HOME/agy: not found" >&2; exit 127`, false, false},
	}
	for _, tc := range cases {
		target := write(tc.name, tc.body)
		out, known := runAgyGeminiDirProbe(context.Background(), target)
		if known != tc.known || agyGeminiDirListed.MatchString(out) != tc.takes {
			t.Errorf("%s: known=%v out=%q, want known=%v takes=%v", tc.name, known, out, tc.known, tc.takes)
		}
	}
}

func TestAgyProfileIsolatedEnvKeepsHome(t *testing.T) {
	base := []string{"HOME=/real-home", "PATH=/usr/bin", "ANTIGRAVITY_CLI_CONFIG_DIR=/real-home/.gemini/antigravity-cli", "GEMINI_API_KEY=secret"}
	byFlag := agyIsolation{geminiDir: "/run/agy-gemini"}
	env := agyProfileIsolatedEnv(base, byFlag, "alpha")
	for _, want := range []string{"HOME=/real-home", "ANTIGRAVITY_CLI_CONFIG_DIR=" + byFlag.dataDir(), agyFileSignInEnv + "=1",
		"PERSONA_AGY_PROFILE=alpha", "GEMINI_API_KEY=", "AGY_CLI_DISABLE_AUTO_UPDATE=true"} {
		if !slices.Contains(env, want) {
			t.Errorf("by flag: env lacks %q: %q", want, env)
		}
	}
	replaced := agyIsolation{geminiDir: "/run/agy-home/.gemini", home: "/run/agy-home"}
	env = agyProfileIsolatedEnv(base, replaced, "alpha")
	if !slices.Contains(env, "HOME=/run/agy-home") || slices.Contains(env, "HOME=/real-home") ||
		!slices.Contains(env, "ANTIGRAVITY_CLI_CONFIG_DIR="+replaced.dataDir()) {
		t.Errorf("replaced HOME: %q", env)
	}
}

func TestAgyWarmProcessEnvReplacesHomeOnlyWithoutFlag(t *testing.T) {
	base := []string{"HOME=/real-home", "ANTIGRAVITY_CLI_CONFIG_DIR=/x", "AGY_CLI_DISABLE_AUTO_UPDATE=false", "PATH=/usr/bin"}
	env := agyWarmProcessEnv(base, agyIsolation{geminiDir: "/run/agy-gemini"})
	if !slices.Contains(env, "HOME=/real-home") || !slices.Contains(env, "AGY_CLI_DISABLE_AUTO_UPDATE=true") ||
		slices.ContainsFunc(env, func(kv string) bool {
			return strings.HasPrefix(kv, "ANTIGRAVITY_CLI_CONFIG_DIR=") || kv == "AGY_CLI_DISABLE_AUTO_UPDATE=false"
		}) {
		t.Errorf("by flag: %q", env)
	}
	env = agyWarmProcessEnv(base, agyIsolation{geminiDir: "/run/agy-home/.gemini", home: "/run/agy-home"})
	if !slices.Contains(env, "HOME=/run/agy-home") || slices.Contains(env, "HOME=/real-home") {
		t.Errorf("replaced HOME: %q", env)
	}
}

func agyGeminiDirArg(args []string, flag string) string {
	if i := slices.Index(args, flag); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

// An agy whose `acp --help` lists --gemini-dir gets its folder by flag through the shell launcher (a wrapper passing
// "$@" on), warm and cold, with the user's HOME; the folder is the run's own and is gone afterwards.
func TestModelRunAgyPassesGeminiDirWithRealHome(t *testing.T) {
	t.Run("warm", func(t *testing.T) {
		fx := setupFakeAgyWarm(t, nil)
		mustAgyWarmRun(t, fx.node, proto.ModelRunParams{Launcher: "agy", Prompt: "hello"})
		startups := countAgyStartups(t, fx.tracePath)
		if len(startups) != 1 {
			t.Fatalf("startups = %d", len(startups))
		}
		st := startups[0]
		dir := agyGeminiDirArg(st.Args, "--gemini-dir")
		if st.Home != fx.home || dir == "" || dir != st.GeminiDir || strings.HasPrefix(dir, fx.home) {
			t.Fatalf("warm: HOME=%q folder=%q args=%q; want HOME %q and a folder of its own", st.Home, st.GeminiDir, st.Args, fx.home)
		}
		if st.Args[0] != "acp" || !strings.Contains(st.SettingsJSON, `"toolPermission":"strict"`) || st.ConfigDirEnv != "" {
			t.Fatalf("warm: args=%q settings=%s configDir=%q", st.Args, st.SettingsJSON, st.ConfigDirEnv)
		}
		for _, name := range []string{"bin", "last_check.timestamp"} {
			if _, err := os.Lstat(filepath.Join(dir, "antigravity-cli", name)); !os.IsNotExist(err) {
				t.Errorf("warm folder has %s: %v", name, err)
			}
		}
		fx.node.closeAgyModelRunPool()
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("warm folder outlived its worker: %v", err)
		}
	})

	t.Run("cold", func(t *testing.T) {
		fx := setupFakeAgyWarm(t, map[string]string{"FAKE_ACP_MODE": "init_unknown_subcommand"})
		got, err := runModelWithNode(t, fx.node, proto.ModelRunParams{Launcher: "agy", Prompt: "hi"})
		if a, ok := got.(proto.ModelRunAnswer); err != nil || !ok || a.Text != "cold:hi" {
			t.Fatalf("cold: %#v %v", got, err)
		}
		var cold *fakeAgyTraceEvent
		for _, ev := range readFakeTrace(t, fx.tracePath) {
			if ev.Method == "cold_run" {
				cold = &ev
			}
		}
		if cold == nil || len(cold.Args) < 2 || cold.Args[0] != "--gemini_dir" || cold.Args[1] != cold.GeminiDir ||
			cold.Home != fx.home || strings.HasPrefix(cold.GeminiDir, fx.home) {
			t.Fatalf("cold run: %+v", cold)
		}
		if _, err := os.Stat(cold.GeminiDir); !os.IsNotExist(err) {
			t.Errorf("cold folder outlived the run: %v", err)
		}
	})
}

// An agy without the flag keeps the replaced-HOME layout, and an agy that refuses the flag the cached answer promised
// (it was replaced by an older one) gets its run again under a replaced HOME and is asked again.
func TestModelRunAgyWithoutGeminiDirReplacesHome(t *testing.T) {
	replacedHome := func(t *testing.T, ev fakeAgyTraceEvent, fxHome string) {
		t.Helper()
		if ev.Home == fxHome || filepath.Base(ev.Home) != "agy-home" || ev.GeminiDir != filepath.Join(ev.Home, ".gemini") ||
			slices.Contains(ev.Args, "--gemini_dir") || slices.Contains(ev.Args, "--gemini-dir") {
			t.Fatalf("%s: want a replaced HOME and no folder flag: %+v", ev.Method, ev)
		}
	}
	t.Run("warm and cold", func(t *testing.T) {
		fx := setupFakeAgyWarm(t, map[string]string{"FAKE_AGY_NO_GEMINI_DIR": "1"})
		mustAgyWarmRun(t, fx.node, proto.ModelRunParams{Launcher: "agy", Prompt: "hello"})
		replacedHome(t, countAgyStartups(t, fx.tracePath)[0], fx.home)

		fx = setupFakeAgyWarm(t, map[string]string{"FAKE_AGY_NO_GEMINI_DIR": "1", "FAKE_ACP_MODE": "init_unknown_subcommand"})
		got, err := runModelWithNode(t, fx.node, proto.ModelRunParams{Launcher: "agy", Prompt: "hi"})
		if a, ok := got.(proto.ModelRunAnswer); err != nil || !ok || a.Text != "cold:hi" {
			t.Fatalf("cold: %#v %v", got, err)
		}
		for _, ev := range readFakeTrace(t, fx.tracePath) {
			if ev.Method == "cold_run" {
				replacedHome(t, ev, fx.home)
			}
		}
	})

	stale := func(t *testing.T, fx *fakeAgyWarmFixture) agyGeminiDirTarget {
		target := agyGeminiDirTarget{shell: fx.node.launcherForScript("agy")}
		key, ttl := target.key()
		agyGeminiDirAnswers.Store(key, agyGeminiDirAnswer{takes: true, at: time.Now(), ttl: ttl})
		return target
	}
	t.Run("cold refusal", func(t *testing.T) {
		fx := setupFakeAgyWarm(t, map[string]string{"FAKE_AGY_NO_GEMINI_DIR": "1", "FAKE_ACP_MODE": "init_unknown_subcommand"})
		target := stale(t, fx)
		got, err := runModelWithNode(t, fx.node, proto.ModelRunParams{Launcher: "agy", Prompt: "again"})
		if a, ok := got.(proto.ModelRunAnswer); err != nil || !ok || a.Text != "cold:again" {
			t.Fatalf("refused flag: %#v %v", got, err)
		}
		colds := 0
		for _, ev := range readFakeTrace(t, fx.tracePath) {
			if ev.Method == "cold_run" {
				colds++
				replacedHome(t, ev, fx.home)
			}
		}
		if colds != 1 || agyTakesGeminiDir(context.Background(), target) {
			t.Fatalf("colds=%d; the stale answer must be dropped and asked again", colds)
		}
	})
	t.Run("warm refusal", func(t *testing.T) {
		fx := setupFakeAgyWarm(t, map[string]string{"FAKE_AGY_NO_GEMINI_DIR": "1"})
		stale(t, fx)
		got, err := runModelWithNode(t, fx.node, proto.ModelRunParams{Launcher: "agy", Prompt: "first"})
		if a, ok := got.(proto.ModelRunAnswer); err != nil || !ok || a.Text != "cold:first" {
			t.Fatalf("refused flag goes cold this once: %#v %v", got, err)
		}
		if fx.node.agyPool().isUnsupported("shell:" + fx.node.launcherForScript("agy")) {
			t.Fatal("a refused folder flag must not mark warm reuse unsupported")
		}
		mustAgyWarmRun(t, fx.node, proto.ModelRunParams{Launcher: "agy", Prompt: "second"})
		startups := countAgyStartups(t, fx.tracePath)
		replacedHome(t, startups[len(startups)-1], fx.home)
	})
}
