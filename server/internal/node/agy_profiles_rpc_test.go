package node

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

func TestAgyProfileCLIRemovalDrainsBeforePurge(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("requires a private Unix socket")
	}
	home := shortHome(t)
	node := &Node{home: home}
	listener, err := node.listenOnce(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	for _, purge := range []bool{false, true} {
		addAgyProfileFixture(t, home, "work")
		if node.drainDisabledAgyProfile("work") {
			t.Fatal("the local socket may not drain enabled profiles")
		}
		ctx, done := node.trackAgyProfileCall(t.Context(), "work")
		go func() {
			<-ctx.Done()
			done()
		}()
		if err := RemoveAgyProfile(home, "work", purge); err != nil {
			t.Fatal(err)
		}
		if ctx.Err() == nil {
			t.Fatal("CLI removal left a request running")
		}
		_, err := os.Stat(agyProfileHome(home, "work"))
		if purge && !os.IsNotExist(err) || !purge && err != nil {
			t.Fatalf("purge %t: %v", purge, err)
		}
	}
}

func TestAgyProfileDeletionStopsOnlyItsWorkers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture needs a Unix shell")
	}
	gate, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Close()
	fixture := setupFakeAgyWarm(t, map[string]string{"FAKE_ACP_GATE_ADDR": gate.Addr().String()})
	node := fixture.node
	for _, id := range []string{"work", "other"} {
		addAgyProfileFixture(t, fixture.home, id)
		token := filepath.Join(agyProfileData(agyProfileHome(fixture.home, id)), agyProfileToken)
		writeAgyProfileFixture(t, token, `{"refresh_token":"fixture"}`)
		mustAgyWarmRun(t, node, proto.ModelRunParams{Launcher: "agy@" + id, Prompt: "hello"})
	}
	before := node.agyPool().workerPIDs()
	finished := make(chan error, 1)
	go func() {
		_, err := runModelWithNode(t, node, proto.ModelRunParams{Launcher: "agy@work", Prompt: "BLOCK_GATE_1"})
		finished <- err
	}()
	if err := gate.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	conn, err := gate.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := node.changeAgyProfiles(assistantwire.AgyProfilesDeleteRPC, assistantwire.AgyProfileChange{ID: "work"}); err != nil {
		t.Fatal(err)
	}
	if err := <-finished; err == nil {
		t.Fatal("active request survived deletion")
	}
	after := node.agyPool().workerPIDs()
	if after["agy-profile:work"] != 0 || after["agy-profile:other"] == 0 || after["agy-profile:other"] != before["agy-profile:other"] {
		t.Fatalf("workers before %v, after %v", before, after)
	}
	if _, err := node.agyChannelFor(t.Context(), "agy@work"); err == nil {
		t.Fatal("deleted profile still accepts requests")
	}
}

func TestAgyProfileDeletionWaitsForDrainBeforeCleanup(t *testing.T) {
	home := t.TempDir()
	addAgyProfileFixture(t, home, "work")
	token := filepath.Join(agyProfileData(agyProfileHome(home, "work")), agyProfileToken)
	writeAgyProfileFixture(t, token, `{"refresh_token":"fixture"}`)
	failed := errors.New("drain failed")
	err := removeAgyProfile(home, "work", func(id string) error {
		if _, err := enabledAgyProfileEnv(home, id); err == nil {
			t.Fatal("accepted a new request while draining")
		}
		return failed
	}, clearAgyProfileSignInAndIndex)
	if !errors.Is(err, failed) {
		t.Fatalf("drain error = %v", err)
	}
	if _, err := os.Stat(token); err != nil {
		t.Fatal("deleted credentials while workers might still be running")
	}
	node := &Node{home: home}
	if err := node.changeAgyProfiles(assistantwire.AgyProfilesDeleteRPC, assistantwire.AgyProfileChange{ID: "work"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(token); !os.IsNotExist(err) {
		t.Fatalf("retry left credentials on disk: %v", err)
	}
}

func TestAgyProfilesRPC(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ANTIGRAVITY_CLI_CONFIG_DIR", agyProfileData(home))
	n := &Node{home: home}
	call := func(method, body string) assistantwire.AgyProfiles {
		t.Helper()
		response, err := n.agyProfilesCall(method, json.RawMessage(body))
		if err != nil {
			t.Fatal(err)
		}
		return response.(assistantwire.AgyProfiles)
	}
	if view := call(assistantwire.AgyProfilesListRPC, "{}"); view.PoolMode != assistantwire.AgyPoolExplicit || len(view.Profiles) != 1 {
		t.Fatalf("initial view: %+v", view)
	}
	if _, err := n.agyProfilesCall(assistantwire.AgyProfilesPatchRPC, json.RawMessage(`{"pool_mode":"pooled"}`)); err == nil {
		t.Fatal("saved a cross-account mode without confirmation")
	}
	if _, err := n.agyProfilesCall(assistantwire.AgyProfilesAddRPC, json.RawMessage(`{"id":"invalid;command"}`)); err == nil {
		t.Fatal("accepted invalid ID")
	}
	if view := call(assistantwire.AgyProfilesPatchRPC, `{"pool_mode":"pooled","confirm_non_isolated":true}`); view.PoolMode != assistantwire.AgyPoolPooled {
		t.Fatalf("mode was not saved: %+v", view)
	}
	if err := os.MkdirAll(filepath.Join(agyProfileData(home), "brain"), 0o700); err != nil {
		t.Fatal(err)
	}
	artifact := filepath.Join(agyProfileData(home), "brain", "artifact")
	writeAgyProfileFixture(t, artifact, "preserve")
	for _, id := range []string{"alpha", "beta"} {
		call(assistantwire.AgyProfilesAddRPC, `{"id":"`+id+`"}`)
		data := agyProfileData(agyProfileHome(home, id))
		writeAgyProfileFixture(t, filepath.Join(data, agyProfileToken),
			`{"id_token_email":"fixture`+"@"+`example.test","refresh_token":"secret-marker-`+id+`"}`)
		writeAgyProfileFixture(t, filepath.Join(data, "conversation_summaries.db"), "private")
	}
	view := call(assistantwire.AgyProfilesPatchRPC, `{"id":"beta","display_name":"Work","enabled":false}`)
	beta := view.Profiles[2]
	if beta.Enabled != proto.BoolFalse || beta.SignedIn != proto.BoolTrue ||
		beta.DuplicateOf != "agy@alpha" || beta.DisplayName != "Work" || !strings.HasSuffix(beta.HeadlessLoginCommand, "beta --no-browser") {
		t.Fatalf("unexpected profile: %+v", beta)
	}
	wire, err := json.Marshal(view)
	if err != nil || strings.Contains(string(wire), "example.test") || strings.Contains(string(wire), "secret-marker") {
		t.Fatalf("credential material escaped: %q, %v", wire, err)
	}
	view = call(assistantwire.AgyProfilesDeleteRPC, `{"id":"alpha"}`)
	if len(view.Profiles) != 2 || view.Profiles[1].DuplicateOf != "" {
		t.Fatalf("deleted profile stayed visible: %+v", view.Profiles)
	}
	data := agyProfileData(agyProfileHome(home, "alpha"))
	for _, name := range []string{agyProfileToken, "conversation_summaries.db"} {
		if _, err := os.Stat(filepath.Join(data, name)); !os.IsNotExist(err) {
			t.Fatalf("%s was not cleared: %v", name, err)
		}
	}
	if got, err := os.ReadFile(artifact); err != nil || string(got) != "preserve" {
		t.Fatalf("shared artifact was affected: %q, %v", got, err)
	}

	// Unified token pair (agy 1.5.31+) is detected on status and removed on delete.
	call(assistantwire.AgyProfilesAddRPC, `{"id":"gamma"}`)
	gammaData := agyProfileData(agyProfileHome(home, "gamma"))
	writeAgyProfileFixture(t, filepath.Join(gammaData, agyUnifiedTokenFile),
		`{"id_token_email":"gamma@example.test","unified":true,"token":{"refresh_token":"secret-marker-gamma"}}`)
	writeAgyProfileFixture(t, filepath.Join(gammaData, agyUnifiedSessionFile), "")
	view = call(assistantwire.AgyProfilesListRPC, `{}`)
	var gamma *assistantwire.AgyProfileView
	for i := range view.Profiles {
		if view.Profiles[i].ID == "gamma" {
			gamma = &view.Profiles[i]
			break
		}
	}
	if gamma == nil || gamma.SignedIn != proto.BoolTrue {
		t.Fatalf("unified-token profile not reported signed in: %+v", view.Profiles)
	}
	call(assistantwire.AgyProfilesDeleteRPC, `{"id":"gamma"}`)
	for _, name := range []string{agyUnifiedTokenFile, agyUnifiedSessionFile} {
		if _, err := os.Stat(filepath.Join(gammaData, name)); !os.IsNotExist(err) {
			t.Fatalf("%s was not cleared on profile delete: %v", name, err)
		}
	}
}

func TestAgyProfileDisablePatchStopsOnlyItsWorkers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture needs a Unix shell")
	}
	gate, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Close()
	fixture := setupFakeAgyWarm(t, map[string]string{"FAKE_ACP_GATE_ADDR": gate.Addr().String()})
	node := fixture.node
	for _, id := range []string{"work", "other"} {
		addAgyProfileFixture(t, fixture.home, id)
		token := filepath.Join(agyProfileData(agyProfileHome(fixture.home, id)), agyProfileToken)
		writeAgyProfileFixture(t, token, `{"refresh_token":"fixture"}`)
		mustAgyWarmRun(t, node, proto.ModelRunParams{Launcher: "agy@" + id, Prompt: "hello"})
	}
	before := node.agyPool().workerPIDs()
	finished := make(chan error, 1)
	go func() {
		_, err := runModelWithNode(t, node, proto.ModelRunParams{Launcher: "agy@work", Prompt: "BLOCK_GATE_1"})
		finished <- err
	}()
	if err := gate.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	conn, err := gate.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	if err := node.changeAgyProfiles(assistantwire.AgyProfilesPatchRPC, assistantwire.AgyProfileChange{
		ID:      "work",
		Enabled: proto.BoolFalse,
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-finished:
		if err == nil {
			t.Fatal("active request survived profile disable")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for disabled profile's active request to stop")
	}
	after := node.agyPool().workerPIDs()
	if after["agy-profile:work"] != 0 || after["agy-profile:other"] == 0 || after["agy-profile:other"] != before["agy-profile:other"] {
		t.Fatalf("workers before %v, after %v", before, after)
	}
	if _, err := os.Stat(filepath.Join(agyProfileData(agyProfileHome(fixture.home, "work")), agyProfileToken)); err != nil {
		t.Fatalf("disabling profile removed credentials: %v", err)
	}
	// Renaming an enabled profile must not stop its warm worker.
	renamed := "Other Renamed"
	if err := node.changeAgyProfiles(assistantwire.AgyProfilesPatchRPC, assistantwire.AgyProfileChange{
		ID:          "other",
		DisplayName: &renamed,
	}); err != nil {
		t.Fatal(err)
	}
	afterRename := node.agyPool().workerPIDs()
	if afterRename["agy-profile:other"] != before["agy-profile:other"] {
		t.Fatalf("renaming profile stopped its worker: before %v, after %v", before, afterRename)
	}
}

func TestAgyProfileDrainAttemptsAllLocalRuntimes(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	var drainedCount atomic.Int32
	serverPeer := rpc.New("srv", c2)
	serverPeer.OnRequest = func(_ context.Context, method string, raw json.RawMessage) (any, error) {
		if method == "runtime.profile_drain" {
			var p struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(raw, &p) == nil && p.ID == "agy@work" {
				drainedCount.Add(1)
			}
			return map[string]bool{"drained": true}, nil
		}
		return nil, nil
	}
	clientPeer := rpc.New("cli", c1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { _ = serverPeer.Serve(ctx, c2) }()
	go func() { _ = clientPeer.Serve(ctx, c1) }()

	rt := &runtimeRegistry{conns: map[int]*runtimeConn{
		1: {serial: 1, localAgy: true, ready: true, peer: nil},
		2: {serial: 2, localAgy: true, ready: true, peer: nil},
		3: {serial: 3, localAgy: true, ready: true, peer: clientPeer},
	}}
	n := &Node{runtimes: rt}
	const rounds = 16
	for range rounds {
		if err := n.drainAgyProfile("work"); err == nil {
			t.Fatal("expected drain error when a local AGY runtime has no peer")
		}
	}
	if got := drainedCount.Load(); got != rounds {
		t.Fatalf("healthy runtime drained %d/%d times; drainAgyProfile aborted early on failing sibling runtime", got, rounds)
	}
}

func TestAgyProfilesRPCRejectsMissingID(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ANTIGRAVITY_CLI_CONFIG_DIR", agyProfileData(home))
	n := &Node{home: home}
	for _, method := range []string{
		assistantwire.AgyProfilesAddRPC,
		assistantwire.AgyProfilesPatchRPC,
		assistantwire.AgyProfilesDeleteRPC,
	} {
		_, err := n.agyProfilesCall(method, json.RawMessage(`{}`))
		var rpcErr *rpc.Error
		if !errors.As(err, &rpcErr) || rpcErr.Code != "invalid_request" {
			t.Fatalf("%s with empty ID = %v, want invalid_request", method, err)
		}
	}
}

func TestAgyProfileDisablePatchDrainsAfterPersistingDisabled(t *testing.T) {
	home := t.TempDir()
	addAgyProfileFixture(t, home, "work")
	failed := errors.New("drain failed")
	var calls atomic.Int32
	drain := func(id string) error {
		calls.Add(1)
		if _, err := enabledAgyProfileEnv(home, id); err == nil {
			t.Fatal("profile was still enabled when drain ran")
		}
		if calls.Load() == 1 {
			return failed
		}
		return nil
	}
	err := patchAgyProfiles(home, assistantwire.AgyProfileChange{ID: "work", Enabled: proto.BoolFalse}, drain)
	if !errors.Is(err, failed) {
		t.Fatalf("first disable err = %v, want %v", err, failed)
	}
	if err := patchAgyProfiles(home, assistantwire.AgyProfileChange{ID: "work", Enabled: proto.BoolFalse}, drain); err != nil {
		t.Fatalf("retry disable err = %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("drain calls = %d, want 2", calls.Load())
	}
}
