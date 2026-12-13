package models

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/nwverse/persona/server/internal/ai"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/compat"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

func (c *Component) ModelBaseline(ctx context.Context, p ModelPurpose) (assistantwire.ModelBinding, string, error) {
	return c.modelBaselineWith(ctx, p, (*Component).ResolveModel)
}

// PermissionParent is the use whose permission mode p follows when p sets none: its parent, except Lark /agent. Since
// #25834 Lark /agent's provider, model and effort follow the Conversation defaults, while its permission mode still
// follows Agents (agent.new), as before: moving the model did not change what it may do without asking.
func PermissionParent(p ModelPurpose) string {
	if p.ID == PurposeLarkAgent {
		return "agent.new"
	}
	return p.Parent
}

// permissionBaseline is the binding p's permission mode is inherited from: base, its model baseline, unless
// PermissionParent names another parent, then p's baseline under that one. A use on an external provider still reads
// as the binding it resolved to: only its permission mode is taken.
func (c *Component) permissionBaseline(ctx context.Context, p ModelPurpose, base assistantwire.ModelBinding) (assistantwire.ModelBinding, error) {
	parent := PermissionParent(p)
	if parent == p.Parent {
		return base, nil
	}
	p.Parent = parent
	b, _, err := c.ModelBaseline(ctx, p)
	if err != nil && !ExternalProvider(b.Provider) {
		return b, err
	}
	return b, nil
}

func (s *Component) modelBaselineWith(ctx context.Context, p ModelPurpose, resolveDep func(*Component, context.Context, string) (assistantwire.ModelBinding, error)) (assistantwire.ModelBinding, string, error) {
	l := s.RequestCtxLang(ctx)
	if p.Parent != "" {
		if IsTaskPurpose(p.ID) && p.Parent == "assistant" {
			b, err := s.host.TaskModelBaseline(ctx, p.MachineID)
			return b, p.Parent, err
		}
		b, err := resolveDep(s, ctx, p.Parent)
		if err == nil && p.LaunchForm() == "headless" && s.desktopAppProvider(ctx, b.Provider) {
			// The Inbox AI twin and Lark /agent run headless, which Agents' desktop app cannot (models_desktop.go).
			return assistantwire.ModelBinding{Provider: LauncherProvider("claude"), ConfigDir: b.ConfigDir}, Mc(l, "source_desktop_fallback"), nil
		}
		return b, p.Parent, err
	}
	if p.ID == "agent.delegate" { // "Sorting"'s connection, with a stronger model on it (delegateModel)
		b, err := resolveDep(s, ctx, "inbox.triage")
		if err == nil {
			b = s.delegateBaseline(ctx, b)
		}
		return b, "inbox.triage", err // inheritedLabel names the connection and the model
	}
	if p.ID == "translate" {
		b, err := resolveDep(s, ctx, "inbox.triage")
		if err != nil {
			return b, "inbox.triage", err
		}
		return s.translateBaseline(ctx, b), "inbox.triage", nil
	}
	if p.ID == PurposeReviewPlan {
		return assistantwire.ModelBinding{}, "", nil
	}
	if p.Kind == "api" {
		provider := "legacy.ai"
		if p.ID == "inbox.triage" {
			provider = "legacy.triage"
		}
		if p.ID == "kb" {
			provider = "legacy.kb"
		}
		c := s.legacyModelConfig(ctx, provider)
		if c.BaseURL == "" {
			// No hub.json connection for this use: fall back to a provider the assistant can call itself, instead of
			// failing while a keyed Claude connection sits unused (#388). Not stored, so a later explicit choice still
			// wins.
			if name := s.FallbackAPIProvider(ctx); name != "" {
				return assistantwire.ModelBinding{Provider: "launcher." + name, Effort: c.ReasoningEffort}, Mc(l, modelAutoSource), nil
			}
		}
		return assistantwire.ModelBinding{Provider: provider, Model: c.Model, Effort: c.ReasoningEffort}, Mc(l, "source_hub_config"), nil
	}
	if p.ID == "assistant" { // the assistant's own launcher (its settings, else hub.json's)
		return assistantwire.ModelBinding{Provider: "launcher." + s.host.Settings(ctx).launcher}, Mc(l, "source_assistant_default"), nil
	}
	if p.ID == PurposeReviewCode {
		if r := s.host.Hello(ctx).Agents.Review; r.On() {
			return assistantwire.ModelBinding{
				Provider: LauncherProvider(strings.TrimSpace(r.Launcher)),
				Model:    strings.TrimSpace(r.Model),
				Effort:   strings.TrimSpace(r.Effort),
			}, Mc(l, "source_hub_config"), nil
		}
		return assistantwire.ModelBinding{}, "", nil
	}
	if p.Kind == "launcher" {
		return assistantwire.ModelBinding{Provider: "launcher.claude"}, Mc(l, "source_default"), nil
	}
	return assistantwire.ModelBinding{Provider: p.ID}, Mc(l, "source_extension_default"), nil
}

const translationHaikuModel = "claude-haiku-5-5"

// delegateModel is what "Answering agents' questions" runs on unless the user picks another (2026-11-05, the user's call): it decides for the
// user whether an agent's question is theirs, a cheap triage model is not up to that.
const delegateModel = "claude-opus-5-5"

// translateBaseline applies translationHaikuModel / haiku override and off effort when b points to a Messages Claude model.
func (s *Component) translateBaseline(ctx context.Context, b assistantwire.ModelBinding) assistantwire.ModelBinding {
	c, err := s.ApiConfig(ctx, b)
	if err == nil && MessagesAPI(c.API) && strings.HasPrefix(c.Model, "claude-") {
		b.Model = translationHaikuModel
		if name, ok := strings.CutPrefix(b.Provider, "launcher."); ok {
			for _, launcher := range s.StoredLaunchers(ctx) {
				if launcher.Name == name && launcher.HaikuModel != "" {
					b.Model = launcher.HaikuModel
					break
				}
			}
		}
		b.Effort = "off"
	}
	return b
}

// delegateBaseline is "Sorting"'s binding b with delegateModel on it when its connection serves Claude models (its
// model is one); b as it is otherwise: a connection to another vendor's models, or one that cannot be called, keeps
// its own model.
func (s *Component) delegateBaseline(ctx context.Context, b assistantwire.ModelBinding) assistantwire.ModelBinding {
	if b.Provider == "" {
		return b
	}
	c, err := s.ApiConfig(ctx, b)
	if err != nil || (c.API != "" && c.API != "messages") || !strings.HasPrefix(c.Model, "claude-") {
		return b
	}
	b.Model, b.Effort = delegateModel, ""
	return b
}

// modelAutoSource is (the catalog name of) what modelBaseline calls the default of an API use that runs on
// fallbackAPIProvider's pick; "Inherited from" names the pick (inheritedLabel).
const modelAutoSource = "source_auto"

// inheritedLabel is what "Inherited from" says for p, whose default is base (from: what modelBaseline calls it). Nothing when
// p picks its own connection: none of it is inherited. Where the default is not a fixed place it names what it
// actually runs on: "Answering agents' questions"'s connection and the model on it (Opus only when that connection serves Claude models,
// delegateBaseline), the connection an unconfigured API use falls back to.
func inheritedLabel(l i18n.Lang, p ModelPurpose, base assistantwire.ModelBinding, from string, providers []ModelProvider) string {
	if p.Override.Provider != "" {
		return ""
	}
	name, model := base.Provider, base.Model
	for _, v := range providers {
		if v.ID == base.Provider {
			name, model = cmp.Or(v.Name, v.ID), cmp.Or(model, v.Model)
			break
		}
	}
	switch {
	case (p.ID == "agent.delegate" || p.ID == PurposeTranslate) && (p.Override.Model != "" || model == ""):
		return Mc(l, "source_delegate_connection", i18n.Args{"provider": name}) // the model is the user's pick, or the connection's own
	case p.ID == "agent.delegate" || p.ID == PurposeTranslate:
		return Mc(l, "source_delegate_default", i18n.Args{"provider": name, "model": model})
	case p.Parent != "" && from != p.Parent: // a use that cannot follow its category's provider (models_desktop.go)
		return from
	case OwnModelRecord(p.ID), isExtensionPurpose(p.ID):
		return PurposeName(l, p.Parent)
	case from == Mc(l, modelAutoSource):
		return Mc(l, "source_auto_named", i18n.Args{"provider": name})
	}
	return from
}

// ModelNoAPIStatus explains an API use with nothing to call without assuming which launchers are installed.
const ModelNoAPIStatus = "status_no_api"

// modelRunAgentSupported reports whether a launcher running agent can answer API-kind background purposes via
// model.run with strict zero-tool, zero-MCP, zero-hook, and no-session-persistence isolation (#12027).
func modelRunAgentSupported(agent string) bool {
	return agent == "" || agent == "claude" || agent == "codex" || agent == "agy"
}

// modelRunSourceSupported reports whether a launcher with the given source, agent, and built-in companion provenance
// can answer API-kind background purposes via model.run. Shell/PATH/built-in/Persona CLIs are permitted for supported
// agents; among runtime-backed launchers, only the verified built-in Antigravity companion is permitted.
func modelRunSourceSupported(source, agent string, builtinCompanion bool) bool {
	if !modelRunAgentSupported(agent) {
		return false
	}
	if RuntimeSource(source) {
		return builtinCompanion && compat.Source(source) == "agy" && agent == "agy"
	}
	return true
}

// modelRunViewSupported reports whether launcher name is known to the manager and backed by a CLI or verified built-in
// Antigravity companion that model.run can execute (on machine when one is set, or on any machine otherwise).
func (c *Component) modelRunViewSupported(ctx context.Context, name, machine string) bool {
	// Catalog reconciliation resolves model bindings and can reach this check again.
	views := c.LauncherViewsFrom(ctx, c.ZshrcLaunchers(ctx, false), c.StoredLaunchers(ctx))
	for _, v := range views {
		if v.Name != name {
			continue
		}
		if v.Source == "persona" {
			return modelRunAgentSupported(viewAgent(v))
		}
		if v.ModelRunMachines != nil {
			if machine == "" {
				return len(v.ModelRunMachines) > 0
			}
			return slices.Contains(v.ModelRunMachines, machine)
		}
		return modelRunSourceSupported(v.Source, viewAgent(v), v.builtinCompanion)
	}
	return false
}

// NoAPIStatus is the catalog key for an unconfigured API use, on the settings row and on a done judge's task alike.
func (c *Component) NoAPIStatus(ctx context.Context) string {
	return ModelNoAPIStatus
}

// ModelUnverified is the status of a use nothing is known to be wrong with. Not translated: the apps compare it to
// this text (iOS ModelConfigurationView, Android HttpVoiceExtensions) to leave it out.
const ModelUnverified = "未验证"

// MessagesAPI includes the legacy empty value for the Messages protocol.
func MessagesAPI(api string) bool { return api == "" || api == "messages" }

// fallbackAPIProvider names the managed connection an unconfigured API use runs on: the first direct API provider,
// else the first keyed launcher speaking Messages. Other launcher protocols cannot serve these uses. Hidden ones and
// ones without an address, a default model or a key are skipped. "" when there is none.
func FallbackAPIProviderFrom(stored []StoredLauncher, hidden []string) string {
	usable := func(l StoredLauncher) bool {
		return !proto.IsExternalLauncher(l.Name) && !slices.Contains(hidden, l.Name) && l.BaseURL != "" && l.Model != "" && l.KeySealed != ""
	}
	for _, l := range stored {
		if l.Kind == "api" && usable(l) {
			return l.Name
		}
	}
	for _, l := range stored {
		if l.Kind != "api" && MessagesAPI(l.API) && usable(l) {
			return l.Name
		}
	}
	return ""
}

func (c *Component) FallbackAPIProvider(ctx context.Context) string {
	return FallbackAPIProviderFrom(c.StoredLaunchers(ctx), c.HiddenLaunchers(ctx))
}

// MergeModel puts over's choices on base: another provider starts from nothing (its model, effort and permission mode are its own).
func MergeModel(base, over assistantwire.ModelBinding) assistantwire.ModelBinding {
	if over.Provider != "" && over.Provider != base.Provider {
		base = assistantwire.ModelBinding{Provider: over.Provider, ConfigDir: base.ConfigDir}
	}
	if over.Model != "" {
		base.Model = over.Model
		if !proto.IsOrchestratorModelID(over.Model) {
			base.Orchestrator = proto.OrchestratorConfig{}
		}
	}
	if over.Effort != "" {
		base.Effort = over.Effort
	} else if proto.IsOrchestratorModelID(base.Model) {
		base.Effort = ""
	}
	if !over.Orchestrator.Empty() {
		if over.Orchestrator.Planner != "" {
			base.Orchestrator.Planner = over.Orchestrator.Planner
		}
		if over.Orchestrator.Executor != "" {
			base.Orchestrator.Executor = over.Orchestrator.Executor
		}
	} else if base.Model != "" && !proto.IsOrchestratorModelID(base.Model) {
		base.Orchestrator = proto.OrchestratorConfig{}
	}
	if over.PermissionMode != "" {
		base.PermissionMode = over.PermissionMode
	}
	if over.ConfigDir != "" {
		base.ConfigDir = over.ConfigDir
	}
	base.Orchestrator = base.Orchestrator.Value()
	return base
}

// EffectiveModel applies purpose defaults after merging, so choosing another provider cannot clear triage's default.
func EffectiveModel(p ModelPurpose, base, over assistantwire.ModelBinding) assistantwire.ModelBinding {
	b := MergeModel(base, over)
	if p.ID == "inbox.triage" && b.Effort == "" {
		b.Effort = "off"
	}
	return b
}

// ResolveModel reads category defaults, except the opt-in overrides of Agents (agentsOverride), a task's own and
// independent plugin models.
func (c *Component) ResolveModel(ctx context.Context, id string) (assistantwire.ModelBinding, error) {
	return c.ResolveModelRecord(ctx, id, nil)
}

// ResolveModelRecord is resolveModel on id's record r when the caller has read it already (nil: it reads it).
func (c *Component) ResolveModelRecord(ctx context.Context, id string, r *ModelRecord) (assistantwire.ModelBinding, error) {
	p, err := c.ModelPurposeDef(ctx, id)
	if err != nil {
		return assistantwire.ModelBinding{}, err
	}
	if recordID := ModelRecordID(p); recordID != id { // r is id's, not recordID's
		return c.ResolveModel(ctx, recordID)
	}
	base, _, err := c.ModelBaseline(ctx, p)
	if err != nil {
		return base, err
	}
	if r == nil {
		read, err := c.ModelRecord(ctx, id)
		if err != nil {
			return base, i18n.Err("assistant-models.err_read_config", i18n.Args{"error": err.Error()})
		}
		r = &read
	}
	b := EffectiveModel(p, base, r.Binding)
	if PermissionParent(p) != p.Parent {
		perm, err := c.permissionBaseline(ctx, p, base)
		if err != nil {
			return b, err
		}
		b.PermissionMode = MergeModel(perm, r.Binding).PermissionMode // as if p still followed parent (MergeModel's provider rule)
	}
	if err := checkExternalPurpose(b); err != nil {
		return b, err
	}
	return b, nil
}

func LauncherProvider(name string) string {
	if name == "" {
		return ""
	}
	return "launcher." + name
}

// ApiConfig is the connection an API binding calls, with its key opened.
func (s *Component) ApiConfig(ctx context.Context, b assistantwire.ModelBinding) (ai.Config, error) {
	var c ai.Config
	if err := checkExternalPurpose(b); err != nil {
		return c, err
	}
	var providerModels []proto.ProviderModel
	if strings.HasPrefix(b.Provider, "legacy.") {
		c = s.legacyModelConfig(ctx, b.Provider)
	} else if name, ok := strings.CutPrefix(b.Provider, "launcher."); ok {
		found := false
		for _, l := range s.StoredLaunchers(ctx) {
			if l.Name == name {
				if l.Kind != "api" && !MessagesAPI(l.API) {
					break // no gateway the manager can call: its CLI answers on a computer (models_run.go)
				}
				if err := checkAPITransport(l.Kind, l.API, l.Proxy, l.NoProxy, l.HeadersSealed != ""); err != nil {
					return c, err
				}
				c = ai.Config{API: l.API, BaseURL: l.LaunchBaseURL(), Model: l.Model, ReasoningEffort: l.Effort, Bearer: l.BearerAuth(), ViaMachine: strings.TrimSpace(l.ViaMachine)}
				providerModels = l.Models
				model, err := resolveAPITierAlias(l, cmp.Or(b.Model, l.Model))
				if err != nil {
					return c, err
				}
				c.Model, b.Model = model, ""
				// Routed and manager-owned calls share the selection/opening path (#23745), as do provider probes.
				key, _, via, err := s.openRoutedManagedKey(ctx, l, l.ViaMachine)
				if err != nil {
					return c, err
				}
				c.APIKey, c.ViaMachine = key, via
				if l.HeadersSealed != "" {
					headers, err := s.OpenKey(l.HeadersSealed)
					if err != nil {
						return c, i18n.Err("assistant-models_probe.err_open_headers")
					}
					if err := checkHeaders(headers); err != nil {
						return c, err
					}
					if l.Kind != "api" && !l.CustomHeadersSupported() {
						return c, errRuntimeHeaders
					}
					for _, header := range parseHeaders(headers) {
						name := http.CanonicalHeaderKey(header[0])
						if c.Headers == nil {
							c.Headers = map[string]string{}
						}
						c.Headers[name] = header[1]
						if strings.EqualFold(header[0], "User-Agent") {
							value := header[1]
							c.UserAgent = &value
						}
					}
				}
				found = true
				break
			}
		}
		if !found { // plain claude, a computer's own launcher, a managed one without a Messages gateway
			// Claude Code, Codex, and Antigravity launchers (an empty agent is Claude Code) known to the manager and
			// backed by a CLI or the verified built-in Antigravity companion: a deleted or unsupported launcher/runtime
			// is an error (#12027).
			viaMachine := s.host.Settings(ctx).machineID
			if name != "claude" && !s.modelRunViewSupported(ctx, name, viaMachine) {
				return c, i18n.Err("assistant-models.err_not_callable")
			}
			c = ai.Config{RunLauncher: name, ViaMachine: viaMachine}
			if c.ViaMachine == "" {
				return c, i18n.Err("assistant-models.err_run_no_machine")
			}
		}
	} else {
		return c, i18n.Err("assistant-models.err_not_api")
	}
	if proto.IsExternalLauncher(c.RunLauncher) {
		return c, i18n.Err("external-adapter.purpose_unsupported")
	}
	if b.Model != "" {
		c.Model = b.Model
	}
	if b.Effort != "" {
		c.ReasoningEffort = b.Effort
	}
	if c.RunLauncher != "" && !(&b.Orchestrator).Empty() {
		o := b.Orchestrator.Value()
		c.OrchestratorPlanner, c.OrchestratorExecutor = o.Planner, o.Executor
	}
	if c.API != "" && c.API != "messages" && c.API != "responses" && c.API != "chat" {
		return c, i18n.Err("assistant-models.err_api_protocol")
	}
	c.ModelEfforts, c.ModelNoEffort = ai.ProviderModelCapabilities(providerModels, c.Model)
	c.ModelMaxOutputTokens = ai.ProviderModelMaxOutputTokens(providerModels, c.Model)
	c.ModelNoImageInput = ai.ProviderModelNoImageInput(providerModels, c.Model)
	c.ReasoningEffort = apiModelEffort(c.API, providerModels, c.Model, c.ReasoningEffort)
	c.ReasoningEffort = ai.ConnectionReasoningEffort(c.BaseURL, c.API, c.Model, c.ReasoningEffort)
	return c, nil
}

func apiModelEffort(api string, models []proto.ProviderModel, model, effort string) string {
	switch {
	case proto.IsOrchestratorModelID(model):
		return ""
	case api == "chat":
		return ai.ChatEffortForModel(models, model, effort)
	case MessagesAPI(api):
		return ai.MessagesEffortForModel(models, model, effort)
	default:
		return effort
	}
}

// PurposeModel is purpose id's model, resolved at the start of every request.
func (c *Component) PurposeModel(id string) *ai.Client {
	return c.PurposeModelFor(id, "")
}

func (c *Component) PurposeModelFor(id, operation string) *ai.Client {
	return ai.NewResolved(func(ctx context.Context) (*ai.Client, error) {
		client, _, err := c.ResolvePurposeClient(ctx, id, operation)
		return client, err
	})
}

// ModelUsable says whether an API binding can be called: it resolves to an address, a model and a key.
func (s *Component) ModelUsable(ctx context.Context, b assistantwire.ModelBinding) bool {
	c, err := s.ApiConfig(ctx, b)
	return err == nil && c.Configured()
}

func (c *Component) ModelFingerprint(ctx context.Context, id string) (string, error) {
	b, err := c.ResolveModel(ctx, id)
	if err != nil {
		return "", err
	}
	return c.ModelBindingFingerprint(ctx, b), nil
}

// ModelBindingFingerprint changes when what the binding runs on does (the provider's settings, the key sealed anew).
func (c *Component) ModelBindingFingerprint(ctx context.Context, b assistantwire.ModelBinding) string {
	return c.bindingFingerprint(ctx, b, false)
}

// processBindingFingerprint is modelBindingFingerprint for a running process (finishModel): a launcher is hashed by its
// procRev, so a change of its models alone restarts nothing.
func (c *Component) processBindingFingerprint(ctx context.Context, b assistantwire.ModelBinding) string {
	return c.bindingFingerprint(ctx, b, true)
}

func (c *Component) bindingFingerprint(ctx context.Context, b assistantwire.ModelBinding, process bool) string {
	b.ConfigDir = ""      // where new conversations start, not what this binding runs on (#4633)
	b.PermissionMode = "" // applies to new starts/conversations, does not restart running ones
	raw, _ := json.Marshal(b)
	if strings.HasPrefix(b.Provider, "legacy.") {
		v, _ := json.Marshal(c.legacyModelConfig(ctx, b.Provider))
		raw = append(raw, v...)
	}
	if name, ok := strings.CutPrefix(b.Provider, "launcher."); ok {
		for _, l := range c.StoredLaunchers(ctx) {
			if l.Name == name {
				l.GatewayCatalog = nil // discovery is catalog data, not a change of execution settings
				v, _ := json.Marshal(l)
				if process {
					v = []byte(l.ProcRevFor(l.KeySealed))
				}
				raw = append(raw, v...)
				break
			}
		}
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
