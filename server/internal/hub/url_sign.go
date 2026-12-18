package hub

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/buswire"
	"github.com/nwverse/persona/server/internal/compat"
	"github.com/nwverse/persona/server/internal/extwire"
)

// Short-lived, single-resource-scoped signed URLs (`POST /api/v1/auth/url-sign`, query `?sig=v1.<claims>.<mac>`).
//
// Browser elements that cannot send an Authorization header (<img>, <video>, <audio>, <iframe>, streaming downloads,
// and relayed WebSockets) request a short-lived signature scoped strictly to one exact /api/v1/... target path and
// query, bound to the caller's principal and method-restricted to GET/HEAD. Long-lived device tokens never need to
// appear in any URL, DOM attribute, copied link, browser history, or access log.
const (
	urlSignParam        = "sig"
	urlSignVersion      = "v1"
	urlSignDomain       = "persona-url-sign-v1"
	urlSignTTL          = 5 * time.Minute
	urlSignMaxBatch     = 64
	urlSignMaxURLLen    = 4096
	urlSignMaxBody      = 64 << 10
	urlSignCacheFor     = 15 * time.Second
	signedNoStoreHeader = "private, no-store"
	// signedExtSandboxCSP forces every browser response authenticated by an extension self-signed URL
	// into a unique opaque origin (sandbox without allow-same-origin) so extension-rendered HTML/JS
	// can never read the Hub's localStorage (including persona.token), cookies, or DOM, nor make network calls.
	signedExtSandboxCSP = "sandbox allow-scripts; default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src data:; connect-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"
	wsAuthSubprotocol   = "persona"
	wsAuthTokenPrefix   = "persona-auth."
)

type signedURLKey struct{}

func signedURLOf(ctx context.Context) bool {
	v, _ := ctx.Value(signedURLKey{}).(bool)
	return v
}

// enforceSignedExtSandboxHeaders overwrites security headers on any response served via an
// extension self-signed URL so the extension cannot relax CSP, mutate Hub origin cookies/storage,
// redirect via Refresh, or execute scripts in the Hub's origin.
func enforceSignedExtSandboxHeaders(h http.Header) {
	h.Del("Content-Security-Policy-Report-Only")
	h.Del("Set-Cookie")
	h.Del("Clear-Site-Data")
	h.Del("Refresh")
	h.Set("Content-Security-Policy", signedExtSandboxCSP)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
}

// signedNoStoreWriter enforces Cache-Control: private, no-store on responses authenticated by a short-lived signed URL
// so browser caches cannot continue serving a signed URL after it or its view link expires.
// When extSandbox is true (roleExtension self-signed URLs), it also enforces opaque-origin sandbox CSP headers.
type signedNoStoreWriter struct {
	http.ResponseWriter
	wroteHeader bool
	extSandbox  bool
}

func (w *signedNoStoreWriter) enforce() {
	if !w.wroteHeader {
		w.wroteHeader = true
		w.Header().Set("Cache-Control", signedNoStoreHeader)
		if w.extSandbox {
			enforceSignedExtSandboxHeaders(w.Header())
		}
	}
}

func (w *signedNoStoreWriter) WriteHeader(code int) {
	if code >= 100 && code < 200 && code != http.StatusSwitchingProtocols {
		w.ResponseWriter.WriteHeader(code)
		return
	}
	w.enforce()
	w.ResponseWriter.WriteHeader(code)
}

func (w *signedNoStoreWriter) Write(b []byte) (int, error) {
	w.enforce()
	return w.ResponseWriter.Write(b)
}

// Flush delegates through ResponseController so streaming handlers that type-assert http.Flusher continue working.
func (w *signedNoStoreWriter) Flush() {
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

// Unwrap lets ResponseController and middleware reach the underlying Hijacker, Flusher, and NoteError.
func (w *signedNoStoreWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// hasSignedDisallowedHeader reports whether a signed request carries a resource-selecting header (such as
// X-Persona-Manager or its legacy alias) that is not covered by the path+query MAC. Signed requests must select a
// manager solely via the MAC-bound query parameter (?manager=).
func hasSignedDisallowedHeader(h http.Header) bool {
	legacyManager := compat.HeaderName(ManagerHeader)
	for k, vals := range h {
		if len(vals) == 0 {
			continue
		}
		if strings.EqualFold(k, ManagerHeader) || strings.EqualFold(k, legacyManager) {
			return true
		}
	}
	return false
}

type urlSignState struct {
	keyOnce      sync.Once
	fallbackKey  []byte
	mu           sync.Mutex
	deviceActive map[string]cachedDeviceActive
	extActive    map[string]cachedDeviceActive
	extBlind     map[string]blindedExtEntry // blinded token tag -> manager/ext/hash (never persisted; Hub restart invalidates all)
}

type blindedExtEntry struct {
	manager string
	extID   string
	hash    string
	exp     time.Time
}

type cachedDeviceActive struct {
	active bool
	at     time.Time
}

type signedURLClaims struct {
	Exp int64    `json:"e"`
	ID  string   `json:"d,omitempty"`
	Reg bool     `json:"g,omitempty"`
	R   string   `json:"r"`
	K   string   `json:"k,omitempty"`
	S   []string `json:"s,omitempty"`
	CE  int64    `json:"c,omitempty"`
	// Extension self-signed URL claims (set only when R == roleExtension).
	Ext   string `json:"x,omitempty"`
	Mgr   string `json:"m,omitempty"`
	EH    string `json:"h,omitempty"`
	IatNS int64  `json:"i,omitempty"`
}

var (
	errURLSignBadRequest = errors.New("invalid target URL for signing")
	errURLSignForbidden  = errors.New("this credential cannot sign the requested URL")
)

func (h *Hub) urlSigningKey() []byte {
	if h.cfg != nil && h.cfg.Token != "" {
		sum := sha256.Sum256([]byte(urlSignDomain + "\x00" + h.cfg.Token))
		return sum[:]
	}
	h.urlSign.keyOnce.Do(func() {
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			panic("url_sign: rand.Read failed: " + err.Error())
		}
		h.urlSign.fallbackKey = key
	})
	return h.urlSign.fallbackKey
}

func (h *Hub) invalidateSignedDevice(id string) {
	if id == "" {
		return
	}
	h.urlSign.mu.Lock()
	delete(h.urlSign.deviceActive, id)
	h.urlSign.mu.Unlock()
}

func (h *Hub) clearSignedDeviceCache() {
	h.urlSign.mu.Lock()
	clear(h.urlSign.deviceActive)
	clear(h.urlSign.extActive)
	clear(h.urlSign.extBlind)
	h.urlSign.mu.Unlock()
}

func (h *Hub) extensionSelfURLSignAllowed(extID string) bool {
	if extID == "" || extID == "*" || h.cfg == nil {
		return false
	}
	for _, allowed := range h.cfg.Security.ExtensionSelfURLSign {
		if allowed != "" && allowed != "*" && allowed == extID {
			return true
		}
	}
	return false
}

func (h *Hub) blindExtTokenHash(manager, extID, extHash string) string {
	mac := hmac.New(sha256.New, h.urlSigningKey())
	mac.Write([]byte("persona-url-sign-ext-hash-v1\n"))
	mac.Write([]byte(manager))
	mac.Write([]byte{'\n'})
	mac.Write([]byte(extID))
	mac.Write([]byte{'\n'})
	mac.Write([]byte(extHash))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:16])
}

func (h *Hub) registerBlindedExtHash(manager, extID, extHash string, exp time.Time) string {
	tag := h.blindExtTokenHash(manager, extID, extHash)
	now := time.Now().UTC()
	h.urlSign.mu.Lock()
	if h.urlSign.extBlind == nil {
		h.urlSign.extBlind = map[string]blindedExtEntry{}
	}
	if len(h.urlSign.extBlind) >= 256 {
		for k, v := range h.urlSign.extBlind {
			if !now.Before(v.exp) {
				delete(h.urlSign.extBlind, k)
			}
		}
		if len(h.urlSign.extBlind) >= 256 {
			clear(h.urlSign.extBlind)
		}
	}
	if prev, ok := h.urlSign.extBlind[tag]; !ok || exp.After(prev.exp) {
		h.urlSign.extBlind[tag] = blindedExtEntry{manager: manager, extID: extID, hash: extHash, exp: exp}
	}
	h.urlSign.mu.Unlock()
	return tag
}

func (h *Hub) lookupBlindedExtHash(manager, extID, tag string) (string, bool) {
	if manager == "" || extID == "" || tag == "" {
		return "", false
	}
	h.urlSign.mu.Lock()
	entry, ok := h.urlSign.extBlind[tag]
	h.urlSign.mu.Unlock()
	if !ok || entry.manager != manager || entry.extID != extID || !tokenHash(entry.hash) {
		return "", false
	}
	if !hmac.Equal([]byte(tag), []byte(h.blindExtTokenHash(manager, extID, entry.hash))) {
		return "", false
	}
	return entry.hash, true
}

func (h *Hub) invalidateSignedExtToken(manager, hash string) {
	if manager == "" || hash == "" {
		return
	}
	prefix := manager + "\x00"
	suffix := "\x00" + hash
	h.urlSign.mu.Lock()
	for k := range h.urlSign.extActive {
		if strings.HasPrefix(k, prefix) && strings.HasSuffix(k, suffix) {
			delete(h.urlSign.extActive, k)
		}
	}
	for k, v := range h.urlSign.extBlind {
		if v.manager == manager && v.hash == hash {
			delete(h.urlSign.extBlind, k)
		}
	}
	h.urlSign.mu.Unlock()
}

func (h *Hub) invalidateSignedExtManager(manager string) {
	if manager == "" {
		return
	}
	prefix := manager + "\x00"
	h.urlSign.mu.Lock()
	for k := range h.urlSign.extActive {
		if strings.HasPrefix(k, prefix) {
			delete(h.urlSign.extActive, k)
		}
	}
	for k, v := range h.urlSign.extBlind {
		if v.manager == manager {
			delete(h.urlSign.extBlind, k)
		}
	}
	h.urlSign.mu.Unlock()
}

func (h *Hub) isSignedExtensionTokenActive(ctx context.Context, manager, extID, extHash string, iat time.Time) (bool, error) {
	if manager == "" || extID == "" || !tokenHash(extHash) {
		return false, nil
	}
	h.ext.calls.mu.Lock()
	dropped := h.ext.calls.droppedSince(manager, extHash, iat)
	h.ext.calls.mu.Unlock()
	if dropped {
		return false, nil
	}
	c := h.busConnOf(manager)
	if c == nil {
		return false, nil
	}
	key := manager + "\x00" + extID + "\x00" + extHash
	now := time.Now()
	h.urlSign.mu.Lock()
	if entry, hit := h.urlSign.extActive[key]; hit && now.Sub(entry.at) < urlSignCacheFor {
		h.urlSign.mu.Unlock()
		return entry.active, nil
	}
	h.urlSign.mu.Unlock()

	qctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	a, err := buswire.Call(qctx, c, extwire.AuthorizeMethod, extwire.Authorize{Hash: extHash})
	if err != nil {
		if errors.Is(err, errBusOffline) {
			return false, nil
		}
		return false, err
	}
	active := a.Extension != "" && a.Extension == extID
	if active {
		h.ext.calls.mu.Lock()
		if h.ext.calls.droppedSince(manager, extHash, iat) {
			active = false
		}
		h.ext.calls.mu.Unlock()
	}
	h.urlSign.mu.Lock()
	if h.urlSign.extActive == nil {
		h.urlSign.extActive = map[string]cachedDeviceActive{}
	}
	if len(h.urlSign.extActive) >= 256 {
		for k, v := range h.urlSign.extActive {
			if now.Sub(v.at) >= urlSignCacheFor {
				delete(h.urlSign.extActive, k)
			}
		}
		if len(h.urlSign.extActive) >= 256 {
			clear(h.urlSign.extActive)
		}
	}
	h.urlSign.extActive[key] = cachedDeviceActive{active: active, at: now}
	h.urlSign.mu.Unlock()
	return active, nil
}

func (h *Hub) isSignedDeviceActive(ctx context.Context, id string) (bool, error) {
	if id == "" {
		return true, nil
	}
	if h.isDeviceRevoked(id) {
		return false, nil
	}
	if h.store == nil {
		return true, nil
	}
	now := time.Now()
	h.urlSign.mu.Lock()
	if c, hit := h.urlSign.deviceActive[id]; hit && now.Sub(c.at) < urlSignCacheFor {
		h.urlSign.mu.Unlock()
		return c.active, nil
	}
	h.urlSign.mu.Unlock()

	tokens, err := h.store.DeviceTokens(ctx)
	if err != nil {
		return false, err
	}
	active := false
	for _, dt := range tokens {
		if dt.ID == id {
			expired := dt.ExpiresAt != nil && !now.Before(*dt.ExpiresAt)
			active = dt.RevokedAt == nil && !expired
			break
		}
	}
	if active && h.isDeviceRevoked(id) {
		active = false
	}
	h.urlSign.mu.Lock()
	if h.urlSign.deviceActive == nil {
		h.urlSign.deviceActive = map[string]cachedDeviceActive{}
	}
	if len(h.urlSign.deviceActive) >= 256 {
		for k, v := range h.urlSign.deviceActive {
			if now.Sub(v.at) >= urlSignCacheFor {
				delete(h.urlSign.deviceActive, k)
			}
		}
		if len(h.urlSign.deviceActive) >= 256 {
			clear(h.urlSign.deviceActive)
		}
	}
	h.urlSign.deviceActive[id] = cachedDeviceActive{active: active, at: now}
	h.urlSign.mu.Unlock()
	return active, nil
}

func validSignedTargetPath(p, rawPath string) bool {
	if !strings.HasPrefix(p, "/api/v1/") {
		return false
	}
	if hasASCIIControl(p) || hasASCIIControl(rawPath) {
		return false
	}
	if p == "/api/v1/auth" || strings.HasPrefix(p, "/api/v1/auth/") ||
		p == "/api/v1/admin" || strings.HasPrefix(p, "/api/v1/admin/") {
		return false
	}
	if strings.Contains(p, "//") || strings.ContainsRune(p, '\\') {
		return false
	}
	lowerRaw := strings.ToLower(rawPath)
	if strings.Contains(lowerRaw, "%2f") || strings.Contains(lowerRaw, "%5c") {
		return false
	}
	if rawPath != "" {
		for _, seg := range strings.Split(rawPath, "/") {
			if unesc, err := url.PathUnescape(seg); err != nil || unesc == "." || unesc == ".." {
				return false
			}
		}
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func hasASCIIControl(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

// canonicalizeSignInput validates a caller-supplied relative /api/v1/... target URL and returns its parsed URL and
// canonical string (escaped path plus deterministically sorted query).
func canonicalizeSignInput(raw string) (*url.URL, string, error) {
	if raw == "" || len(raw) > urlSignMaxURLLen || hasASCIIControl(raw) || strings.ContainsRune(raw, '\\') {
		return nil, "", errURLSignBadRequest
	}
	if !strings.HasPrefix(raw, "/api/v1/") || strings.HasPrefix(raw, "//") {
		return nil, "", errURLSignBadRequest
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Opaque != "" || u.Fragment != "" {
		return nil, "", errURLSignBadRequest
	}
	if !validSignedTargetPath(u.Path, u.RawPath) {
		return nil, "", errURLSignBadRequest
	}
	vals, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, "", errURLSignBadRequest
	}
	if vals.Has("token") || vals.Has(urlSignParam) {
		return nil, "", errURLSignBadRequest
	}
	return u, canonicalTargetString(u.EscapedPath(), vals), nil
}

func canonicalTargetString(escapedPath string, vals url.Values) string {
	if len(vals) == 0 {
		return escapedPath
	}
	return escapedPath + "?" + vals.Encode()
}

func (h *Hub) computeURLSigMAC(payloadB64, canonicalTarget string) []byte {
	mac := hmac.New(sha256.New, h.urlSigningKey())
	mac.Write([]byte(urlSignDomain))
	mac.Write([]byte{'\n'})
	mac.Write([]byte(payloadB64))
	mac.Write([]byte{'\n'})
	mac.Write([]byte(canonicalTarget))
	return mac.Sum(nil)
}

// extOwnsSignedTarget reports whether target is a GET/HEAD route owned strictly by extension p.Extension
// on p.Manager: either one of its own declared API prefixes (/api/v1/<prefix>[/...], never hub-owned)
// or its own direct HTTP path (/api/v1/extensions/<self>/..., excluding /-/, /web-bundles, /transcription, /meeting-audio).
func (h *Hub) extOwnsSignedTarget(p principal, target *url.URL) bool {
	if p.Role != roleExtension || p.Extension == "" || p.Manager == "" || target == nil {
		return false
	}
	vals, err := url.ParseQuery(target.RawQuery)
	if err != nil {
		return false
	}
	if ms, has := vals[ManagerQuery]; has {
		if len(ms) != 1 || ms[0] != p.Manager {
			return false
		}
	}
	if strings.HasPrefix(target.Path, "/api/v1/extensions/") {
		if extwire.ExtensionCallScope(target.EscapedPath()) != extwire.ScopeCallPrefix+p.Extension {
			return false
		}
		rest, ok := strings.CutPrefix(target.Path, "/api/v1/extensions/"+p.Extension)
		if !ok || !strings.HasPrefix(rest, "/") {
			return false
		}
		firstSeg, _, _ := strings.Cut(strings.TrimPrefix(rest, "/"), "/")
		switch firstSeg {
		case "-", "web-bundles", "transcription", "meeting-audio":
			return false
		}
		return true
	}
	if !strings.HasPrefix(target.Path, "/api/v1/") {
		return false
	}
	seg, _, _ := strings.Cut(strings.TrimPrefix(target.Path, "/api/v1/"), "/")
	if seg == "" || seg == "extensions" || seg == "plugins" {
		return false
	}
	// Fail closed if the hub mux is unavailable, if the prefix is migratable/hub-owned,
	// or if the hub mux itself matches this exact target path at any depth.
	if h.apiMux == nil || slices.Contains(migratablePrefixes, seg) || hubOwns(h.apiMux, seg) {
		return false
	}
	if _, pat := h.apiMux.Handler(&http.Request{Method: http.MethodGet, URL: target}); pat != "" {
		return false
	}
	rep := h.extReportOf(p.Manager)
	if rep == nil {
		return false
	}
	for _, a := range rep.APIs {
		if a.Prefix == seg {
			// Match the first declared owner of seg (same precedence as extmgr.apiRoute);
			// fail closed when Extension is omitted by an older manager.
			return a.Extension != "" && a.Extension == p.Extension
		}
	}
	return false
}

func (h *Hub) canSignTarget(p principal, target *url.URL) bool {
	if p.PairHash != "" {
		return false
	}
	syn := &http.Request{Method: http.MethodGet, URL: target, Header: http.Header{}}
	if h.isWebBundleOwnerRoute(syn) && p.Role != roleFull {
		return false
	}
	switch p.Role {
	case roleFull:
		return true
	case roleReadOnly:
		if !h.readOnlyPrincipalAllowed(p.Kind) || p.ExpiresAt.IsZero() || !time.Now().Before(p.ExpiresAt) {
			return false
		}
		return h.readOnlyAllowsTarget(syn, p)
	case roleScoped:
		scope := h.scopedDeviceRoute(syn)
		return deviceAgentScope(scope) && slices.Contains(p.Scopes, scope)
	case roleAnswer:
		return allowed(p, http.MethodGet, target.Path)
	case roleExtension:
		if p.Extension == "" || p.Manager == "" || !tokenHash(p.extHash) || !h.extensionSelfURLSignAllowed(p.Extension) {
			return false
		}
		return h.extOwnsSignedTarget(p, target)
	default:
		return false
	}
}

func (h *Hub) signURLForPrincipal(p principal, raw string, now time.Time) (string, time.Time, error) {
	u, canonical, err := canonicalizeSignInput(raw)
	if err != nil {
		return "", time.Time{}, err
	}
	if !h.canSignTarget(p, u) {
		return "", time.Time{}, errURLSignForbidden
	}
	iat := now.UTC()
	if p.Role == roleExtension && !p.extAt.IsZero() && p.extAt.UTC().Before(iat) {
		iat = p.extAt.UTC()
	}
	exp := iat.Add(urlSignTTL)
	if !p.ExpiresAt.IsZero() && p.ExpiresAt.Before(exp) {
		exp = p.ExpiresAt
	}
	if !now.Before(exp) {
		return "", time.Time{}, errURLSignForbidden
	}
	claims := signedURLClaims{
		Exp: exp.Unix(),
		ID:  p.ID,
		Reg: p.registeredDevice,
		R:   p.Role,
		K:   p.Kind,
		S:   p.Scopes,
	}
	if p.Role == roleExtension {
		claims.S = nil // extension self-signed URLs carry zero Hub API scopes
		claims.Ext = p.Extension
		claims.Mgr = p.Manager
		claims.EH = h.registerBlindedExtHash(p.Manager, p.Extension, p.extHash, exp)
		claims.IatNS = iat.UnixNano()
	}
	if !p.ExpiresAt.IsZero() {
		claims.CE = p.ExpiresAt.Unix()
	}
	rawClaims, err := json.Marshal(claims)
	if err != nil {
		return "", time.Time{}, err
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(rawClaims)
	macB64 := base64.RawURLEncoding.EncodeToString(h.computeURLSigMAC(payloadB64, canonical))
	sig := urlSignVersion + "." + payloadB64 + "." + macB64
	sep := "?"
	if strings.Contains(raw, "?") {
		sep = "&"
	}
	return raw + sep + urlSignParam + "=" + sig, exp, nil
}

// hasQueryParam reports whether rawQuery contains a key matching name (decoded).
func hasQueryParam(rawQuery, name string) bool {
	if rawQuery == "" {
		return false
	}
	for _, part := range strings.Split(rawQuery, "&") {
		if part == "" {
			continue
		}
		k, _, _ := strings.Cut(part, "=")
		if k == name {
			return true
		}
		if decoded, err := url.QueryUnescape(k); err == nil && decoded == name {
			return true
		}
	}
	return false
}

func (h *Hub) verifySignedURL(r *http.Request) (principal, bool, error) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return principal{}, false, nil
	}
	if hasSignedDisallowedHeader(r.Header) {
		return principal{}, false, nil
	}
	if !validSignedTargetPath(r.URL.Path, r.URL.RawPath) {
		return principal{}, false, nil
	}
	vals, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return principal{}, false, nil
	}
	sigs := vals[urlSignParam]
	if len(sigs) != 1 || vals.Has("token") {
		return principal{}, false, nil
	}
	parts := strings.Split(sigs[0], ".")
	if len(parts) != 3 || parts[0] != urlSignVersion || parts[1] == "" || parts[2] == "" {
		return principal{}, false, nil
	}
	gotMAC, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return principal{}, false, nil
	}
	vals.Del(urlSignParam)
	canonical := canonicalTargetString(r.URL.EscapedPath(), vals)
	wantMAC := h.computeURLSigMAC(parts[1], canonical)
	if !hmac.Equal(gotMAC, wantMAC) {
		return principal{}, false, nil
	}
	rawClaims, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return principal{}, false, nil
	}
	var claims signedURLClaims
	if err := json.Unmarshal(rawClaims, &claims); err != nil {
		return principal{}, false, nil
	}
	now := time.Now().UTC()
	if now.Unix() >= claims.Exp {
		return principal{}, false, nil
	}
	if claims.CE > 0 && now.Unix() >= claims.CE {
		return principal{}, false, nil
	}
	switch claims.R {
	case roleFull, roleReadOnly, roleScoped, roleAnswer, roleExtension:
	default:
		return principal{}, false, nil
	}
	if claims.R == roleExtension {
		if claims.Ext == "" || claims.Mgr == "" || claims.EH == "" || claims.IatNS <= 0 || len(claims.S) > 0 {
			return principal{}, false, nil
		}
		if !h.extensionSelfURLSignAllowed(claims.Ext) {
			return principal{}, false, nil
		}
		extHash, ok := h.lookupBlindedExtHash(claims.Mgr, claims.Ext, claims.EH)
		if !ok {
			return principal{}, false, nil
		}
		iat := time.Unix(0, claims.IatNS).UTC()
		if iat.After(now.Add(5 * time.Second)) {
			return principal{}, false, nil
		}
		expTime := time.Unix(claims.Exp, 0).UTC()
		if !expTime.After(iat) || expTime.Sub(iat) > urlSignTTL {
			return principal{}, false, nil
		}
		p := principal{
			ID:        "extension:" + claims.Ext,
			Role:      roleExtension,
			Extension: claims.Ext,
			Manager:   claims.Mgr,
			extHash:   extHash,
			extAt:     iat,
			ExpiresAt: expTime,
			extOpens:  true,
		}
		if !h.canSignTarget(p, r.URL) {
			return principal{}, false, nil
		}
		active, err := h.isSignedExtensionTokenActive(r.Context(), claims.Mgr, claims.Ext, extHash, iat)
		if err != nil {
			return principal{}, false, err
		}
		if !active {
			return principal{}, false, nil
		}
		return p, true, nil
	}
	if claims.R == roleReadOnly && claims.CE == 0 {
		return principal{}, false, nil
	}
	if claims.K == tokenKindViewLink && !h.hasViewLinkID(claims.ID) {
		return principal{}, false, nil
	}
	if claims.Reg && claims.ID != "" {
		active, err := h.isSignedDeviceActive(r.Context(), claims.ID)
		if err != nil {
			return principal{}, false, err
		}
		if !active {
			return principal{}, false, nil
		}
	}
	p := principal{
		ID:               claims.ID,
		Role:             claims.R,
		Kind:             claims.K,
		Scopes:           claims.S,
		registeredDevice: claims.Reg,
	}
	if claims.CE > 0 {
		p.ExpiresAt = time.Unix(claims.CE, 0).UTC()
	}
	return p, true, nil
}

// extractWSSubprotocolToken reads an auth credential carried via `Sec-WebSocket-Protocol: persona, persona-auth.<b64url>`
// on WebSocket upgrade requests and returns a cloned request with the `persona-auth.*` token stripped so downstream
// handlers and Accept never see or echo the credential.
func extractWSSubprotocolToken(r *http.Request) (string, *http.Request, bool) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return "", r, false
	}
	rawVals := r.Header.Values("Sec-WebSocket-Protocol")
	if len(rawVals) == 0 {
		return "", r, false
	}
	var kept []string
	var encoded string
	found := false
	invalid := false
	for _, header := range rawVals {
		for _, item := range strings.Split(header, ",") {
			proto := strings.TrimSpace(item)
			if proto == "" {
				continue
			}
			if rest, ok := strings.CutPrefix(proto, wsAuthTokenPrefix); ok {
				if found || rest == "" {
					invalid = true
				} else {
					encoded = rest
					found = true
				}
				continue
			}
			kept = append(kept, proto)
		}
	}
	if !found {
		return "", r, false
	}
	r2 := r.Clone(r.Context())
	if len(kept) > 0 {
		r2.Header.Set("Sec-WebSocket-Protocol", strings.Join(kept, ", "))
	} else {
		r2.Header.Del("Sec-WebSocket-Protocol")
	}
	if invalid {
		return "", r2, true
	}
	decoded, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(decoded) == 0 {
		return "", r2, true
	}
	return string(decoded), r2, true
}

type urlSignRequest struct {
	URLs []string `json:"urls"`
}

type urlSignResponse struct {
	URLs      []string  `json:"urls"`
	ExpiresAt time.Time `json:"expires_at"`
}

// isExtensionSelfURLSignRequest reports whether r is an authenticated, explicitly allowlisted
// extension token calling POST /api/v1/auth/url-sign directly (never via a signed URL).
func (h *Hub) isExtensionSelfURLSignRequest(r *http.Request, p principal) bool {
	return r != nil &&
		r.Method == http.MethodPost &&
		r.URL.EscapedPath() == "/api/v1/auth/url-sign" &&
		!signedURLOf(r.Context()) &&
		p.Role == roleExtension &&
		p.Extension != "" &&
		p.Manager != "" &&
		tokenHash(p.extHash) &&
		h.extensionSelfURLSignAllowed(p.Extension)
}

func (h *Hub) handleURLSign(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if signedURLOf(r.Context()) {
		writeErrCode(w, http.StatusForbidden, "signed_url_cannot_resign", errors.New("a signed URL cannot mint new signed URLs"))
		return
	}
	p := principalOf(r.Context())
	if p.PairHash != "" || (p.Role != roleFull && p.Role != roleReadOnly && p.Role != roleScoped && p.Role != roleAnswer && !(p.Role == roleExtension && h.extensionSelfURLSignAllowed(p.Extension))) {
		writeErrCode(w, http.StatusForbidden, "forbidden", errURLSignForbidden)
		return
	}
	var req urlSignRequest
	if err := decodeJSONBody(w, r, &req, urlSignMaxBody); err != nil {
		writeBodyErr(w, err, err)
		return
	}
	if len(req.URLs) == 0 || len(req.URLs) > urlSignMaxBatch {
		writeErrCode(w, http.StatusBadRequest, "bad_request", errors.New("urls must contain between 1 and 64 entries"))
		return
	}
	now := time.Now().UTC()
	out := make([]string, len(req.URLs))
	var minExp time.Time
	for i, raw := range req.URLs {
		signed, exp, err := h.signURLForPrincipal(p, raw, now)
		if err != nil {
			if errors.Is(err, errURLSignForbidden) {
				writeErrCode(w, http.StatusForbidden, "forbidden", err)
			} else {
				writeErrCode(w, http.StatusBadRequest, "bad_request", err)
			}
			return
		}
		out[i] = signed
		if minExp.IsZero() || exp.Before(minExp) {
			minExp = exp
		}
	}
	writeJSON(w, urlSignResponse{
		URLs:      out,
		ExpiresAt: minExp.UTC().Truncate(time.Second),
	})
}
