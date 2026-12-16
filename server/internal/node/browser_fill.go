package node

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/nwverse/persona/server/internal/extension"
	"github.com/nwverse/persona/server/internal/lazyre"
	"github.com/nwverse/persona/server/internal/osproc"
	"github.com/nwverse/persona/server/internal/proto"
)

// Secret fills in the browser (docs/extensions/secret-providers.md "Filling a page in the browser", #20352). The
// manager staged a browser call's values here after the user approved the hand-off card (secret.stage with fill); the
// call carries the ticket, the site the card named and the references (browser.call's secrets). The assistant's script
// runs in ego's Node.js process, which can run anything, so the values never go into it:
//
//   - The script's page.fill(target, {secret}) marks the target and asks this node over a socket of the call's own
//     (browserSecretModeJS). The node fills the field from an ego process with a script of its own (fillScript): the
//     field's document must be of the approved site, and the field an <input> whose type fits the value's kind. A
//     field inside a frame of another origin is filled only when that frame's own origin is on every item's websites
//     (browser_fill_frame.go).
//   - While the call runs, its page and task offer navigation, waits, clicks, plain typing and snapshots only: no
//     page JavaScript, CDP, screenshots or clipboard (browserSecretModeJS).
//   - When it ends, another ego process of the node's empties every field a secret went into and takes the screenshot
//     (clearScript). A clearing that could not finish is done before the conversation's next call, which runs with the
//     same restrictions until it is.
//   - What the call returns, and the conversation's browser results for fillScrubKeep after, has the values, their
//     base64 and their URL encodings replaced (fillMemory). Best effort: a script that transforms a value otherwise, or
//     starts its own process, can still read what a page holds.

const (
	// fillStepTimeout bounds one fill, and a call's clearing, each an ego process of the node's own.
	fillStepTimeout = 20 * time.Second
	// fillScrubKeep is how long a conversation's later browser results stay scrubbed of the values filled in it.
	fillScrubKeep = 30 * time.Minute
	// fillAttr marks a field a secret went into, until a clearing empties it; fillTargetAttr marks the field a script
	// asked for, until the node's fill takes it.
	fillAttr       = "data-persona-fill"
	fillTargetAttr = "data-persona-fill-target"
	// fillMark starts the line a fill's or a clearing's script prints its outcome on.
	fillMark = "@@persona-fill@@"
	// fillRequestMost bounds one line a script sends on the fill socket.
	fillRequestMost = 4 << 10
)

// fillStage is where browser calls take staged fill values: the process's hand-offs (Node.handoffs), as secret.stage
// keeps them; a test may give its own.
var fillStage = func() *secretStage {
	processStageOnce.Do(func() { processStage = newSecretStage() })
	return processStage
}

// stageFill keeps a browser call's values sealed to stage key p.KeyID, for a ticket only takeFill takes. They are
// hidden in that call's browser results and its conversation's later ones (fillMemory), not in everything the process
// sends: a short value (a one-time code, a user name) would garble ordinary output.
func (s *secretStage) stageFill(p proto.SecretStageParams, now time.Time) (any, error) {
	s.mu.Lock()
	k, ok := s.keys[p.KeyID]
	delete(s.keys, p.KeyID) // one use, opened or not
	s.mu.Unlock()
	if !ok || now.After(k.expires) {
		return nil, errors.New("secret.stage: the key is unknown, used or expired: ask for a new one")
	}
	values, err := proto.OpenSecretFill(k.priv, p.KeyID, p.Sealed)
	clear(p.Sealed)
	if err != nil {
		return nil, errors.New("secret.stage: " + err.Error())
	}
	if err := checkFillValues(values); err != nil {
		clearValues(values)
		return nil, err
	}
	ticket, err := randomHex(32)
	if err != nil {
		clearValues(values)
		return nil, err
	}
	expires := now.Add(proto.SecretStageKeep)
	s.mu.Lock()
	s.dropExpired(now)
	if len(s.staged) >= secretStageMost {
		s.mu.Unlock()
		clearValues(values)
		return nil, errors.New("secret.stage: too many hand-offs at once")
	}
	s.staged[ticket] = stagedSecrets{fill: true, values: values, expires: expires}
	s.mu.Unlock()
	time.AfterFunc(proto.SecretStageKeep, func() { s.take(ticket, false) }) // not used in time: gone
	return proto.SecretStageResult{Ticket: ticket, ExpiresAt: expires.UTC()}, nil
}

// takeFill removes a browser call's values staged under ticket and returns them (the caller zeroes them); nil when it
// is unknown, used, expired or an Agent start's (which stays for its start).
func (s *secretStage) takeFill(ticket string) [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.staged[ticket]
	if !ok || !st.fill {
		return nil
	}
	delete(s.staged, ticket)
	if time.Now().After(st.expires) {
		clearValues(st.values)
		return nil
	}
	return st.values
}

func checkFillValues(values [][]byte) error {
	if len(values) == 0 || len(values) > proto.SecretFillMost {
		return fmt.Errorf("secret.stage: 1 to %d values", proto.SecretFillMost)
	}
	for i, v := range values {
		if len(v) == 0 || len(v) > proto.SecretFillValueMost || bytes.IndexByte(v, 0) >= 0 || !utf8.Valid(v) {
			return fmt.Errorf("secret.stage: value %d: text of 1 byte to 16 KB without NUL", i+1)
		}
	}
	return nil
}

func clearValues(values [][]byte) {
	for _, v := range values {
		clear(v)
	}
}

// ---- what the node remembers of a conversation's fills ----

// fillMemory is each conversation's fills on this node (by browser session): the values handed to its calls, hidden in
// its browser results for fillScrubKeep after the last, and whether fields filled by a call may still hold them.
type fillMemory struct {
	mu sync.Mutex
	m  map[string]*sessionFills
}

type sessionFills struct {
	scrub *secretScrubber
	until time.Time
	// unclear: a call's clearing did not finish; the next call clears first and runs restricted until it has.
	unclear bool
	// frames: a call filled inside a frame of another origin; clearings reach into frames too until one finishes.
	frames bool
}

var browserFillMemory = &fillMemory{m: map[string]*sessionFills{}}

// sessionLocked is session's record, nil when it has none or it lapsed (its values dropped). f.mu held.
func (f *fillMemory) sessionLocked(session string, now time.Time) *sessionFills {
	for k, s := range f.m {
		if now.After(s.until) && !s.unclear {
			s.scrub.wipe()
			delete(f.m, k)
		}
	}
	return f.m[session]
}

// remember hides values in session's browser results from now on, for fillScrubKeep.
func (f *fillMemory) remember(session string, values ...[]byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	s := f.sessionLocked(session, now)
	if s == nil {
		s = &sessionFills{scrub: &secretScrubber{}}
		f.m[session] = s
	}
	s.until = now.Add(fillScrubKeep)
	for _, v := range values {
		if len(v) == 0 {
			continue
		}
		s.scrub.add(v)
		for _, enc := range []string{url.QueryEscape(string(v)), url.PathEscape(string(v))} {
			if enc != string(v) {
				s.scrub.add([]byte(enc))
			}
		}
	}
}

// scrubber hides what session's fills handed over; nil when there is nothing to hide.
func (f *fillMemory) scrubber(session string) *secretScrubber {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s := f.sessionLocked(session, time.Now()); s != nil && s.scrub.active() {
		return s.scrub
	}
	return nil
}

func (f *fillMemory) setUnclear(session string, unclear bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s := f.sessionLocked(session, time.Now()); s != nil {
		s.unclear = unclear
	} else if unclear {
		f.m[session] = &sessionFills{scrub: &secretScrubber{}, until: time.Now().Add(fillScrubKeep), unclear: true}
	}
}

func (f *fillMemory) setFrames(session string, frames bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s := f.sessionLocked(session, time.Now()); s != nil {
		s.frames = frames
	}
}

func (f *fillMemory) hasFrames(session string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sessionLocked(session, time.Now())
	return s != nil && s.frames
}

func (f *fillMemory) isUnclear(session string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sessionLocked(session, time.Now())
	return s != nil && s.unclear
}

// wipe zeroes the values a scrubber holds.
func (s *secretScrubber) wipe() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	clearValues(s.values)
	s.values, s.lineIdx, s.rawIdx = nil, nil, nil
}

// scrubText is text with session's handed-over values hidden.
func scrubText(scrub *secretScrubber, text string) string {
	if scrub == nil || text == "" {
		return text
	}
	return string(scrub.bytes([]byte(text)))
}

// ---- one call's fills ----

// browserFill is one browser call's fills: its values by reference, the site they may go to, each item's websites (a
// frame of another origin must be on every list; none from an older manager), and the socket its script asks on.
type browserFill struct {
	bin, session, site, sock string
	items                    []proto.BrowserSecretItem
	frameSites               [][]string
	values                   [][]byte
	ln                       net.Listener
	mu                       sync.Mutex // one fill at a time
	filled                   int
	done                     chan struct{}
}

// fillLabel and fillNonce are what a script's request may name: a page's label, and the mark it put on the field.
var (
	fillLabel = lazyre.New(`^[A-Za-z0-9_-]{1,40}$`)
	fillNonce = lazyre.New(`^f[0-9a-f]{32}$`)
)

// fillSiteOrigin is site as an exact https origin, the only kind a fill goes to; an opt-in test against the real ego
// serves its page over loopback http.
var fillSiteOrigin = extension.ParseBrowserOrigin

// startBrowserFill takes the call's staged values and opens its socket in dir.
func startBrowserFill(bin, dir, session string, sec proto.BrowserSecretFill) (*browserFill, error) {
	site, err := fillSiteOrigin(sec.Site)
	if err != nil || site != sec.Site {
		return nil, errors.New("browser.call: secrets need the approved site as an exact https origin")
	}
	if len(sec.Items) == 0 || len(sec.Items) > proto.SecretFillMost {
		return nil, fmt.Errorf("browser.call: secrets take 1 to %d references", proto.SecretFillMost)
	}
	for _, it := range sec.Items {
		if _, ok := extension.ReferenceScheme(it.Ref); !ok {
			return nil, errors.New("browser.call: a secret item is not a reference")
		}
	}
	if n := len(sec.FrameWebsites); n != 0 && n != len(sec.Items) {
		return nil, errors.New("browser.call: secrets need one list of frame websites per reference")
	}
	values := fillStage().takeFill(sec.Ticket)
	if values == nil {
		return nil, &fillGone{}
	}
	if len(values) != len(sec.Items) {
		clearValues(values)
		return nil, errors.New("browser.call: the staged values do not match the call's references")
	}
	sock := filepath.Join(dir, "fill.sock")
	if len(sock) > 100 { // a Unix socket's path is at most 104 bytes on macOS
		short, err := os.MkdirTemp("/tmp", "pf-")
		if err != nil {
			clearValues(values)
			return nil, err
		}
		sock = filepath.Join(short, "s")
	}
	ln, err := osproc.Listen("unix", sock)
	if err != nil {
		clearValues(values)
		return nil, fmt.Errorf("browser.call: open the fill socket: %w", err)
	}
	f := &browserFill{bin: bin, session: session, site: site, sock: sock, items: sec.Items, frameSites: sec.FrameWebsites, values: values,
		ln: ln, done: make(chan struct{})}
	browserFillMemory.remember(session, values...) // handed over: hidden from now on, the call's own output included
	return f, nil
}

// fillGone: the ticket is unknown, used or expired.
type fillGone struct{}

func (*fillGone) Error() string {
	return "the values approved for this call are no longer here (approved more than two minutes ago, or used): run it again"
}

// serve answers the script's requests until stop.
func (f *browserFill) serve(ctx context.Context) {
	defer close(f.done)
	for {
		conn, err := f.ln.Accept()
		if err != nil {
			return
		}
		go f.answer(ctx, conn)
	}
}

// fillRequest is one line a script sends: fill the field it marked (nonce) on page label with ref's value, as the
// current one-time code when otp. With frame, the mark is on the element of a frame of another origin, and the field
// is the one focused inside it (fillInFrame).
type fillRequest struct {
	Label string `json:"label"`
	Nonce string `json:"nonce"`
	Ref   string `json:"ref"`
	OTP   bool   `json:"otp"`
	Frame bool   `json:"frame"`
}

// fillReply is the node's answer: never a value.
type fillReply struct {
	OK    bool   `json:"ok,omitempty"`
	Code  string `json:"code,omitempty"`
	Error string `json:"error,omitempty"`
}

func (f *browserFill) answer(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(fillStepTimeout + 5*time.Second))
	line, err := bufio.NewReader(io.LimitReader(conn, fillRequestMost)).ReadBytes('\n')
	var reply fillReply
	var req fillRequest
	switch {
	case err != nil:
		reply = fillReply{Code: "bad_request", Error: "the fill request did not arrive whole"}
	case json.Unmarshal(line, &req) != nil:
		reply = fillReply{Code: "bad_request", Error: "the fill request does not read"}
	default:
		reply = f.fill(ctx, req)
	}
	out, _ := json.Marshal(reply)
	_, _ = conn.Write(append(out, '\n'))
}

// fill fills one field, one at a time.
func (f *browserFill) fill(ctx context.Context, req fillRequest) fillReply {
	if !fillLabel.MatchString(req.Label) || !fillNonce.MatchString(req.Nonce) {
		return fillReply{Code: "bad_request", Error: "adopt the page first, then fill it"}
	}
	i := slices.IndexFunc(f.items, func(it proto.BrowserSecretItem) bool { return it.Ref == req.Ref })
	if i < 0 {
		return fillReply{Code: "not_approved", Error: "this reference was not approved for this call: write it as a string literal in the script"}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	kind := f.items[i].Kind
	value := f.values[i]
	otp := req.OTP || kind == proto.SecretKindOTP // a one-time password's secret is never filled as it is
	if otp {
		code, err := currentCode(value, time.Now())
		if err != nil {
			return fillReply{Code: "not_otp", Error: err.Error()}
		}
		value = []byte(code)
		browserFillMemory.remember(f.session, value)
		defer clear(value)
	}
	types := fillTypes(kind, otp)
	cctx, cancel := context.WithTimeout(ctx, fillStepTimeout)
	defer cancel()
	var outcome map[string]any
	var err error
	if req.Frame {
		outcome, err = f.fillInFrame(cctx, req, value, types)
	} else {
		script := fillScript(f.session, req.Label, req.Nonce, f.site, value, types)
		defer clear(script)
		outcome, err = runFillScript(cctx, f.bin, script)
	}
	if err != nil {
		return fillReply{Code: "failed", Error: "the browser could not fill the field"}
	}
	if ok, _ := outcome["ok"].(bool); ok {
		f.filled++
		return fillReply{OK: true}
	}
	code, _ := outcome["error"].(string)
	return fillReply{Code: code, Error: fillRefusal(code, outcome, f.site, types)}
}

// fillTypes are the input types a value of kind may go into.
func fillTypes(kind proto.SecretKind, otp bool) []string {
	switch {
	case otp:
		return []string{"text", "tel", "number", "password"}
	case kind == proto.SecretKindText:
		return []string{"text", "email", "tel"}
	}
	return []string{"password"} // a password, or a kind the provider did not say
}

// fillRefusal is a refused fill in words for the model: never a value.
func fillRefusal(code string, outcome map[string]any, site string, types []string) string {
	switch code {
	case "site":
		origin, _ := outcome["origin"].(string)
		return fmt.Sprintf("the field is on %s, not on %s, the site the user approved: nothing was filled", clipText(origin, 200), site)
	case "element":
		tag, _ := outcome["tag"].(string)
		if tag == "" {
			tag = "element"
		}
		got := "<" + clipText(tag, 40)
		if t, _ := outcome["type"].(string); t != "" {
			got += fmt.Sprintf(" type=%q", clipText(t, 40))
		}
		return "after focusing that target, focus was on a " + got + ">, not an <input>: target the <input> itself (for example input[type=password]) and try again"
	case "type":
		got, _ := outcome["type"].(string)
		return fmt.Sprintf("this value goes only into a field of type %s, not %q", strings.Join(types, ", "), clipText(got, 40))
	case "disabled":
		return "the field is disabled or read-only"
	case "gone":
		return "the field is gone (the page changed): take a new snapshot and try again"
	case "short":
		return "the field did not take the whole value (it may limit its length); it was emptied"
	case "none":
		return "that target could not be focused"
	case "frame":
		return "the field is inside a frame Persona cannot reach from the page (a frame of another site, or a frame inside one): nothing was filled"
	case "frame_site":
		origin, _ := outcome["origin"].(string)
		return fmt.Sprintf("the field is inside a frame on %s, which is not on the websites saved for every item of this call: nothing was filled",
			clipText(origin, 200))
	}
	return "the browser could not fill the field"
}

// stop closes the socket, waits for its requests and zeroes the values.
func (f *browserFill) stop() {
	_ = f.ln.Close()
	<-f.done
	f.mu.Lock() // a fill in progress finishes first
	clearValues(f.values)
	f.mu.Unlock()
	if dir := filepath.Dir(f.sock); strings.HasPrefix(filepath.Base(dir), "pf-") {
		_ = os.RemoveAll(dir)
	}
}

func (f *browserFill) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.filled
}

// secretModeJS is the call's restricted page with fills through its socket (browserSecretModeJS), for browserScript;
// with no references, only the restrictions (an earlier call's fields not cleared yet). frames: the manager sent the
// items' websites, so a field inside a frame of another origin is asked of the node instead of refused at once.
func secretModeJS(sock string, refs []string, frames bool) string {
	if refs == nil {
		refs = []string{}
	}
	b, _ := json.Marshal(refs)
	return "const __personaSecret = __personaSecretModeInit(" + jsString(sock) + ", " + string(b) + ", " + strconv.FormatBool(frames) + ");\n"
}

// runFillScript runs one of the node's own scripts (a fill or a clearing) in ego, and reads the outcome it printed.
// Its output is never handed on: it may hold what the page said.
func runFillScript(ctx context.Context, bin string, script []byte) (map[string]any, error) {
	cmd := exec.CommandContext(ctx, bin, "nodejs")
	cmd.Stdin = bytes.NewReader(script) // not in the process list, no length limit
	cmd.Dir = os.TempDir()
	out := osproc.NewBoundedOutput(16<<10, 64<<10)
	cmd.Stdout, cmd.Stderr = out, out
	runErr := cmd.Run()
	text := out.String()
	i := strings.LastIndex(text, fillMark)
	if i < 0 {
		if runErr != nil {
			return nil, runErr
		}
		return nil, errors.New("no outcome")
	}
	line, _, _ := strings.Cut(text[i+len(fillMark):], "\n")
	var outcome map[string]any
	if err := json.Unmarshal([]byte(line), &outcome); err != nil {
		return nil, err
	}
	return outcome, nil
}

// clearFills empties every field a secret went into, in the session's pages (their open shadow roots and frames of the
// same origin included, and every frame the page's session reaches when a fill went into a frame of another origin),
// and takes the screenshot to shot when there is one: the end of a call that filled, or before the next call when
// that did not finish. The count of fields it emptied, and whether every page could be read.
func clearFills(ctx context.Context, bin, session, shot string) (int, error) {
	frames := browserFillMemory.hasFrames(session)
	cctx, cancel := context.WithTimeout(ctx, fillStepTimeout)
	defer cancel()
	outcome, err := runFillScript(cctx, bin, []byte(clearScript(session, shot, frames)))
	if err != nil {
		return 0, errors.New("the browser did not answer")
	}
	cleared, _ := outcome["cleared"].(float64)
	if failed, _ := outcome["failed"].(float64); failed > 0 {
		return int(cleared), fmt.Errorf("%d page(s) could not be read", int(failed))
	}
	if frames {
		browserFillMemory.setFrames(session, false)
	}
	return int(cleared), nil
}

// utf16Len is how long s is to the page's JavaScript.
func utf16Len(b []byte) int { return len(utf16.Encode([]rune(string(b)))) }

// fillScript fills value into the field marked nonce on page label of session, when its document is of site and it is
// an <input> of one of types; it prints {ok} or {error: code, …} after fillMark. The value is only in this script, on
// the process's stdin; the caller zeroes it.
func fillScript(session, label, nonce, site string, value []byte, types []string) []byte {
	typesJSON, _ := json.Marshal(types)
	var b bytes.Buffer
	b.WriteString("const __mark = " + jsString(fillMark) + ";\n")
	b.WriteString("const __say = (o) => console.log(__mark + JSON.stringify(o));\n")
	b.WriteString("const __in = { nonce: " + jsString(nonce) + ", site: " + jsString(site) + ", types: " + string(typesJSON) +
		", attr: " + jsString(fillAttr) + ", targetAttr: " + jsString(fillTargetAttr) + " };\n")
	b.WriteString("try {\n")
	b.WriteString("  const task = await taskSpace(" + jsString(session) + ");\n")
	b.WriteString("  const page = task.page(" + jsString(label) + ");\n")
	b.WriteString(`  const where = await page.evaluate((a) => {
    const find = (` + fillFindJS + `);
    const el = find(document, a.targetAttr, a.nonce);
    if (!el) return { code: "gone" };
    const refuse = (o) => { el.removeAttribute(a.targetAttr); return o; };
    let origin = "", top = "";
    try { origin = el.ownerDocument.location.origin; top = location.origin; } catch (e) {}
    if (origin !== a.site || top !== a.site) return refuse({ code: "site", origin: origin !== a.site ? origin : top });
    if (el.tagName !== "INPUT") return refuse({ code: "element", tag: String(el.tagName), type: String(el.getAttribute("type") || "") });
    const type = String(el.getAttribute("type") || "text").toLowerCase();
    if (!a.types.includes(type)) return refuse({ code: "type", type });
    if (el.disabled || el.readOnly) return refuse({ code: "disabled" });
    return { code: "ok" };
  }, __in);
  if (!where || where.code !== "ok") {
    __say({ error: where && where.code || "gone", origin: where && where.origin, tag: where && where.tag, type: where && where.type });
  } else {
    const __value = `)
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(string(value)) // a JSON string is a JavaScript string literal; Encode adds a newline
	b.WriteString(`    await page.fill("[" + __in.targetAttr + "=\"" + __in.nonce + "\"]", __value);
    const done = await page.evaluate((a) => {
      const find = (` + fillFindJS + `);
      const el = find(document, a.targetAttr, a.nonce);
      if (!el) return { code: "gone" };
      el.removeAttribute(a.targetAttr);
      el.setAttribute(a.attr, "1");
      let focused = el.ownerDocument.activeElement;
      while (focused && focused.shadowRoot && focused.shadowRoot.activeElement) focused = focused.shadowRoot.activeElement;
      if (focused && focused !== el && "value" in focused) focused.setAttribute(a.attr, "1");
      return { code: el.value.length === a.n ? "ok" : "short" };
    }, Object.assign({ n: `)
	fmt.Fprintf(&b, "%d", utf16Len(value))
	b.WriteString(` }, __in));
    __say(done && done.code === "ok" ? { ok: true } : { error: done && done.code || "gone" });
  }
} catch (e) {
  __say({ error: "failed" });
}
`)
	return b.Bytes()
}

// fillFindJS finds the element marked attr=nonce in a document, its open shadow roots or its frames of the same site
// (page JavaScript).
const fillFindJS = `function find(doc, attr, nonce) {
  const el = doc.querySelector("[" + attr + "=\"" + nonce + "\"]");
  if (el) return el;
  for (const host of doc.querySelectorAll("*")) {
    if (host.shadowRoot) { const x = find(host.shadowRoot, attr, nonce); if (x) return x; }
  }
  for (const f of doc.querySelectorAll("iframe,frame")) {
    let inner = null;
    try { inner = f.contentDocument; } catch (e) {}
    if (inner) { const x = find(inner, attr, nonce); if (x) return x; }
  }
  return null;
}`

// fillEmptyJS empties the fields marked attr in a document, its open shadow roots and its frames of the same origin, and counts them (page
// JavaScript).
const fillEmptyJS = `function empty(doc, attr) {
  let n = 0;
  for (const el of doc.querySelectorAll("[" + attr + "]")) {
    try {
      const view = el.ownerDocument.defaultView;
      const proto = el.tagName === "TEXTAREA" ? view.HTMLTextAreaElement.prototype : view.HTMLInputElement.prototype;
      Object.getOwnPropertyDescriptor(proto, "value").set.call(el, "");
      el.dispatchEvent(new view.Event("input", { bubbles: true }));
      el.dispatchEvent(new view.Event("change", { bubbles: true }));
    } catch (e) {
      try { el.value = ""; } catch (e2) {}
    }
    el.removeAttribute(attr);
    n++;
  }
  for (const host of doc.querySelectorAll("*")) if (host.shadowRoot) n += empty(host.shadowRoot, attr);
  for (const f of doc.querySelectorAll("iframe,frame")) {
    let inner = null;
    try { inner = f.contentDocument; } catch (e) {}
    if (inner) n += empty(inner, attr);
  }
  return n;
}`

// clearScript empties the fields marked fillAttr in every page of session's task space and, with frames, in every
// frame each page's session reaches (frameClearJS); with shot, it takes p1's screenshot after. It prints {cleared,
// failed} after fillMark.
func clearScript(session, shot string, frames bool) string {
	var b strings.Builder
	b.WriteString("const __mark = " + jsString(fillMark) + ";\n")
	b.WriteString("let cleared = 0, failed = 0;\n")
	b.WriteString("try {\n")
	b.WriteString("  const task = await taskSpace(" + jsString(session) + ");\n")
	b.WriteString(`  let pages = [];
  try { pages = await task.pages(); } catch (e) { failed++; }
  for (const p of pages) {
    try {
      cleared += await p.evaluate((attr) => {
        const empty = (` + fillEmptyJS + `);
        return empty(document, attr);
      }, ` + jsString(fillAttr) + `);
    } catch (e) { failed++; }
`)
	if frames {
		b.WriteString(frameClearJS)
	}
	b.WriteString("  }\n")
	if shot != "" {
		b.WriteString("  try { await task.page(\"p1\").screenshot({ path: " + jsString(shot) + " }); } catch (e) {}\n")
	}
	b.WriteString("} catch (e) { failed++; }\n")
	b.WriteString("console.log(__mark + JSON.stringify({ cleared, failed }));\n")
	return b.String()
}
