package agyprofile_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"sync/atomic"
	"testing"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/node/agyprofile"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

func TestValidateChangeRejectsMissingID(t *testing.T) {
	validID := func(id string) bool { return id == "work" }
	for _, method := range []string{
		assistantwire.AgyProfilesAddRPC,
		assistantwire.AgyProfilesPatchRPC,
		assistantwire.AgyProfilesDeleteRPC,
	} {
		err := agyprofile.ValidateChange(method, assistantwire.AgyProfileChange{}, validID)
		var rpcErr *rpc.Error
		if !errors.As(err, &rpcErr) || rpcErr.Code != "invalid_request" {
			t.Fatalf("%s with empty ID = %v, want invalid_request", method, err)
		}
	}
	if err := agyprofile.ValidateChange(assistantwire.AgyProfilesPatchRPC, assistantwire.AgyProfileChange{PoolMode: assistantwire.AgyPoolExplicit}, validID); err != nil {
		t.Fatalf("explicit pool_mode patch rejected: %v", err)
	}
	err := agyprofile.ValidateChange(assistantwire.AgyProfilesPatchRPC, assistantwire.AgyProfileChange{PoolMode: assistantwire.AgyPoolPooled}, validID)
	var rpcErr *rpc.Error
	if !errors.As(err, &rpcErr) || rpcErr.Code != "confirmation_required" {
		t.Fatalf("unconfirmed pooled patch = %v, want confirmation_required", err)
	}
}

func TestApplyPatchDrainsAfterPersistingDisabled(t *testing.T) {
	type entry struct {
		id      string
		name    string
		enabled bool
	}
	stored := []entry{{id: "work", name: "Work", enabled: true}}
	persistedEnabled := true
	failed := errors.New("drain failed")
	var drainCalls atomic.Int32
	write := func(next []entry) error {
		stored = next
		persistedEnabled = next[0].enabled
		return nil
	}
	drain := func(id string) error {
		drainCalls.Add(1)
		if id != "work" {
			t.Fatalf("drain id = %q, want work", id)
		}
		if persistedEnabled {
			t.Fatal("profile was still enabled when drain ran")
		}
		if drainCalls.Load() == 1 {
			return failed
		}
		return nil
	}

	err := agyprofile.ApplyPatch(
		stored,
		assistantwire.AgyProfileChange{ID: "work", Enabled: proto.BoolFalse},
		func(e entry) string { return e.id },
		func(e *entry, s string) { e.name = s },
		func(e *entry, b bool) { e.enabled = b },
		write,
		drain,
	)
	if !errors.Is(err, failed) || !errors.Is(err, agyprofile.ErrDrainAfterCommit) {
		t.Fatalf("first disable err = %v, want %v wrapped with ErrDrainAfterCommit", err, failed)
	}
	if persistedEnabled {
		t.Fatal("disable patch did not persist enabled=false before draining")
	}
	if err := agyprofile.ApplyPatch(
		stored,
		assistantwire.AgyProfileChange{ID: "work", Enabled: proto.BoolFalse},
		func(e entry) string { return e.id },
		func(e *entry, s string) { e.name = s },
		func(e *entry, b bool) { e.enabled = b },
		write,
		drain,
	); err != nil {
		t.Fatalf("retry disable err = %v", err)
	}
	if drainCalls.Load() != 2 {
		t.Fatalf("drain calls = %d, want 2", drainCalls.Load())
	}

	// Renaming or re-enabling must not invoke drain.
	renamed := "Renamed"
	if err := agyprofile.ApplyPatch(
		stored,
		assistantwire.AgyProfileChange{ID: "work", DisplayName: &renamed, Enabled: proto.BoolTrue},
		func(e entry) string { return e.id },
		func(e *entry, s string) { e.name = s },
		func(e *entry, b bool) { e.enabled = b },
		write,
		drain,
	); err != nil {
		t.Fatalf("rename+enable err = %v", err)
	}
	if drainCalls.Load() != 2 || stored[0].name != "Renamed" || !stored[0].enabled {
		t.Fatalf("unexpected state after rename+enable: calls=%d entry=%+v", drainCalls.Load(), stored[0])
	}
}

func TestDrainPeersAttemptsAllLocalRuntimes(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	var drainedCount atomic.Int32
	healthyServer := rpc.New("healthy-srv", c2)
	healthyServer.OnRequest = func(_ context.Context, method string, raw json.RawMessage) (any, error) {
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
	healthyClient := rpc.New("healthy-cli", c1)

	b1, b2 := net.Pipe()
	defer b1.Close()
	defer b2.Close()
	badServer := rpc.New("bad-srv", b2)
	badServer.OnRequest = func(_ context.Context, method string, _ json.RawMessage) (any, error) {
		return map[string]bool{"drained": false}, nil
	}
	badClient := rpc.New("bad-cli", b1)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { _ = healthyServer.Serve(ctx, c2) }()
	go func() { _ = healthyClient.Serve(ctx, c1) }()
	go func() { _ = badServer.Serve(ctx, b2) }()
	go func() { _ = badClient.Serve(ctx, b1) }()

	peers := []*rpc.Peer{nil, badClient, healthyClient}
	const rounds = 16
	for range rounds {
		if err := agyprofile.DrainPeers(ctx, peers, "agy@work"); err == nil {
			t.Fatal("expected drain error when sibling runtimes fail")
		}
	}
	if got := drainedCount.Load(); got != rounds {
		t.Fatalf("healthy runtime drained %d/%d times; DrainPeers aborted early on failing sibling", got, rounds)
	}
}
