package assistant

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistant/settings"
	"github.com/nwverse/persona/server/internal/i18n"
)

// modelGroupOwnSettings exposes the existing model configuration through the same approval gate as other own settings.
// Provider IDs, effective bindings and revisions come from modelPurpose; no credential field is part of either view.
func (s *Service) modelGroupOwnSettings() []ownSetting {
	actions := []string{"get", "set", "test"}
	out := make([]ownSetting, 0, len(models.BackgroundModelGroupIDs))
	for _, id := range append(slices.Clone(models.BackgroundModelGroupIDs), models.PurposeLarkAgent, models.PurposeLarkxGuest) {
		id := id
		larkStyle := id == models.PurposeLarkAgent || id == models.PurposeLarkxGuest
		canFollow := id != "kb"
		about, value := modelGroupCatalogProse(id, larkStyle, canFollow)
		out = append(out, ownSetting{
			Setting: Setting{Key: models.ModelKey(id), Title: models.PurposeName(i18n.En, id), Actions: actions, About: about, Value: value},
			get:     func(ctx context.Context) (string, error) { return s.models().ModelGroupSetting(ctx, id) },
			set: func(ctx context.Context, v json.RawMessage) (*ownChange, error) {
				if larkStyle {
					return s.setModelGroupObject(ctx, id, v, false)
				}
				trimmed := bytes.TrimSpace(v)
				if len(trimmed) > 0 && trimmed[0] == '"' {
					return s.setModelGroupProvider(ctx, id, v)
				}
				if bytes.Equal(trimmed, []byte("null")) {
					if !canFollow {
						return s.setModelGroupProvider(ctx, id, v)
					}
					clear := json.RawMessage("null")
					return s.setModelGroupPatch(ctx, id, models.ModelPatch{Provider: clear, Model: clear, Effort: clear, Orchestrator: clear}, false, false)
				}
				return s.setModelGroupObject(ctx, id, v, true)
			},
			change: func(ctx context.Context, action string, v json.RawMessage) (*ownChange, error) {
				return s.testModelGroupProvider(ctx, id, action, v)
			},
			cardTitle: func(l i18n.Lang) string { return models.PurposeName(l, id) },
		})
	}
	return out
}

func modelGroupCatalogProse(id string, larkStyle, canFollow bool) (about, value string) {
	value = "provider ID string from get's purpose.provider_ids (set and test)"
	if larkStyle {
		label := models.PurposeName(i18n.En, id)
		about = "model and thinking effort for " + label + " conversations; get returns the effective binding, override, revision and valid provider IDs; set waits for phone approval and writes the same record as Settings › Model configuration › " + label + "; empty provider/model/effort inherit the conversation defaults; test makes one bounded connection request and saves nothing"
		value = `{"provider": provider ID from purpose.provider_ids, "model": model id or null, "effort": effort or null}; only fields to change, or null to clear the whole override and inherit; a provider ID string is also accepted and clears that provider's old model/effort/permission mode`
		return about, value
	}
	about = "provider, model and thinking effort for this background model group; get returns the effective provider, model, effort and revision plus valid provider IDs and advertised models/efforts; set waits for phone approval, a provider change clears the old provider's model, effort and permission mode, and an object tunes model/effort on the current provider; test makes one bounded connection request and saves no model-group setting"
	value += ", or " + `{"provider"?: provider ID from purpose.provider_ids, "model"?: model id from the provider's models list, "effort"?: effort supported by that model}` + "; only fields to change; a provider ID string clears that provider's old model/effort/permission mode"
	if canFollow {
		value += "; set also accepts null to clear this group's override and follow its default"
	}
	return about, value
}

// testModelGroupProvider is the read-only test action. It uses the existing launcher check and returns an ordinary
// result even when the remote check fails: the structured check, not a tool transport error, is what failed.
func (s *Service) testModelGroupProvider(ctx context.Context, id, action string, v json.RawMessage) (*ownChange, error) {
	if action != "test" {
		return nil, fmt.Errorf("%s does not take %q", models.ModelKey(id), action)
	}
	providerID, err := models.ModelGroupProviderValue(v)
	if err != nil {
		return nil, err
	}
	providers := s.models().ModelProviders(ctx)
	p, err := s.models().ModelPurpose(ctx, id, providers)
	if err != nil {
		return nil, err
	}
	provider, err := models.ModelGroupProviderChoice(p, providers, providerID)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, models.LauncherCheckTimeout)
	defer cancel()
	machine, check, err := s.models().CheckModelProvider(ctx, provider, "", "model_run")
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(map[string]any{"key": models.ModelKey(id), "provider": providerID, "machine": machine, "check": check, "api_warning": s.models().BindingAPIWarning(ctx, p.Kind, ModelBinding{Provider: providerID, Model: provider.Model})})
	if err != nil {
		return nil, err
	}
	return &ownChange{summary: string(raw)}, nil
}

// getTerminalCooldown returns the resolved terminal-model cooldown document for persona_settings.
func (s *Service) getTerminalCooldown(ctx context.Context) (string, error) {
	return s.models().TerminalCooldownDocument(ctx)
}

// setTerminalCooldown validates and persists the cooldown document through the models component, sharing the HTTP
// route's parser and limits; the standard owner approval gate wraps the returned proposal.
func (s *Service) setTerminalCooldown(ctx context.Context, raw json.RawMessage) (*ownChange, error) {
	change, err := s.models().PrepareTerminalCooldown(ctx, raw)
	if err != nil {
		return nil, err
	}
	if change == nil || change.Unchanged() {
		return &ownChange{summary: "assistant.model_terminal_cooldown is unchanged"}, nil
	}
	return &ownChange{cardText: change.CardText,
		preview: &settingChangePreview{before: change.Before(), after: change.After()}, apply: change.Apply}, nil
}

// setModelGroupObject accepts the sparse {"provider"?, "model"?, "effort"?} object (and the parser's provider
// string/null shapes) for the Lark /agent, private-chat guest and background model groups. strictList enforces the
// background groups' advertised model/effort lists. Writes need the owner's approval.
func (s *Service) setModelGroupObject(ctx context.Context, id string, v json.RawMessage, strictList bool) (*ownChange, error) {
	patch, err := models.ParseModelGroupValue(v, models.PurposeName(i18n.En, id))
	if err != nil {
		return nil, err
	}
	return s.setModelGroupPatch(ctx, id, patch, false, strictList)
}

func (s *Service) setModelGroupProvider(ctx context.Context, id string, v json.RawMessage) (*ownChange, error) {
	providerID, err := models.ModelGroupProviderValue(v)
	if err != nil {
		return nil, err
	}
	raw, _ := json.Marshal(providerID)
	return s.setModelGroupPatch(ctx, id, models.ModelPatch{Provider: raw}, true, false)
}

// setModelGroupPatch builds the approval proposal for one validated sparse edit. The models component owns
// validation and persistence; this binding owns the assistant tool's card, decision class and exact restore.
func (s *Service) setModelGroupPatch(ctx context.Context, id string, patch models.ModelPatch, providerRequired, strictList bool) (*ownChange, error) {
	prep, err := s.models().PrepareModelGroupPatch(ctx, id, patch, providerRequired, strictList)
	if err != nil {
		return nil, err
	}
	if prep.Unchanged() {
		if providerRequired {
			text := fmt.Sprintf("%s already has provider %s; nothing to change.", models.ModelKey(id), mustProvider(patch))
			if warning := s.models().BindingAPIWarning(ctx, prep.Purpose().Kind, prep.Purpose().Effective); warning != "" {
				text += "\n\n" + warning
			}
			return &ownChange{summary: text}, nil
		}
		return &ownChange{summary: fmt.Sprintf("%s is unchanged; nothing to do.", models.ModelKey(id))}, nil
	}
	l := s.lang(ctx)
	approved := prep.Card(l)
	revision := prep.Revision()
	what := "binding"
	if providerRequired {
		what = "provider"
	}
	applyFn := func(ctx context.Context) (string, error) {
		return s.models().ApplyModelGroupPatch(ctx, id, patch, providerRequired, strictList, revision, l, approved, what)
	}
	ch := &ownChange{
		applyChecksProposal: true,
		revision:            &revision,
		cardText:            func(lang i18n.Lang) string { return prep.Card(lang) },
		apply:               applyFn,
	}
	if providerRequired || strictList {
		s.decorateModelGroupGuard(ctx, id, patch, prep, ch, providerRequired)
	}
	return ch, nil
}

func mustProvider(patch models.ModelPatch) string {
	var p string
	_ = json.Unmarshal(patch.Provider, &p)
	return p
}

// modelGroupProviderPreparation is the root-facing view of a provider-only preparation for the existing root tests
// and the card helper. The engine itself lives in the models component.
type modelGroupProviderPreparation struct {
	purpose models.ModelPurpose
	prep    models.ModelGroupPreparation
}

func (p modelGroupProviderPreparation) card(l i18n.Lang) string { return p.prep.Card(l) }

// prepareModelGroupProviderLocked keeps the historical root entry point for the provider-string path. The models
// component takes its own lock; the Locked suffix is retained for callers and tests that used to hold it.
func (s *Service) prepareModelGroupProviderLocked(ctx context.Context, id, providerID string) (modelGroupProviderPreparation, error) {
	raw, _ := json.Marshal(providerID)
	prep, err := s.models().PrepareModelGroupPatch(ctx, id, models.ModelPatch{Provider: raw}, true, false)
	if err != nil {
		return modelGroupProviderPreparation{}, err
	}
	return modelGroupProviderPreparation{purpose: prep.Purpose(), prep: prep}, nil
}

func (s *Service) applyModelGroupProvider(ctx context.Context, id, providerID string, revision int64, l i18n.Lang, approved string) (string, error) {
	raw, _ := json.Marshal(providerID)
	return s.models().ApplyModelGroupPatch(ctx, id, models.ModelPatch{Provider: raw}, true, false, revision, l, approved, "provider")
}

// decorateModelGroupGuard adds the spend/API-warning decision class and, when reversible, the exact restore
// arguments. Provider-string edits restore the prior provider ID; object edits restore the full prior override so a
// model/effort-only change is undone precisely.
func (s *Service) decorateModelGroupGuard(ctx context.Context, id string, patch models.ModelPatch, prep models.ModelGroupPreparation, ch *ownChange, providerRequired bool) {
	providerID := cmp.Or(prep.Binding().Provider, prep.After().Provider)
	warn := prep.APIWarning()
	if warn == "" {
		warn = s.models().BindingAPIWarning(ctx, "api", prep.After())
	}
	kind := prep.SelectedKind()
	if kind != "api" && s.models().IsAPIProvider(ctx, providerID) {
		kind = "api"
	}
	verdict := settings.EvaluateModelGroupGuard(kind, warn, prep.After())
	ch.decisionClass = verdict.DecisionClass()
	if !verdict.ReversibleOK() {
		return
	}
	before := prep.Purpose().Override
	var restoreArgs json.RawMessage
	var beforeAudit any
	if providerRequired {
		restoreProvider := before.Provider
		if restoreProvider == "" {
			restoreProvider = prep.Before().Provider
		}
		if restoreProvider != "" {
			restoreArgs = reversibleSettingJSON(map[string]any{"action": "set", "key": models.ModelKey(id), "value": restoreProvider})
		}
		beforeAudit = map[string]any{"revision": prep.Revision(), "provider": restoreProvider, "override": before, "effective": prep.Before(), "inherited": prep.InheritedBefore()}
	} else {
		orNull := func(v string) any {
			if v == "" {
				return nil
			}
			return v
		}
		restoreValue := map[string]any{"provider": orNull(before.Provider), "model": orNull(before.Model), "effort": orNull(before.Effort)}
		restoreArgs = reversibleSettingJSON(map[string]any{"action": "set", "key": models.ModelKey(id), "value": restoreValue})
		beforeAudit = map[string]any{"revision": prep.Revision(), "override": before, "effective": prep.Before(), "inherited": prep.InheritedBefore()}
	}
	ch.reversible = &reversibleSetting{
		before:      reversibleSettingJSON(beforeAudit),
		after:       reversibleSettingJSON(map[string]any{"revision": prep.Revision(), "override": prep.Binding(), "effective": prep.After()}),
		customSave:  ch.apply,
		restoreArgs: restoreArgs,
	}
}
