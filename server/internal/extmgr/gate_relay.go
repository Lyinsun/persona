package extmgr

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/extension"
	"github.com/nwverse/persona/server/internal/lazyre"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// A relayed command gate (#12904): an extension whose assistant command talks to its unix socket on this machine
// (gate file socket_env) is reached from an assistant on any computer. The node's gate proxy holds the call to the
// gate's rules, as for a gate with an HTTP base, and sends it here (proto.MethodGateRelay); this asks the extension for
// its credentials now (assistant.credentials), dials the socket they name, puts the token on the request as the gate
// file says (GateFile.RelayAuth) and answers what the extension said. The node never gets the token for this.

const (
	// gateRelayFor bounds one relayed call, the extension's answer read to its end.
	gateRelayFor = 60 * time.Second
)

var (
	gateRelayMethod = lazyre.New(`^[A-Z]{1,16}$`)
	gateRelayRef    = lazyre.New(`\$\{([A-Z_][A-Z0-9_]*)\}`)
)

// relayGate is the enabled extension's gate that has command and a socket_env, with its extension and contribution.
func (ps *extensions) relayGate(command string) (id, contribution string, gf *extension.GateFile) {
	if ps == nil {
		return "", "", nil
	}
	for _, p := range ps.reg.List() {
		if !p.Record.Enabled || p.Problem != "" || p.Dir == "" {
			continue
		}
		for _, a := range p.Manifest.Assistants() {
			if a.Gate == "" {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(p.Dir, filepath.FromSlash(a.Gate)))
			if err != nil {
				continue
			}
			g, err := extension.ParseGate(raw)
			if err != nil || g.Command != command || g.SocketEnv == "" {
				continue
			}
			return p.Record.ID, a.ID, g
		}
	}
	return "", "", nil
}

// RelayGate answers a node's gate.relay: machineID is the connection the request came in on, a computer of this
// manager's (permission_denied for any other).
func (h *Manager) RelayGate(ctx context.Context, machineID string, raw json.RawMessage) (any, error) {
	if h.machineByID(machineID) == nil {
		return nil, &rpc.Error{Code: extension.CodePermissionDenied, Message: "gate.relay: not from a computer of this manager"}
	}
	var p proto.GateRelayParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpc.Error{Code: "invalid_params", Message: "gate.relay: " + err.Error()}
	}
	decodedPath, pathOK := parseGateRelayPath(p.Path)
	if !gateRelayMethod.MatchString(p.Method) || !pathOK ||
		len(p.Body) > proto.GateRelayMaxBody {
		return nil, &rpc.Error{Code: "invalid_params", Message: "gate.relay: a method, a path from / and a body within bounds"}
	}
	id, contribution, gf := h.extensions.relayGate(p.Command)
	if gf == nil {
		return nil, &rpc.Error{Code: "not_found", Message: fmt.Sprintf("gate.relay: no relayed gate %q (the extension is switched off or gone)", p.Command)}
	}
	auth := gf.RelayAuth()
	env := h.extensions.assistantCredentials(ctx, id, contribution, gf.Env)
	socket := env[gf.SocketEnv]
	routeDigest, ok := gateRelayRouteDigest(id, contribution, socket, auth, env)
	if !ok {
		return nil, &rpc.Error{Code: "unavailable", Message: "gate.relay: " + p.Command + ": the extension gave no socket or credentials"}
	}
	if isGateRelayWrite(gf, p.Method, decodedPath) && p.ExpectedRouteDigest == "" {
		return nil, &rpc.Error{Code: extension.CodePermissionDenied, Message: "gate.relay: relayed write requires a verified route digest"}
	}
	if p.ExpectedRouteDigest != "" && p.ExpectedRouteDigest != routeDigest {
		return nil, &rpc.Error{Code: extension.CodePermissionDenied, Message: "gate.relay: upstream route or credentials changed since authorization"}
	}
	ans, err := relayToSocketDecoded(ctx, socket, gf.Command, auth, env, p, decodedPath)
	if err != nil {
		return nil, err
	}
	ans.RouteDigest = routeDigest
	return ans, nil
}

// isGateRelayWrite reports whether a relayed request is a write or side-effecting GET/HEAD route.
// decodedPath must be the validated, decoded path returned by parseGateRelayPath so write
// classification and upstream forwarding inspect the exact same path form.
func isGateRelayWrite(gf *extension.GateFile, method, decodedPath string) bool {
	if method != http.MethodGet && method != http.MethodHead {
		return true
	}
	if proto.AgentAPIWriteGET(method, decodedPath) {
		return true
	}
	for _, prefix := range []string{func() string {
		if gf != nil {
			return gf.PathPrefix
		}
		return ""
	}(), "/agent/v1"} {
		trimmedPrefix := strings.Trim(strings.TrimSpace(prefix), "/")
		if trimmedPrefix == "" {
			continue
		}
		withoutLeading := strings.TrimPrefix(decodedPath, "/")
		if rest, ok := strings.CutPrefix(withoutLeading, trimmedPrefix); ok && (rest == "" || strings.HasPrefix(rest, "/")) {
			if proto.AgentAPIWriteGET(method, rest) {
				return true
			}
		}
	}
	return false
}

// resolveGateRelayAuth resolves every ${VAR} reference in auth.Value against env and returns ok=false
// whenever the auth spec is incomplete or any referenced credential variable is missing/empty.
func resolveGateRelayAuth(auth *proto.GateAuth, env map[string]string) (header, resolved string, ok bool) {
	if auth == nil || strings.TrimSpace(auth.Header) == "" || strings.TrimSpace(auth.Value) == "" {
		return "", "", false
	}
	missing := false
	resolved = gateRelayRef.ReplaceAllStringFunc(auth.Value, func(m string) string {
		val := env[gateRelayRef.FindStringSubmatch(m)[1]]
		if val == "" {
			missing = true
		}
		return val
	})
	if missing || strings.TrimSpace(resolved) == "" {
		return "", "", false
	}
	return auth.Header, resolved, true
}

// gateRelayRouteDigest returns a SHA-256 hex digest binding the resolved extension, contribution,
// unix socket path, auth header name, and resolved credential value (never returning raw secrets).
// Returns ok=false if socket or any referenced auth credential variable is missing.
func gateRelayRouteDigest(id, contribution, socket string, auth *proto.GateAuth, env map[string]string) (string, bool) {
	if id == "" || socket == "" || !filepath.IsAbs(socket) {
		return "", false
	}
	header, resolvedAuth, ok := resolveGateRelayAuth(auth, env)
	if !ok {
		return "", false
	}
	raw, _ := json.Marshal(struct {
		ID           string `json:"id"`
		Contribution string `json:"contribution"`
		Socket       string `json:"socket"`
		Header       string `json:"header"`
		Auth         string `json:"auth"`
	}{
		ID:           id,
		Contribution: contribution,
		Socket:       socket,
		Header:       header,
		Auth:         resolvedAuth,
	})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), true
}

// validGateRelayPath checks that a relayed command-gate path is an unambiguous
// absolute path with no duplicate/empty interior segments, dot segments, URL
// delimiters ("?", "#"), backslashes, encoded separators/dots, or control
// characters.
func validGateRelayPath(p string) bool {
	if !strings.HasPrefix(p, "/") {
		return false
	}
	if p == "/" {
		return true
	}
	segs := strings.Split(p[1:], "/")
	for i, seg := range segs {
		if seg == "" {
			if i == len(segs)-1 && len(segs) > 1 {
				continue
			}
			return false
		}
		if seg == "." || seg == ".." {
			return false
		}
		for j := 0; j < len(seg); j++ {
			ch := seg[j]
			if ch < 0x20 || ch == 0x7f || ch == '\\' || ch == '?' || ch == '#' {
				return false
			}
		}
		if strings.ContainsRune(seg, '%') {
			dec, err := url.PathUnescape(seg)
			if err != nil || dec == "." || dec == ".." {
				return false
			}
			for j := 0; j < len(dec); j++ {
				ch := dec[j]
				if ch < 0x20 || ch == 0x7f || ch == '/' || ch == '\\' || ch == '?' || ch == '#' {
					return false
				}
			}
		}
	}
	return true
}

// parseGateRelayPath validates a relayed command-gate path and returns its decoded path
// form once so write classification and upstream socket forwarding agree on the exact same path.
func parseGateRelayPath(p string) (string, bool) {
	if !validGateRelayPath(p) {
		return "", false
	}
	decoded, err := url.PathUnescape(p)
	if err != nil {
		return "", false
	}
	return decoded, true
}

// relayToSocket sends p to the HTTP server on socket, auth's header set (each ${NAME} from env), and reads its answer.
func relayToSocket(ctx context.Context, socket, host string, auth *proto.GateAuth, env map[string]string, p proto.GateRelayParams) (proto.GateRelayAnswer, error) {
	decodedPath, ok := parseGateRelayPath(p.Path)
	if !ok {
		return proto.GateRelayAnswer{}, &rpc.Error{Code: "invalid_params", Message: "gate.relay: a method, a path from / and a body within bounds"}
	}
	return relayToSocketDecoded(ctx, socket, host, auth, env, p, decodedPath)
}

func relayToSocketDecoded(ctx context.Context, socket, host string, auth *proto.GateAuth, env map[string]string, p proto.GateRelayParams, decodedPath string) (proto.GateRelayAnswer, error) {
	ctx, cancel := context.WithTimeout(ctx, gateRelayFor)
	defer cancel()
	u := &url.URL{
		Scheme:   "http",
		Host:     host,
		Path:     decodedPath,
		RawQuery: p.Query,
	}
	if strings.ContainsRune(p.Path, '%') {
		u.RawPath = p.Path
	}
	req, err := http.NewRequestWithContext(ctx, p.Method, u.String(), bytes.NewReader(p.Body))
	if err != nil {
		return proto.GateRelayAnswer{}, &rpc.Error{Code: "invalid_params", Message: "gate.relay: " + err.Error()}
	}
	for k, vs := range p.Header {
		switch strings.ToLower(k) {
		case "authorization", "host", "cookie", "proxy-authorization", "connection", "transfer-encoding", "content-length":
			continue
		}
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	req.Header.Set(auth.Header, gateRelayRef.ReplaceAllStringFunc(auth.Value, func(m string) string {
		return env[gateRelayRef.FindStringSubmatch(m)[1]]
	}))
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
		DisableKeepAlives: true,
	}
	defer tr.CloseIdleConnections()
	res, err := (&http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}).Do(req)
	if err != nil {
		// Never the request's headers: the token is among them.
		return proto.GateRelayAnswer{}, &rpc.Error{Code: "unavailable", Message: "gate.relay: " + host + ": the extension is not answering on its socket"}
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, proto.GateRelayMaxBody+1))
	if err != nil {
		return proto.GateRelayAnswer{}, &rpc.Error{Code: "unavailable", Message: "gate.relay: " + host + ": reading its answer: " + err.Error()}
	}
	if len(body) > proto.GateRelayMaxBody {
		return proto.GateRelayAnswer{}, &rpc.Error{Code: "unavailable", Message: "gate.relay: " + host + ": its answer is too long"}
	}
	out := proto.GateRelayAnswer{Status: res.StatusCode, Body: body, Header: map[string][]string{}}
	for _, k := range []string{"Content-Type", "Content-Encoding", "Cache-Control", "Etag", "Last-Modified"} {
		if v := res.Header.Values(k); len(v) > 0 {
			out.Header[k] = v
		}
	}
	return out, nil
}
