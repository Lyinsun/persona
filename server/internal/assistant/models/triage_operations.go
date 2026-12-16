package models

import (
	"context"
	"errors"
	"slices"

	"github.com/nwverse/persona/server/internal/ai"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
)

// Sorting's operations (docs/assistant/model-config.md "Sorting's operations"). The Inbox's grouping, rechecks,
// follow-up detection, merged titles, external routing, single-item sorting and Agent session naming used to call
// Sorting (inbox.triage) itself, so their calls were counted as one purpose. Each is now a use of its own under
// Sorting (assistantwire.TriageOperations):
//
//   - its calls are counted under its own id (model_usage.purpose, the spending cap's "purpose:<id>" source, the
//     model_usage log line), so the Settings catalog lists what each one spends;
//   - with nothing saved it follows Sorting: the same model, effort and connection, Sorting's fallbacks (they are
//     looked up by the category, ModelCategoryID) and the same global spending cap and connection holds;
//   - it keeps a record of its own, so the owner can give it another model;
//   - the ones assistantwire.PurposeCanDisable names can be switched off (PurposeDisabledKey): a call then fails at
//     once as having no model (ai.IsNotConfigured), which each caller already handles without a model, and nothing
//     is sent, counted or fed to the circuit.
//
// The legacy catalog (ModelConfigIDs) still lists Sorting alone, and adds the operations' calls to its row, so the
// apps that draw it show the same totals as before.

// PurposeDisabledKey is the setting that lists the purposes the owner switched off.
const PurposeDisabledKey = "assistant.purposes_disabled"

// ErrPurposeDisabled is what a call of a switched-off purpose fails with; it is also ai.IsNotConfigured.
var ErrPurposeDisabled = errors.New("this model use is switched off in Settings › Models")

type purposeDisabledError struct{}

func (purposeDisabledError) Error() string { return ErrPurposeDisabled.Error() }

func (purposeDisabledError) Is(target error) bool {
	return target == ErrPurposeDisabled || ai.IsNotConfigured(target)
}

// IsPurposeDisabled says whether err is a call of a purpose the owner switched off.
func IsPurposeDisabled(err error) bool { return errors.Is(err, ErrPurposeDisabled) }

// triageOperation is one of Sorting's operations in the catalog: a use with its own record under Sorting.
func triageOperation(id string) ModelPurpose {
	return inheritedModelPurpose(ModelPurpose{ID: id, Group: "group_triage", Kind: "api"}, "inbox.triage")
}

// TriageOperation says whether id is one of Sorting's operations.
func TriageOperation(id string) bool { return slices.Contains(assistantwire.TriageOperations, id) }

// disabledPurposes reads the purposes the owner switched off. A setting that cannot be read leaves every purpose on:
// a switch nobody can read must not stop the Inbox.
func (c *Component) disabledPurposes(ctx context.Context) []string {
	st := c.host.Store()
	if st == nil {
		return nil
	}
	var ids []string
	if _, err := MemoSetting(ctx, st, PurposeDisabledKey, &ids); err != nil {
		c.host.Logf("models: read %s: %v", PurposeDisabledKey, err)
		return nil
	}
	return ids
}

// PurposeDisabled says whether the owner switched purpose id off; only a purpose that may be switched off can be.
func (c *Component) PurposeDisabled(ctx context.Context, id string) bool {
	return assistantwire.PurposeCanDisable(id) && slices.Contains(c.disabledPurposes(ctx), id)
}

// setPurposeDisabled switches purpose id off or back on. The caller holds models.Mu, as for the record it writes with it.
func (c *Component) setPurposeDisabled(ctx context.Context, id string, disabled bool) error {
	if disabled && !assistantwire.PurposeCanDisable(id) {
		return i18n.Err("assistant-models.err_cannot_disable")
	}
	st := c.host.Store()
	if st == nil {
		return i18n.Err("assistant-models.err_no_database")
	}
	var ids []string
	if _, err := st.Setting(ctx, PurposeDisabledKey, &ids); err != nil {
		return err
	}
	next := slices.DeleteFunc(slices.Clone(ids), func(v string) bool { return v == id })
	if disabled {
		next = append(next, id)
	}
	slices.Sort(next)
	if slices.Equal(next, ids) {
		return nil
	}
	err := st.PutSetting(ctx, PurposeDisabledKey, next)
	evictMemoSetting(ctx, PurposeDisabledKey)
	return err
}
