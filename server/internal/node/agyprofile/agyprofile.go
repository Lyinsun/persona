// Package agyprofile holds validation, patching, and runtime-drain helpers for
// managed Antigravity profiles.
//
//persona:layer library
package agyprofile

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// ErrDrainAfterCommit marks a drain error that occurred after Enabled=false was
// already written to profiles.json, so RPC callers still notify clients of the
// committed launcher change while surfacing the drain error.
var ErrDrainAfterCommit = errors.New("agy-profile: drain failed after committing disable")

// WrapDrainAfterCommit marks err with ErrDrainAfterCommit while preserving err
// for errors.Is / errors.As callers.
func WrapDrainAfterCommit(err error) error {
	if err == nil {
		return nil
	}
	return errors.Join(ErrDrainAfterCommit, err)
}

// Refusal builds a structured RPC error for profile operations.
func Refusal(code, message string) error {
	return &rpc.Error{Code: code, Message: message}
}

// Label normalizes an optional profile display name.
func Label(label *string) string {
	if label == nil {
		return ""
	}
	return strings.TrimSpace(*label)
}

// ValidateChange checks method-specific constraints for a profile mutation.
func ValidateChange(method string, change assistantwire.AgyProfileChange, validID func(string) bool) error {
	if change.PoolMode != "" {
		if method != assistantwire.AgyProfilesPatchRPC || change.ID != "" || change.DisplayName != nil || change.Enabled != proto.BoolUnset ||
			(change.PoolMode != assistantwire.AgyPoolExplicit && !change.PoolMode.CrossAccount()) {
			return Refusal("invalid_request", "Invalid Antigravity scheduling mode change.")
		}
		if change.PoolMode.CrossAccount() && !change.ConfirmNonIsolated {
			return Refusal("confirmation_required", "Confirm the risks of cross-account scheduling.")
		}
		return nil
	}
	if !validID(string(change.ID)) {
		return Refusal("invalid_request", "Invalid Antigravity profile ID or display name.")
	}
	return nil
}

// ApplyPatch updates the target profile, persists via write, and drains active
// workers when the patch disables the profile.
func ApplyPatch[T any](
	profiles []T,
	change assistantwire.AgyProfileChange,
	idOf func(T) string,
	setName func(*T, string),
	setEnabled func(*T, bool),
	write func([]T) error,
	drain func(string) error,
) error {
	idx := slices.IndexFunc(profiles, func(p T) bool { return idOf(p) == string(change.ID) })
	if idx < 0 {
		return Refusal("not_found", "Antigravity profile not found.")
	}
	if change.DisplayName != nil {
		setName(&profiles[idx], cmp.Or(Label(change.DisplayName), string(change.ID)))
	}
	if change.Enabled != proto.BoolUnset {
		setEnabled(&profiles[idx], change.Enabled == proto.BoolTrue)
	}
	if err := write(profiles); err != nil {
		return err
	}
	if change.Enabled == proto.BoolFalse && drain != nil {
		return WrapDrainAfterCommit(drain(string(change.ID)))
	}
	return nil
}

// DrainPeers asks every local Antigravity runtime peer to drain launcher.
// A nil or failing peer is recorded without skipping remaining healthy peers.
func DrainPeers(ctx context.Context, peers []*rpc.Peer, launcher string) error {
	var drainErr error
	for _, peer := range peers {
		var reply struct {
			Drained bool `json:"drained"`
		}
		if peer == nil || peer.Call(ctx, "runtime.profile_drain", map[string]string{"id": launcher}, &reply) != nil || !reply.Drained {
			drainErr = errors.New("agy-profile: could not stop Antigravity profile workers")
		}
	}
	return drainErr
}
