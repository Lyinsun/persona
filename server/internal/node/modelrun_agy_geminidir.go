package node

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/lazyre"
)

// An agy that takes the folder it keeps its files in (its ~/.gemini) as a flag gets a fresh folder of its own for each
// model.run that way, and keeps the user's HOME: the hidden top-level --gemini_dir for `agy -p`, and --gemini-dir on
// `agy acp`, which `agy acp --help` lists. A launcher wrapper and the login shell then resolve against the real HOME,
// and on macOS agy finds its keychain sign-in where it is. An agy whose acp help does not list the flag gets the folder
// as HOME/.gemini under a replaced HOME, as before.
const (
	agyTopGeminiDirFlag = "--gemini_dir"
	agyACPGeminiDirFlag = "--gemini-dir"

	agyGeminiDirProbeTimeout = 10 * time.Second
	// agyGeminiDirShellTTL is how long a shell launcher's answer is kept: its agy can change behind the same command.
	agyGeminiDirShellTTL = time.Hour
)

var (
	agyGeminiDirListed = lazyre.New(`--gemini[-_]dir\b`)
	// agyGeminiDirUndefined is agy's flag parser refusing the folder flag: an agy older than the cached answer.
	agyGeminiDirUndefined = lazyre.New(`(?i)flags? provided but not defined:\s*-+gemini[-_]dir`)
)

// errAgyGeminiDirRefused: the agy refused the folder flag, so the run is repeated under a replaced HOME.
var errAgyGeminiDirRefused = errors.New("agy does not take --gemini_dir")

// agyIsolation is where one model.run's agy keeps its files: geminiDir, passed by flag when home is empty, or found by
// agy as home/.gemini under the replaced HOME.
type agyIsolation struct {
	geminiDir string
	home      string
}

func (i agyIsolation) byFlag() bool { return i.home == "" }

// dataDir is agy's data directory inside the folder (antigravity-cli).
func (i agyIsolation) dataDir() string { return filepath.Join(i.geminiDir, "antigravity-cli") }

// topArgs go before agy's own arguments on an `agy -p` style run.
func (i agyIsolation) topArgs() []string {
	if !i.byFlag() {
		return nil
	}
	return []string{agyTopGeminiDirFlag, i.geminiDir}
}

// acpArgs go right after `acp`.
func (i agyIsolation) acpArgs() []string {
	if !i.byFlag() {
		return nil
	}
	return []string{agyACPGeminiDirFlag, i.geminiDir}
}

// prepareAgyIsolation makes the run's folder inside dir: dir/agy-gemini passed by flag, or dir/agy-home/.gemini under
// a replaced HOME. Only the sign-in files, installation_id and builtin are linked from the real data directory, so agy
// writes its conversations, logs and presence there (deleted with dir) and never reads the user's ~/.gemini/config
// (global hooks, MCP servers, skills). copyToken copies the sign-in files instead of linking them.
func prepareAgyIsolation(dir, realData, sourceHome string, copyToken, byFlag bool) (agyIsolation, error) {
	iso := agyIsolation{geminiDir: filepath.Join(dir, "agy-gemini")}
	if !byFlag {
		iso.home = filepath.Join(dir, "agy-home")
		iso.geminiDir = filepath.Join(iso.home, ".gemini")
	}
	isoData := iso.dataDir()
	if err := os.MkdirAll(isoData, 0o700); err != nil {
		return agyIsolation{}, err
	}
	if realData != "" {
		for _, entry := range []string{agyLegacyTokenFile, agyUnifiedTokenFile, agyUnifiedSessionFile, "installation_id", "builtin"} {
			src := filepath.Join(realData, entry)
			st, err := os.Stat(src)
			if err != nil {
				continue
			}
			dst := filepath.Join(isoData, entry)
			if copyToken && (entry == agyLegacyTokenFile || entry == agyUnifiedTokenFile || entry == agyUnifiedSessionFile) {
				if err := copyAgyIsolatedEntry(src, dst, st); err != nil {
					return agyIsolation{}, err
				}
				continue
			}
			if err := os.Symlink(src, dst); err != nil && runtime.GOOS == "windows" {
				_ = copyAgyIsolatedEntry(src, dst, st)
			}
		}
	}
	if !byFlag && runtime.GOOS == "darwin" && sourceHome != "" {
		// Under a replaced HOME, Security.framework looks for login.keychain-db in $HOME/Library/Keychains.
		srcKeychains := filepath.Join(sourceHome, "Library", "Keychains")
		if _, err := os.Stat(srcKeychains); err == nil {
			if err := os.MkdirAll(filepath.Join(iso.home, "Library"), 0o700); err == nil {
				_ = os.Symlink(srcKeychains, filepath.Join(iso.home, "Library", "Keychains"))
			}
		}
	}
	return iso, nil
}

type agyGeminiDirAnswer struct {
	takes bool
	at    time.Time
	ttl   time.Duration
}

var agyGeminiDirAnswers sync.Map // key string -> agyGeminiDirAnswer

// agyGeminiDirProbeFn runs `<agy> acp --help` and gives what it printed; ok is false when it did not run to the end
// (could not start, out of time), so nothing is learned. Tests replace it.
var agyGeminiDirProbeFn = runAgyGeminiDirProbe

// agyGeminiDirTarget is the agy a run starts: a program (bin) or a shell launcher command (shell).
type agyGeminiDirTarget struct {
	bin   string
	shell string
}

func (t agyGeminiDirTarget) key() (string, time.Duration) {
	if t.bin == "" {
		return "shell\x00" + t.shell, agyGeminiDirShellTTL
	}
	key := "bin\x00" + t.bin
	if st, err := os.Stat(t.bin); err == nil {
		key += "\x00" + strconv.FormatInt(st.ModTime().UnixNano(), 10) + "\x00" + strconv.FormatInt(st.Size(), 10)
	}
	return key, 0
}

// agyTakesGeminiDir reports whether the target's agy takes the folder flag, asking it once per binary (path, mtime,
// size) or per shell launcher for an hour. A probe that did not finish answers no for this run and is asked again.
func agyTakesGeminiDir(ctx context.Context, t agyGeminiDirTarget) bool {
	if t.bin == "" && t.shell == "" {
		return false
	}
	key, ttl := t.key()
	if v, ok := agyGeminiDirAnswers.Load(key); ok {
		a := v.(agyGeminiDirAnswer)
		if a.ttl == 0 || time.Since(a.at) < a.ttl {
			return a.takes
		}
	}
	out, ok := agyGeminiDirProbeFn(ctx, t)
	if !ok {
		return false
	}
	takes := agyGeminiDirListed.MatchString(out)
	agyGeminiDirAnswers.Store(key, agyGeminiDirAnswer{takes: takes, at: time.Now(), ttl: ttl})
	return takes
}

// forgetAgyGeminiDir drops the target's answer after its agy refused the flag (it was replaced by an older one).
func forgetAgyGeminiDir(t agyGeminiDirTarget) {
	key, _ := t.key()
	agyGeminiDirAnswers.Delete(key)
}

func runAgyGeminiDirProbe(ctx context.Context, t agyGeminiDirTarget) (string, bool) {
	pctx, cancel := context.WithTimeout(ctx, agyGeminiDirProbeTimeout)
	defer cancel()
	var cmd *exec.Cmd
	if t.bin != "" {
		cmd = exec.CommandContext(pctx, t.bin, "acp", "--help")
		cmd.Env = append(withoutEnv(os.Environ(), []string{"AGY_CLI_DISABLE_AUTO_UPDATE"}), "AGY_CLI_DISABLE_AUTO_UPDATE=true")
		cmd.Dir = os.TempDir()
	} else if runtime.GOOS == "windows" {
		cmd = loginShell(pctx, localEnvironment("AGY_CLI_DISABLE_AUTO_UPDATE", "true", t.shell+" acp --help"))
	} else {
		cmd = loginShell(pctx, "export AGY_CLI_DISABLE_AUTO_UPDATE=true && "+t.shell+" acp --help </dev/null")
	}
	killGroupOnCancel(cmd)
	out, err := cmd.CombinedOutput()
	if pctx.Err() != nil || (err != nil && len(out) == 0) {
		return "", false
	}
	// agy prints its help and exits 0; an agy that exits non-zero on --help still lists its flags. A launcher that could
	// not be run at all (126, 127) said nothing about agy.
	var exitErr *exec.ExitError
	if err != nil && (!errors.As(err, &exitErr) || exitErr.ExitCode() == 126 || exitErr.ExitCode() == 127) {
		return "", false
	}
	return string(out), true
}

// agyGeminiDirRefused reports agy's flag parser refusing --gemini_dir / --gemini-dir in what it printed.
func agyGeminiDirRefused(texts ...string) bool {
	for _, text := range texts {
		if agyGeminiDirUndefined.MatchString(text) {
			return true
		}
	}
	return false
}

// agyProfileIsolatedEnv is an Antigravity account's process environment for a run in iso: the account's file sign-in
// in iso's data directory, and HOME replaced only when agy does not take the folder flag.
func agyProfileIsolatedEnv(base []string, iso agyIsolation, id string) []string {
	if !iso.byFlag() {
		return agyProfileRunEnv(base, iso.home, id)
	}
	env := agyProfileEnv("", id)
	delete(env, "HOME")
	delete(env, "USERPROFILE")
	env["ANTIGRAVITY_CLI_CONFIG_DIR"] = iso.dataDir()
	env["AGY_CLI_DISABLE_AUTO_UPDATE"] = "true"
	return agyProfileProcessEnv(base, env)
}
