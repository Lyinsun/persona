package assistant

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"

	approvalops "github.com/nwverse/persona/server/internal/approval"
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
		about := "provider for this background model group; get returns the effective provider, model, effort and revision plus valid provider IDs; set waits for phone approval and a provider change clears the old provider's model, effort and permission mode; test makes one bounded connection request and saves no model-group setting"
		value := "provider ID string from get's purpose.provider_ids (set and test)"
		if larkStyle {
			label := models.PurposeName(i18n.En, id)
			about = "model and thinking effort for " + label + " conversations; get returns the effective binding, override, revision and valid provider IDs; set waits for phone approval and writes the same record as Settings › Model configuration › " + label + "; empty provider/model/effort inherit the conversation defaults; test makes one bounded connection request and saves nothing"
			value = `{"provider": provider ID from purpose.provider_ids, "model": model id or null, "effort": effort or null}; only fields to change, or null to clear the whole override and inherit; a provider ID string is also accepted and clears that provider's old model/effort/permission mode`
		} else if canFollow {
			value += "; set also accepts null to clear this group's override and follow its default"
		}
		out = append(out, ownSetting{
			Setting: Setting{
				Key:     models.ModelKey(id),
				Title:   models.PurposeName(i18n.En, id),
				Actions: actions,
				About:   about,
				Value:   value,
			},
			get: func(ctx context.Context) (string, error) { return s.models().ModelGroupSetting(ctx, id) },
			set: func(ctx context.Context, v json.RawMessage) (*ownChange, error) {
				if larkStyle {
					return s.setLarkStyleModel(ctx, id, v)
				}
				if canFollow && bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
					clear := json.RawMessage("null")
					return s.setModelGroupPatch(ctx, id, models.ModelPatch{Provider: clear, Model: clear, Effort: clear, Orchestrator: clear})
				}
				return s.setModelGroupProvider(ctx, id, v)
			},
			change: func(ctx context.Context, action string, v json.RawMessage) (*ownChange, error) {
				return s.testModelGroupProvider(ctx, id, action, v)
			},
			cardTitle: func(l i18n.Lang) string { return models.PurposeName(l, id) },
		})
	}
	return out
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

// modelGroupProviderPreparation is one validated provider edit at one model-record revision.
type modelGroupProviderPreparation struct {
	purpose         models.ModelPurpose
	selectedKind    string
	binding         ModelBinding
	before, after   ModelBinding
	inheritedBefore bool
	inheritedAfter  bool
	unchanged       bool
	apiWarning      string
}

func (p modelGroupProviderPreparation) card(l i18n.Lang) string {
	return models.ModelGroupCardText(l, p.purpose.ID, p.before, p.after, p.inheritedBefore, p.inheritedAfter, p.apiWarning)
}

// prepareModelGroupProviderLocked follows the HTTP model-config update's compatibility, inheritance, triage and
// validation path. The caller holds models.mu so the validated revision and the eventual write cannot drift apart.
func (s *Service) prepareModelGroupProviderLocked(ctx context.Context, id, providerID string) (modelGroupProviderPreparation, error) {
	raw, _ := json.Marshal(providerID)
	return s.prepareModelGroupPatchLocked(ctx, id, models.ModelPatch{Provider: raw}, true)
}

// prepareModelGroupPatchLocked validates a sparse patch exactly as the HTTP purpose editor does. providerRequired
// keeps the original persona_settings model-group contract: a set names a compatible provider. Lark's richer object
// form may change only model or effort, or clear the whole override.
func (s *Service) prepareModelGroupPatchLocked(ctx context.Context, id string, in models.ModelPatch, providerRequired bool) (modelGroupProviderPreparation, error) {
	var out modelGroupProviderPreparation
	if s.store() == nil {
		return out, i18n.Err("assistant-models.err_no_database")
	}
	providers := s.models().ModelProviders(ctx)
	p, err := s.models().ModelPurpose(ctx, id, providers)
	if err != nil {
		return out, err
	}
	providerID := p.Override.Provider
	if in.Provider != nil && string(in.Provider) != "null" {
		if err := json.Unmarshal(in.Provider, &providerID); err != nil {
			return out, i18n.Err("assistant-models.err_provider_type")
		}
	}
	var selected models.ModelProvider
	if providerRequired {
		selected, err = models.ModelGroupProviderChoice(p, providers, providerID)
		if err != nil {
			return out, err
		}
	}
	out.purpose, out.selectedKind, out.before, out.inheritedBefore = p, selected.Kind, p.Effective, !overriddenBinding(p.Override)
	b, err := models.PatchModel(p.Override, in)
	if err != nil {
		return out, err
	}
	effective, err := s.models().ResolveModelEdit(ctx, p, b)
	if err != nil {
		return out, err
	}
	if b != (ModelBinding{}) {
		if err := s.models().ValidateModel(ctx, p, effective, providers); err != nil {
			return out, err
		}
	}
	out.binding, out.after = b, effective
	out.inheritedAfter = !overriddenBinding(b)
	out.apiWarning = s.models().BindingAPIWarning(ctx, p.Kind, effective)
	if p.Kind == "api" {
		if cfg, err := s.models().ApiConfig(ctx, effective); err == nil {
			out.after.Model, out.after.Effort = cfg.Model, cfg.ReasoningEffort
		}
	}
	if out.after.Model == "" && selected.Model != "" {
		out.after.Model = selected.Model
	}
	out.unchanged = b == p.Override
	return out, nil
}

func overriddenBinding(b ModelBinding) bool {
	return b.Provider != "" || b.Model != "" || b.Effort != "" || b.PermissionMode != "" || !b.Orchestrator.Empty()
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

// setLarkStyleModel accepts the same fields as the Web purpose editor for the Lark /agent and private-chat guest
// research purposes. Unlike the older provider-only model groups, it can set just model/effort and can clear the
// whole override with null; writes still need the owner's approval. The value parser lives in the models component
// to keep the assistant root package from growing.
func (s *Service) setLarkStyleModel(ctx context.Context, id string, v json.RawMessage) (*ownChange, error) {
	patch, err := models.ParseLarkStyleModelValue(v, models.PurposeName(i18n.En, id))
	if err != nil {
		return nil, err
	}
	return s.setModelGroupPatch(ctx, id, patch)
}

func (s *Service) setModelGroupPatch(ctx context.Context, id string, patch models.ModelPatch) (*ownChange, error) {
	s.models().LockModels()
	prep, err := s.prepareModelGroupPatchLocked(ctx, id, patch, false)
	s.models().UnlockModels()
	if err != nil {
		return nil, err
	}
	if prep.unchanged {
		return &ownChange{summary: fmt.Sprintf("%s is unchanged; nothing to do.", models.ModelKey(id))}, nil
	}
	l := s.lang(ctx)
	approved := prep.card(l)
	revision := prep.purpose.Revision
	return &ownChange{
		applyChecksProposal: true,
		revision:            &revision,
		cardText:            func(lang i18n.Lang) string { return prep.card(lang) },
		apply: func(ctx context.Context) (string, error) {
			return s.applyModelGroupPatch(ctx, id, patch, false, revision, l, approved, "binding")
		},
	}, nil
}

func (s *Service) setModelGroupProvider(ctx context.Context, id string, v json.RawMessage) (*ownChange, error) {
	providerID, err := models.ModelGroupProviderValue(v)
	if err != nil {
		return nil, err
	}
	s.models().LockModels()
	prep, err := s.prepareModelGroupProviderLocked(ctx, id, providerID)
	s.models().UnlockModels()
	if err != nil {
		return nil, err
	}
	if prep.unchanged {
		text := fmt.Sprintf("%s already has provider %s; nothing to change.", models.ModelKey(id), providerID)
		if warning := s.models().BindingAPIWarning(ctx, prep.purpose.Kind, prep.purpose.Effective); warning != "" {
			text += "\n\n" + warning
		}
		return &ownChange{summary: text}, nil
	}
	l := s.lang(ctx)
	approved := prep.card(l)
	revision := prep.purpose.Revision
	applyFn := func(ctx context.Context) (string, error) {
		return s.applyModelGroupProvider(ctx, id, providerID, revision, l, approved)
	}
	warn := prep.apiWarning
	if warn == "" {
		warn = s.models().BindingAPIWarning(ctx, "api", prep.after)
	}
	kind := prep.selectedKind
	if kind != "api" && s.models().IsAPIProvider(ctx, providerID) {
		kind = "api"
	}
	verdict := settings.EvaluateModelGroupGuard(kind, warn, prep.after)
	ch := &ownChange{
		applyChecksProposal: true,
		revision:            &revision,
		decisionClass:       verdict.DecisionClass(),
		cardText:            func(lang i18n.Lang) string { return prep.card(lang) },
		apply:               applyFn,
	}
	if verdict.ReversibleOK() {
		restoreProvider := prep.purpose.Override.Provider
		if restoreProvider == "" {
			restoreProvider = prep.before.Provider
		}
		var restoreArgs json.RawMessage
		if restoreProvider != "" {
			restoreArgs = reversibleSettingJSON(map[string]any{"action": "set", "key": models.ModelKey(id), "value": restoreProvider})
		}
		ch.reversible = &reversibleSetting{
			before:      reversibleSettingJSON(map[string]any{"revision": revision, "provider": restoreProvider, "override": prep.purpose.Override, "effective": prep.before, "inherited": prep.inheritedBefore}),
			after:       reversibleSettingJSON(map[string]any{"revision": revision, "provider": providerID, "override": prep.binding, "effective": prep.after}),
			customSave:  applyFn,
			restoreArgs: restoreArgs,
		}
	}
	return ch, nil
}

// applyModelGroupProvider revalidates the exact approved card under the model-configuration lock. A record revision
// or approved effective-binding change invalidates the approval instead of rebasing it onto something else.
func (s *Service) applyModelGroupProvider(ctx context.Context, id, providerID string, revision int64, l i18n.Lang, approved string) (string, error) {
	raw, _ := json.Marshal(providerID)
	return s.applyModelGroupPatch(ctx, id, models.ModelPatch{Provider: raw}, true, revision, l, approved, "provider")
}

func (s *Service) applyModelGroupPatch(ctx context.Context, id string, in models.ModelPatch, providerRequired bool, revision int64, l i18n.Lang, approved, what string) (string, error) {
	ctx = withoutRequestDeviceMemo(ctx)
	s.models().LockModels()
	fresh, err := s.prepareModelGroupPatchLocked(ctx, id, in, providerRequired)
	if err != nil {
		s.models().UnlockModels()
		return "", fmt.Errorf("%w: revalidate the approved model-group %s: %v", approvalops.ErrNotApplied, what, err)
	}
	if fresh.unchanged || fresh.purpose.Revision != revision || fresh.card(l) != approved {
		s.models().UnlockModels()
		return "", fmt.Errorf("the model group or its providers changed after the card was shown, so nothing was saved: %w", approvalops.ErrStale)
	}
	err = s.models().WriteModelRecord(ctx, id, fresh.purpose.Revision, fresh.binding, nil, false)
	s.models().UnlockModels()
	if err != nil {
		return "", err
	}
	text, err := s.models().ModelGroupSetting(ctx, id)
	if err != nil {
		return fmt.Sprintf("Saved %s, but reading back the saved view failed: %v", models.ModelKey(id), err), nil
	}
	return text, nil
}
