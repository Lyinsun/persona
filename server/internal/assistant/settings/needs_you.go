package settings

import (
	"errors"
	"strings"
	"unicode/utf8"
)

const (
	// BranchAskUserOwnerDirect keeps the legacy behavior: non-main ask_user calls push a card directly to the owner.
	BranchAskUserOwnerDirect = "owner_direct"
	// BranchAskUserRouteToMain prevents non-main ask_user calls from pushing blocking phone cards or creating
	// todo_ask_* rows; instead, a non-blocking summary is routed to the main conversation for convergence.
	BranchAskUserRouteToMain = "route_to_main"
	// BranchAskUserGuidanceMaxRunes bounds custom guidance returned to branch sessions under route_to_main.
	BranchAskUserGuidanceMaxRunes = 600
)

// Enabled resolves opt-in controls without changing legacy profiles.
func Enabled(v *bool) bool { return v != nil && *v }

// TTLHours resolves the disabled default. Validation happens at the owner API.
func TTLHours(v *int) int {
	if v == nil {
		return 0
	}
	return *v
}

// ValidateAskTTL bounds a configurable question lifetime in hours.
func ValidateAskTTL(v *int) error {
	if v != nil && (*v < 0 || *v > 720) {
		return errors.New("ask_todo_ttl_hours must be between 0 and 720")
	}
	return nil
}

// BranchAskUserMode resolves the effective branch ask_user routing mode, defaulting to owner_direct.
func BranchAskUserMode(v string) string {
	switch strings.TrimSpace(v) {
	case BranchAskUserRouteToMain:
		return BranchAskUserRouteToMain
	default:
		return BranchAskUserOwnerDirect
	}
}

// ValidateBranchAskUserMode validates the owner-configured branch ask_user routing mode.
func ValidateBranchAskUserMode(v string) error {
	switch strings.TrimSpace(v) {
	case "", BranchAskUserOwnerDirect, BranchAskUserRouteToMain:
		return nil
	default:
		return errors.New("branch_ask_user_mode must be owner_direct or route_to_main")
	}
}

// ValidateBranchAskUserGuidance bounds optional custom branch ask_user guidance text.
func ValidateBranchAskUserGuidance(v *string) error {
	if v != nil && utf8.RuneCountInString(strings.TrimSpace(*v)) > BranchAskUserGuidanceMaxRunes {
		return errors.New("branch_ask_user_guidance must be at most 600 characters")
	}
	return nil
}
