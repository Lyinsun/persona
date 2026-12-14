package extwire

import (
	"encoding/json"
	"fmt"
	"reflect"
	"time"

	"github.com/nwverse/persona/sdk/go/wire"
	"github.com/nwverse/persona/server/internal/buswire"
)

// These methods run in the extension process.
const (
	MethodAuthRelayComplete = "auth_relay.complete"
	MethodSecretsDescribe   = "secrets.describe"
	MethodSecretsResolve    = "secrets.resolve"
	MethodSecretsStore      = "secrets.store"
	MethodUIAction          = "ui.action"
	MethodUIQuery           = "ui.query"
	MethodUIImage           = "ui.image"
	MethodSettingsCheck     = "settings.check"
	MethodShortcutRun       = "shortcut.run"
	MethodOffloadCancel     = "offload.cancel"
	MethodMemoryEntries     = "memory.entries"
	MethodAuthStatus        = "auth.status"
	MethodAuthStep          = "auth.step"
	MethodAuthLogout        = "auth.logout"

	MethodUIPageDispose        = "ui.page.dispose"
	MethodUIPageSuspend        = "ui.page.suspend"
	MethodUIPageSupported      = "ui.page.supported"
	MethodAssistantCredentials = "assistant.credentials"
	MethodAssistantSummary     = "assistant.summary"
	MethodAssistantGateRules   = "assistant.gate_rules"

	MethodProviderModels       = "provider.models"
	MethodModelChannelDescribe = "model_channel.describe"
	EventModelChannelChanged   = "model_channel.changed"
	MethodUpgradePrepare       = "upgrade.prepare"
	MethodUpgradeHealth        = "upgrade.health"

	// ModelChannelDescribeTimeout bounds one model_channel.describe RPC call.
	ModelChannelDescribeTimeout = 10 * time.Second
	// ModelChannelDescribeMaxBytes caps one model_channel.describe response payload (512 KiB).
	ModelChannelDescribeMaxBytes = 512 << 10
)

var (
	AuthRelayCompleteMethod = buswire.Method[wire.AuthRelayCompleteParams, wire.AuthRelayResult]{Name: MethodAuthRelayComplete}
	SecretsDescribeMethod   = buswire.Method[wire.SecretsDescribeParams, wire.SecretsDescribeResult]{Name: MethodSecretsDescribe}
	SecretsResolveMethod    = buswire.Method[wire.SecretsResolveParams, wire.SecretsResolveResult]{Name: MethodSecretsResolve}
	SecretStoreMethod       = buswire.Method[wire.SecretStoreParams, wire.SecretStoreResult]{Name: MethodSecretsStore}
	UIImageMethod           = buswire.Method[wire.UIImageParams, wire.UIImage]{Name: MethodUIImage}
	UIQueryMethod           = buswire.Method[wire.UIQueryParams, wire.UIQueryResult]{Name: MethodUIQuery}
	SettingsCheckMethod     = buswire.Method[wire.SettingsCheckParams, wire.SettingsCheckResult]{Name: MethodSettingsCheck}
	ShortcutRunMethod       = buswire.Method[wire.ShortcutRunParams, wire.ShortcutResult]{Name: MethodShortcutRun}
	OffloadCancelMethod     = buswire.Method[wire.OffloadJobParams, buswire.None]{Name: MethodOffloadCancel}
	// The caller checks the raw page size and shape before decoding entries.
	MemoryEntriesMethod = buswire.Method[wire.MemoryEntriesParams, json.RawMessage]{Name: MethodMemoryEntries}

	AuthStatusMethod = buswire.Method[buswire.None, wire.AuthStatus]{Name: MethodAuthStatus}
	AuthStepMethod   = buswire.Method[wire.AuthStepParams, wire.AuthPrompt]{Name: MethodAuthStep}
	AuthLogoutMethod = buswire.Method[buswire.None, wire.AuthStatus]{Name: MethodAuthLogout}

	UIPageDisposeMethod   = buswire.Method[UIPageSessionParams, buswire.None]{Name: MethodUIPageDispose}
	UIPageSuspendMethod   = buswire.Method[UIPageSessionParams, buswire.None]{Name: MethodUIPageSuspend}
	UIPageSupportedMethod = buswire.Method[buswire.None, UIPageSupportedResult]{Name: MethodUIPageSupported}

	AssistantCredentialsMethod = buswire.Method[AssistantCredentialsParams, AssistantCredentialsResult]{Name: MethodAssistantCredentials}
	AssistantSummaryMethod     = buswire.Method[AssistantSummaryParams, AssistantSummaryResult]{Name: MethodAssistantSummary}
	AssistantGateRulesMethod   = buswire.Method[wire.AssistantGateRulesParams, wire.AssistantGateRulesResult]{Name: MethodAssistantGateRules}

	ProviderModelsMethod = buswire.Method[ProviderModelsParams, ProviderModelsResult]{Name: MethodProviderModels}
	// ModelChannelDescribeMethod calls an extension's model_channel.describe handler.
	ModelChannelDescribeMethod = buswire.Method[wire.ModelChannelDescribeParams, wire.ModelChannelSpec]{Name: MethodModelChannelDescribe}
	// ModelChannelDescribeRawMethod lets the caller enforce ModelChannelDescribeMaxBytes and strict decoding before accepting a spec.
	ModelChannelDescribeRawMethod = buswire.Method[wire.ModelChannelDescribeParams, json.RawMessage]{Name: MethodModelChannelDescribe}
	UpgradePrepareMethod          = buswire.Method[UpgradePrepareParams, UpgradeCheckResult]{Name: MethodUpgradePrepare}
	UpgradeHealthMethod           = buswire.Method[buswire.None, UpgradeCheckResult]{Name: MethodUpgradeHealth}
)

// UIPageSessionParams identifies the mounted page to suspend or dispose.
type UIPageSessionParams struct {
	Session string `json:"session"`
}

// UIPageSupportedResult lists the contributions that support component pages.
type UIPageSupportedResult struct {
	Contributions []string `json:"contributions"`
}

// AssistantCredentialsParams optionally targets the provider for a command gate.
type AssistantCredentialsParams struct {
	Contribution string `json:"contribution,omitempty"`
}

// AssistantCredentialsResult carries the gate's environment variables.
type AssistantCredentialsResult struct {
	Env map[string]string `json:"env"`
}

// AssistantSummaryParams carries the text to rewrite and the optional target.
type AssistantSummaryParams struct {
	Contribution string `json:"contribution,omitempty"`
	Summary      string `json:"summary"`
}

// AssistantSummaryResult carries the rewritten text.
type AssistantSummaryResult struct {
	Summary string `json:"summary"`
}

// ProviderModelsParams optionally targets a provider's dynamic model list.
type ProviderModelsParams struct {
	Contribution string `json:"contribution,omitempty"`
}

// ProviderModelsResult lists the models the extension provides.
type ProviderModelsResult struct {
	Models []ProviderModel `json:"models"`
}

// UpgradePrepareParams tells the running extension which versions and data directory are involved.
type UpgradePrepareParams struct {
	DataDir string `json:"data_dir"`
	From    string `json:"from"`
	To      string `json:"to"`
}

// UpgradeCheckOutcome is the three-state result of an extension upgrade check.
type UpgradeCheckOutcome uint8

const (
	UpgradeCheckUnset    UpgradeCheckOutcome = iota // ok was omitted or null
	UpgradeCheckOK                                  // ok was true
	UpgradeCheckRejected                            // ok was false
)

// Valid reports whether the outcome is one of the three declared values.
func (o UpgradeCheckOutcome) Valid() bool { return o <= UpgradeCheckRejected }

// MarshalJSON writes the value of the legacy ok field.
func (o UpgradeCheckOutcome) MarshalJSON() ([]byte, error) {
	switch o {
	case UpgradeCheckUnset:
		return []byte("null"), nil
	case UpgradeCheckOK:
		return []byte("true"), nil
	case UpgradeCheckRejected:
		return []byte("false"), nil
	}
	return nil, fmt.Errorf("invalid upgrade check outcome %d", o)
}

// UnmarshalJSON decodes a boolean or null into its corresponding outcome.
func (o *UpgradeCheckOutcome) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		*o = UpgradeCheckUnset
		return nil
	}
	var ok bool
	if err := json.Unmarshal(data, &ok); err != nil {
		return err
	}
	*o = UpgradeCheckRejected
	if ok {
		*o = UpgradeCheckOK
	}
	return nil
}

// UpgradeCheckResult is the reply to upgrade.prepare or upgrade.health.
type UpgradeCheckResult struct {
	Outcome UpgradeCheckOutcome
	Detail  string

	okWasNull bool
	detailSet bool
}

// Rejected reports whether the extension explicitly returned ok: false.
func (r UpgradeCheckResult) Rejected() bool { return r.Outcome == UpgradeCheckRejected }

// Keep the wire struct anonymous to retain the JSON decoder's existing field error text.
type upgradeCheckResultJSON = struct {
	OK     *UpgradeCheckOutcome `json:"ok,omitempty"`
	Detail *string              `json:"error,omitempty"`
}

// UnmarshalJSON reads the optional ok and error fields.
func (r *UpgradeCheckResult) UnmarshalJSON(data []byte) error {
	// An omitted ok leaves this pointer alone. An explicit null clears it.
	unset := UpgradeCheckUnset
	wire := upgradeCheckResultJSON{OK: &unset}
	if err := json.Unmarshal(data, &wire); err != nil {
		// The outcome's bool decoder can return a type error without the surrounding field name.
		if fieldErr, ok := err.(*json.UnmarshalTypeError); ok && fieldErr.Field == "" && fieldErr.Type.Kind() == reflect.Bool {
			fieldErr.Field = "ok"
		}
		return err
	}
	*r = UpgradeCheckResult{okWasNull: wire.OK == nil, detailSet: wire.Detail != nil}
	if wire.OK != nil {
		r.Outcome = *wire.OK
	}
	if wire.Detail != nil {
		r.Detail = *wire.Detail
	}
	return nil
}

// MarshalJSON preserves an explicit null ok and an explicit empty error.
func (r UpgradeCheckResult) MarshalJSON() ([]byte, error) {
	var wire upgradeCheckResultJSON
	if r.Outcome != UpgradeCheckUnset || r.okWasNull {
		wire.OK = &r.Outcome
	}
	if r.Detail != "" || r.detailSet {
		wire.Detail = &r.Detail
	}
	return json.Marshal(wire)
}
