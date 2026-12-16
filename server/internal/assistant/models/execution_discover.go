package models

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/modelhttp"
	"github.com/nwverse/persona/server/internal/netproxy"
	"github.com/nwverse/persona/server/internal/proto"
)

const discoveryPageLimit = 100
const discoveryMaxPages = 16
const discoveryMaxBytes = 4 << 20
const discoveryTimeout = 15 * time.Second
const discoveryMaxEfforts = 16

// discoveryMaxModels is the hard bound on a discovery read, well above maxChannelModels: an upstream may list more
// than a channel keeps (the filter and fitChannelModels cut it to the limit), but not without end.
const discoveryMaxModels = 8 * maxChannelModels

// Discovery failures intentionally contain no upstream URLs, bodies, headers or credentials.
var errModelDiscovery = i18n.Err("assistant-execution.err_discovery")

type discoveredModel struct {
	Canonical string              `json:"id"`
	Name      string              `json:"display_name"`
	Family    string              `json:"family"`
	Protocols []proto.ChannelEdge `json:"protocols"`
	Input     int                 `json:"max_input_tokens"`
	Output    int                 `json:"max_tokens"`
	Caps      *proto.ModelCaps    `json:"capabilities"`
	Effort    *struct {
		Levels  []string        `json:"levels"`
		Default string          `json:"default"`
		Via     proto.EffortVia `json:"via"`
		Suffix  string          `json:"suffix_format"`
	} `json:"effort"`
}

func (m discoveredModel) Model() proto.ChannelModel {
	out := proto.ChannelModel{Canonical: strings.TrimSpace(m.Canonical), Name: m.Name, Family: m.Family,
		ContextWindow: max(m.Input, 0), MaxOutputTokens: max(m.Output, 0), Caps: m.Caps}
	for _, e := range m.Protocols {
		if !e.Protocol.WellFormed() {
			continue
		}
		if e.Tier == "bridged" {
			e.Tier = proto.EdgeBridgedExperimental
		}
		if !e.Tier.Valid() {
			e.Tier = proto.EdgeNative
		}
		out.Edges = append(out.Edges, e)
	}
	if m.Effort != nil {
		for _, level := range m.Effort.Levels {
			level = strings.TrimSpace(level)
			if len(out.Efforts) == discoveryMaxEfforts {
				break
			}
			if level != "" && len(level) <= 32 && !slices.Contains(out.Efforts, level) {
				out.Efforts = append(out.Efforts, level)
			}
		}
		if len(m.Effort.Default) <= 32 {
			out.DefaultEffort = m.Effort.Default
		}
		if via := m.Effort.Via; via == proto.EffortParam || via == proto.EffortNone || via == proto.EffortModelSuffix {
			out.EffortWire = &proto.EffortWire{Via: via}
			if via == proto.EffortModelSuffix && m.Effort.Suffix != "" && len(m.Effort.Suffix) <= proto.MaxModelIDLen {
				out.EffortWire.Map = map[string]string{}
				for _, level := range out.Efforts {
					wire := strings.ReplaceAll(strings.ReplaceAll(m.Effort.Suffix, "{id}", out.Canonical), "{level}", level)
					if proto.ValidModelID(wire) {
						out.EffortWire.Map[level] = wire
					}
				}
			}
		}
	}
	return out
}

// fetchDiscoveredModels is bounded across the whole request, including every page. Redirects are refused so an
// upstream cannot send the channel's credential to a different host. Only configured endpoint addresses are used.
func fetchDiscoveredModels(ctx context.Context, client *http.Client, address, key, auth, headers string) ([]proto.ChannelModel, error) {
	ctx, cancel := context.WithTimeout(ctx, discoveryTimeout)
	defer cancel()
	clientCopy := *client
	clientCopy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
		return nil, errModelDiscovery
	}
	var out []proto.ChannelModel
	seen := map[string]bool{}
	cursor := ""
	cursors := map[string]bool{}
	budget := int64(discoveryMaxBytes)
	for page := 0; page < discoveryMaxPages; page++ {
		q := u.Query()
		q.Set("limit", strconv.Itoa(discoveryPageLimit))
		q.Del("after_id")
		if cursor != "" {
			q.Set("after_id", cursor)
		}
		u.RawQuery = q.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, errModelDiscovery
		}
		for _, hd := range parseHeaders(headers) {
			req.Header.Set(hd[0], hd[1])
		}
		modelhttp.SetDefaultUserAgent(req.Header)
		modelhttp.Source{Role: "background"}.ApplyForURL(req.Header, u.String())
		if req.Header.Get("anthropic-version") == "" {
			req.Header.Set("anthropic-version", "2023-06-01")
		}
		req.Header.Set("Accept", "application/json")
		if key != "" {
			if auth != "bearer" {
				req.Header.Set("x-api-key", key)
			}
			if auth != "api_key" {
				req.Header.Set("Authorization", "Bearer "+key)
			}
		}
		resp, err := clientCopy.Do(req)
		if err != nil {
			return nil, errModelDiscovery
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, errModelDiscovery
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, budget+1))
		resp.Body.Close()
		if readErr != nil || int64(len(body)) > budget {
			return nil, errModelDiscovery
		}
		budget -= int64(len(body))
		var result struct {
			Data []discoveredModel `json:"data"`
			More bool              `json:"has_more"`
			Last string            `json:"last_id"`
		}
		if json.Unmarshal(body, &result) != nil || result.Data == nil {
			return nil, errModelDiscovery
		}
		for _, raw := range result.Data {
			raw.Canonical = strings.TrimSpace(raw.Canonical)
			if !proto.ValidModelID(raw.Canonical) || seen[raw.Canonical] {
				continue
			}
			m := raw.Model()
			if seen[m.Canonical] {
				continue
			}
			seen[m.Canonical] = true
			out = append(out, m)
			if len(out) > discoveryMaxModels {
				// More ids than any channel can list even after filtering: a refusal with no details, as every
				// other discovery failure is, rather than a list no one could use.
				return nil, errModelDiscovery
			}
		}
		if !result.More {
			return out, nil
		}
		if result.Last == "" || cursors[result.Last] || len(result.Data) == 0 {
			return nil, errModelDiscovery
		}
		cursor = result.Last
		cursors[cursor] = true
	}
	return nil, errModelDiscovery
}

// mergeDiscoveredFields replaces fields still equal to the previous upstream snapshot and preserves fields edited
// by the owner, including removals. On first discovery, every existing field is a manual override.
func mergeDiscoveredFields(current, previous, next map[string]any) map[string]any {
	out := map[string]any{}
	keys := map[string]bool{}
	for k := range current {
		keys[k] = true
	}
	for k := range previous {
		keys[k] = true
	}
	for k := range next {
		keys[k] = true
	}
	for k := range keys {
		c, cok := current[k]
		p, pok := previous[k]
		n, nok := next[k]
		cm, cMap := c.(map[string]any)
		pm, _ := p.(map[string]any)
		nm, nMap := n.(map[string]any)
		if cMap && nMap {
			out[k] = mergeDiscoveredFields(cm, pm, nm)
			continue
		}
		if cok == pok && reflect.DeepEqual(c, p) {
			if nok {
				out[k] = n
			}
		} else if cok {
			out[k] = c
		}
	}
	return out
}

func mergeDiscoveredModels(current, previous, next []proto.ChannelModel) []proto.ChannelModel {
	out := slices.Clone(current)
	for _, n := range next {
		i := slices.IndexFunc(out, func(m proto.ChannelModel) bool { return m.Canonical == n.Canonical })
		if i < 0 {
			out = append(out, n)
			continue
		}
		var old proto.ChannelModel
		for _, p := range previous {
			if p.Canonical == n.Canonical {
				old = p
				break
			}
		}
		asMap := func(v proto.ChannelModel) map[string]any {
			b, _ := json.Marshal(v)
			var m map[string]any
			_ = json.Unmarshal(b, &m)
			return m
		}
		p := asMap(old)
		if old.Canonical == "" {
			p = map[string]any{}
		}
		b, _ := json.Marshal(mergeDiscoveredFields(asMap(out[i]), p, asMap(n)))
		out[i] = proto.ChannelModel{}
		_ = json.Unmarshal(b, &out[i])
	}
	return out
}

func discoveryEndpoint(c StoredChannel) (string, error) {
	d := proto.ModelDiscover{Path: "/v1/models"}
	if c.ModelPolicy != nil && c.ModelPolicy.Discover != nil {
		d = *c.ModelPolicy.Discover
	}
	if d.Path == "" {
		d.Path = "/v1/models"
	}
	path, err := url.Parse(d.Path)
	if err != nil || !strings.HasPrefix(d.Path, "/") || path.IsAbs() || path.Host != "" || path.Fragment != "" {
		return "", errModelDiscovery
	}
	base := c.BaseURL
	if d.Protocol == "" && len(c.Endpoints) > 0 {
		d.Protocol = c.Endpoints[0].Protocol
	}
	if d.Protocol != "" {
		i := c.endpoint(d.Protocol)
		if i < 0 {
			return "", errModelDiscovery
		}
		if c.Endpoints[i].BaseURL != "" {
			base = c.Endpoints[i].BaseURL
		}
	}
	u, err := url.Parse(base)
	if err != nil {
		return "", errModelDiscovery
	}
	// The standard model path follows the configured API prefix, using the same normalization as a probe.
	// Other explicitly configured paths are origin-relative. No credential ever goes to a different authority.
	address := u.ResolveReference(path).String()
	if path.Path == "/v1/models" {
		target := (probeTarget{base: strings.TrimRight(strings.TrimSpace(base), "/"), Api: apiWord(d.Protocol)}).modelsEndpoint()
		targetURL, parseErr := url.Parse(target)
		if parseErr != nil {
			return "", errModelDiscovery
		}
		targetURL.RawQuery = path.RawQuery
		address = targetURL.String()
	}
	return address, nil
}

func (s *Component) discoverChannel(ctx context.Context, c *StoredChannel) error {
	mode := proto.EffectiveModelPolicy(c.ModelPolicy, c.Models)
	address, err := discoveryEndpoint(*c)
	if err != nil {
		return err
	}
	key, err := s.OpenKey(c.KeySealed)
	if err != nil || looksLikeReference(key) {
		return errModelDiscovery
	}
	headers, err := s.OpenKey(c.HeadersSealed)
	if err != nil {
		return errModelDiscovery
	}
	// A channel without its own proxy follows the hub process's proxy environment; a channel proxy overrides it and
	// applies the channel's NoProxy. The helper owns parsing and keeps a malformed proxy a generic discovery failure.
	transport, err := netproxy.ChannelTransport(c.Proxy, c.NoProxy)
	if err != nil {
		return errModelDiscovery
	}
	defer transport.CloseIdleConnections()
	models, err := fetchDiscoveredModels(ctx, &http.Client{Transport: transport, Timeout: discoveryTimeout}, address, key, c.Auth, headers)
	if err != nil {
		return err
	}
	filter, defaults, defaultEffort := discoveryRules(c.ModelPolicy)
	filtered, skipped := filterDiscovered(models, filter)
	// Levels are filled into the upstream's list itself, before the merge, so the snapshot kept below is the filled
	// one: the next refresh reads a filled value as the upstream's, never as the owner's edit, while a level the owner
	// ticked or cleared by hand differs from the snapshot and stays theirs (mergeOwnedDiscovery).
	filled := fillDiscoveredEfforts(filtered, defaults, defaultEffort)
	// A model the owner removed stays out while the upstream lists it (removedByOwner); its row stays in the snapshot,
	// so Settings can offer it back as the upstream lists it.
	removedIDs, removed := c.ownerRemoved(filtered)
	offered := withoutRemoved(filtered, removed)
	current := pruneFilteredDiscovered(c.Models, c.DiscoveredModels, c.DiscoveryManual, filter)
	merged, manual := mergeOwnedDiscovery(current, c.DiscoveredModels, offered, c.DiscoveryManual)
	if len(merged) == 0 && c.ModelPolicy != nil && c.ModelPolicy.Mode == proto.ModelPolicyFixed {
		return errModelDiscovery
	}
	byHand, listed := map[string]bool{}, map[string]bool{}
	for id := range manual {
		byHand[id] = true
	}
	for _, m := range offered {
		listed[m.Canonical] = true
	}
	merged, over := fitChannelModels(merged, listed, byHand, maxChannelModels)
	kept := map[string]bool{}
	for _, m := range merged {
		kept[m.Canonical] = true
	}
	snapshot := slices.DeleteFunc(slices.Clone(filtered), func(m proto.ChannelModel) bool { return !kept[m.Canonical] && !removed[m.Canonical] })
	keptListed, keptFilled := 0, 0
	for _, m := range snapshot {
		if !kept[m.Canonical] {
			continue
		}
		keptListed++
		if filled[m.Canonical] {
			keptFilled++
		}
	}
	c.Models, c.DiscoveredModels, c.DiscoveryManual, c.DiscoveryRemoved = merged, snapshot, manual, removedIDs
	p := proto.ModelPolicy{Mode: mode}
	if c.ModelPolicy != nil {
		p = *c.ModelPolicy
	}
	p.DiscoveredAt = time.Now().UTC()
	p.LastDiscovery = &proto.DiscoveryReport{Listed: len(models), Filtered: skipped, Kept: keptListed, OverLimit: over,
		Limit: maxChannelModels, Filled: keptFilled}
	c.ModelPolicy = &p
	return nil
}

// pruneFilteredDiscovered drops from current the models an earlier discovery brought in (they are in previous) that
// the filter now skips, unless the owner edited one (masks): adding a filter shrinks a list discovered before it.
// A model the owner added by hand is never in previous and stays whatever the filter says.
func pruneFilteredDiscovered(current, previous []proto.ChannelModel, masks map[string][]string, f discoveryFilter) []proto.ChannelModel {
	if f.Empty() {
		return current
	}
	discovered := map[string]bool{}
	for _, p := range previous {
		discovered[p.Canonical] = true
	}
	return slices.DeleteFunc(slices.Clone(current), func(m proto.ChannelModel) bool {
		return discovered[m.Canonical] && len(masks[m.Canonical]) == 0 && !f.Keep(m.Canonical)
	})
}

// discoveryRules reads the filter and the default thinking levels (weakest first) a channel configures for what it
// discovers; a save checks both (validModelDiscover).
func discoveryRules(p *proto.ModelPolicy) (discoveryFilter, []string, string) {
	if p == nil || p.Discover == nil {
		return discoveryFilter{}, nil, ""
	}
	d := p.Discover
	return parseDiscoveryFilter(d.Include, d.Exclude), proto.ProjectEfforts(d.Efforts, proto.EffortLevels), d.DefaultEffort
}

// fillDiscoveredEfforts gives the built-in catalog's thinking levels (catalogEfforts: vendor prefix and serving
// channel suffixes aside) to the listed models the upstream said nothing about, and the channel's defaults to those the
// catalog does not know either. A model with levels keeps them, and one the upstream says takes none
// (effort via "none") gets none. It returns the canonical ids it filled.
func fillDiscoveredEfforts(models []proto.ChannelModel, defaults []string, defaultEffort string) map[string]bool {
	filled := map[string]bool{}
	for i := range models {
		m := &models[i]
		if len(m.Efforts) > 0 || (m.EffortWire != nil && m.EffortWire.Via == proto.EffortNone) {
			continue
		}
		levels, def := catalogEffortRow(m.Canonical)
		if len(levels) == 0 {
			levels, def = defaults, defaultEffort
		}
		if len(levels) == 0 {
			continue
		}
		m.Efforts = slices.Clone(levels)
		// An upstream default that is one of the levels stays; else the catalog's (or the channel's) default.
		if !slices.Contains(levels, m.DefaultEffort) {
			m.DefaultEffort = def
		}
		filled[m.Canonical] = true
	}
	return filled
}

// Refresh outside the mutation lock, then reject a stale write if configuration changed while the upstream ran.
func (s *Component) RefreshChannelModels(ctx context.Context, name string, revision *int64) error {
	catalog, err := s.ReadChannelCatalog(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(catalog, func(c StoredChannel) bool { return c.Name == name })
	if i < 0 {
		return errChannelNotFound
	}
	c := catalog[i]
	before := c.Rev()
	if err = s.discoverChannel(ctx, &c); err != nil {
		return err
	}
	s.models.Mu.Lock()
	defer s.models.Mu.Unlock()
	r, err := s.readChannelRecords(ctx)
	if err != nil {
		return err
	}
	if revision != nil && *revision != r.state.Revision {
		return ErrChannelRevision
	}
	i = slices.IndexFunc(r.catalog, func(c StoredChannel) bool { return c.Name == name })
	if i < 0 {
		return errChannelNotFound
	}
	if r.catalog[i].Rev() != before {
		return ErrChannelRevision
	}
	now := time.Now().UTC()
	r.point(now, "discover", name, nil, nil)
	c.Updated = now
	r.catalog = slices.Clone(r.catalog)
	r.catalog[i] = c
	return s.storeChannelRecords(ctx, r)
}

// mergeOwnedDiscovery keeps explicit field ownership across refreshes, including values that initially matched
// discovery. A configured capabilities object is one override because its bool fields do not carry presence bits.
func mergeOwnedDiscovery(current, previous, next []proto.ChannelModel, owned map[string][]string) ([]proto.ChannelModel, map[string][]string) {
	asMap := func(v proto.ChannelModel) map[string]any {
		b, _ := json.Marshal(v)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		return m
	}
	masks := map[string][]string{}
	for id, fields := range owned {
		masks[id] = slices.Clone(fields)
	}
	for _, c := range current {
		cm := asMap(c)
		pm := map[string]any{}
		for _, p := range previous {
			if p.Canonical == c.Canonical {
				pm = asMap(p)
				break
			}
		}
		keys := map[string]bool{}
		for k := range cm {
			keys[k] = true
		}
		for k := range pm {
			keys[k] = true
		}
		for k := range keys {
			cv, cok := cm[k]
			pv, pok := pm[k]
			if cok != pok || !reflect.DeepEqual(cv, pv) {
				if !slices.Contains(masks[c.Canonical], k) {
					masks[c.Canonical] = append(masks[c.Canonical], k)
				}
			}
		}
	}
	out := mergeDiscoveredModels(current, previous, next)
	for i, m := range out {
		var c *proto.ChannelModel
		for j := range current {
			if current[j].Canonical == m.Canonical {
				c = &current[j]
				break
			}
		}
		if c == nil {
			continue
		}
		cm, mm := asMap(*c), asMap(m)
		for _, field := range masks[m.Canonical] {
			if v, ok := cm[field]; ok {
				mm[field] = v
			} else {
				delete(mm, field)
			}
		}
		b, _ := json.Marshal(mm)
		out[i] = proto.ChannelModel{}
		_ = json.Unmarshal(b, &out[i])
	}
	return out, masks
}

// Discovery has no background scheduler: only save and manual are supported triggers.
func validModelDiscover(d *proto.ModelDiscover, endpoints []proto.ChannelEndpoint) bool {
	if d == nil {
		return true
	}
	if d.Refresh != "" && d.Refresh != "manual" && d.Refresh != "save" {
		return false
	}
	if d.Protocol != "" && !slices.ContainsFunc(endpoints, func(e proto.ChannelEndpoint) bool { return e.Protocol == d.Protocol }) {
		return false
	}
	if !validModelPatterns(d.Include) || !validModelPatterns(d.Exclude) || !validDefaultEfforts(d.Efforts, d.DefaultEffort) {
		return false
	}
	if d.Path == "" {
		return true
	}
	u, err := url.Parse(d.Path)
	return err == nil && strings.HasPrefix(d.Path, "/") && !u.IsAbs() && u.Host == "" && u.Fragment == ""
}

// maxModelPatterns bounds each of a channel's Include and Exclude lists; maxModelPatternLen bounds one pattern.
const (
	maxModelPatterns   = 32
	maxModelPatternLen = 128
)

// validModelPatterns reports whether patterns is a list a channel may store: at most maxModelPatterns, each non-empty
// once trimmed, at most maxModelPatternLen bytes, and made only of what a model id holds plus "*" and "?".
func validModelPatterns(patterns []string) bool {
	if len(patterns) > maxModelPatterns {
		return false
	}
	for _, p := range patterns {
		p = strings.TrimSpace(p)
		if p == "" || len(p) > maxModelPatternLen {
			return false
		}
		if bare := strings.NewReplacer("*", "x", "?", "x").Replace(p); !proto.ValidModelID(bare) {
			return false
		}
	}
	return true
}

// validDefaultEfforts reports whether a channel's default levels are known levels, each once, and its default one of
// them (or empty).
func validDefaultEfforts(levels []string, def string) bool {
	if len(levels) > len(proto.EffortLevels) {
		return false
	}
	for i, l := range levels {
		if !slices.Contains(proto.EffortLevels, l) || slices.Contains(levels[:i], l) {
			return false
		}
	}
	return def == "" || slices.Contains(levels, def)
}
