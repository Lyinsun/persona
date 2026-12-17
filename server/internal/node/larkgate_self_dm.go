package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/voicelint"
	"mvdan.cc/sh/v3/syntax"
)

const larkSelfDMVerifyTimeout = 2 * time.Second

type larkSelfDMChat struct {
	ChatType string
}

type larkSelfDMChatMembers struct {
	Users     []string
	Bots      int
	UserTotal int
	BotTotal  int
	HasMore   bool
	Truncated bool
}

type larkSelfDMVerifier interface {
	SelfOpenID(ctx context.Context) (string, error)
	GetChat(ctx context.Context, chatID string) (larkSelfDMChat, error)
	ListChatMembers(ctx context.Context, chatID string) (larkSelfDMChatMembers, error)
	GetMessageChatID(ctx context.Context, messageID string) (string, error)
}

var larkSelfDMNewVerifier = func(_ *Node, cfg proto.AssistantLark) larkSelfDMVerifier {
	return &cliLarkSelfDMVerifier{cfg: cfg}
}

func (n *Node) tryAutoApproveLarkSelfDM(
	ctx context.Context,
	snap assistantLarkSnapshot,
	effectivePolicy proto.CommandGatePolicy,
	liveRuleCheck func(proto.AssistantLark) bool,
	session, mode, origin, command string,
	confirmWrites, hasGatewayTier2 bool,
	v larkVerdict,
	ask, covered, bypassed []larkCall,
) (larkCheckOutcome, bool) {
	if snap.invalid || snap.digest == "" {
		return larkCheckOutcome{}, false
	}
	if !n.verifyStandaloneLarkSelfDM(ctx, snap, effectivePolicy.AllowlistOverridesConfirmRules, liveRuleCheck, mode, origin, command, confirmWrites, hasGatewayTier2, v, ask, covered, bypassed) {
		return larkCheckOutcome{}, false
	}
	c := v.calls[0]
	if !n.grantBoundGateCalls(snap, session, []larkCall{c}, proto.LarkLetThrough{Kind: proto.LarkThroughBypass}) {
		return larkCheckOutcome{}, false
	}
	return larkCheckOutcome{
		decision:   "allow",
		reason:     "Verified 1:1 Lark self-DM is auto-approved by settings.",
		reasonCode: "lark_self_dm_auto_approve",
	}, true
}

func (n *Node) verifyStandaloneLarkSelfDM(
	ctx context.Context,
	snap assistantLarkSnapshot,
	allowOverrideConfirm bool,
	liveRuleCheck func(proto.AssistantLark) bool,
	mode, origin, command string,
	confirmWrites, hasGatewayTier2 bool,
	v larkVerdict,
	ask, covered, bypassed []larkCall,
) bool {
	cfg := snap.cfg
	if snap.invalid || snap.digest == "" || !cfg.LarkSelfDMAutoApprove || confirmWrites || origin == originInbox || mode == proto.ModePlan || hasGatewayTier2 {
		return false
	}
	if !commandHasStaticShellAST(command) {
		return false
	}
	// Classification can omit harmless commands; self-DM approval requires one standalone call.
	tree, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil || len(tree.Stmts) != 1 {
		return false
	}
	stmt := tree.Stmts[0]
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || stmt.Background || stmt.Coprocess || stmt.Negated || len(stmt.Redirs) != 0 || len(call.Assigns) != 0 {
		return false
	}
	if v.deny != "" || v.other || v.unparsed || v.unknown || v.unsure || v.dynamic || v.executableEnv || len(v.unread) > 0 {
		return false
	}
	if len(v.calls) != 1 || len(ask) != 1 || len(covered) != 0 || len(bypassed) != 0 {
		return false
	}
	c := v.calls[0]
	if !c.CLI && (c.Gate < 0 || c.Gate >= len(cfg.Gates) || !isFeishuCommandGate(cfg.Gates[c.Gate])) {
		return false
	}
	if larkDecision(cfg, c) == "deny" || larkHasAnyConnectorDeny(cfg, c) || (!allowOverrideConfirm && larkHasProtectedConnectorConfirm(cfg, c)) || larkCallHasVoiceHardBlocks(cfg, c) {
		return false
	}
	if c.unverified || c.queryUnknown || c.dataInQuery || c.fileBody || c.opaqueBody || c.relFile {
		return false
	}
	text, ok := extractLarkMessageText(c)
	if !ok || strings.TrimSpace(text) == "" {
		return false
	}
	if len(voicelint.LintMessage(text, voicelint.WithHardBlocksOnly()).HardBlocks) > 0 {
		return false
	}
	if !n.verifyLarkSelfDM(ctx, cfg, c) {
		return false
	}
	// Re-check live setting and config snapshot after the up-to-2s external verification so
	// any concurrent policy tightening, rule change, routing change, or invalidation fails closed.
	if n != nil {
		liveSnap := n.assistantLarkSnapshot(ctx)
		if liveSnap.invalid || liveSnap.gen != snap.gen || liveSnap.digest == "" || liveSnap.digest != snap.digest {
			return false
		}
		cur := liveSnap.cfg
		if !cur.LarkSelfDMAutoApprove || larkHasAnyConnectorDeny(cur, c) {
			return false
		}
		if allowOverrideConfirm && !cur.Policy.AllowlistOverridesConfirmRules {
			return false
		}
		if liveRuleCheck != nil && !liveRuleCheck(cur) {
			return false
		}
	}
	return true
}

func (n *Node) verifyLarkSelfDM(ctx context.Context, cfg proto.AssistantLark, c larkCall) bool {
	// Self-DM auto-approval verifies authenticated identity, chat type, and membership through
	// cfg.CLI (lark-cli). HTTP gates carry independent upstream credentials and accounts that
	// cannot be cryptographically bound to the CLI profile, so fail closed for non-CLI calls.
	if !c.CLI {
		return false
	}
	kind, targetChatID, targetMsgID, ok := extractLarkSelfDMTarget(c)
	if !ok {
		return false
	}
	verifyCtx, cancel := context.WithTimeout(ctx, larkSelfDMVerifyTimeout)
	defer cancel()

	verifier := larkSelfDMNewVerifier(n, cfg)
	if verifier == nil {
		return false
	}

	// Step 1: Resolve authoritative authenticated user open_id.
	selfOpenID, err := verifier.SelfOpenID(verifyCtx)
	if err != nil || !validLarkOpenID(selfOpenID) {
		return false
	}
	if kind == "reply" {
		if targetMsgID == "" {
			return false
		}
		readCall := larkCall{CLI: true, Gate: -1, Method: http.MethodGet, Path: "/open-apis/im/v1/messages/" + targetMsgID, Risk: "read"}
		if larkDecision(cfg, readCall) != "allow" || larkHasAnyConnectorDeny(cfg, readCall) || larkDeletionCall(readCall) {
			return false
		}
		msgChatID, err := verifier.GetMessageChatID(verifyCtx, targetMsgID)
		if err != nil || !safeGatePathID(msgChatID) || !strings.HasPrefix(msgChatID, "oc_") {
			return false
		}
		if targetChatID != "" && msgChatID != targetChatID {
			return false
		}
		targetChatID = msgChatID
	}
	if !safeGatePathID(targetChatID) || !strings.HasPrefix(targetChatID, "oc_") {
		return false
	}
	chatReadCall := larkCall{CLI: true, Gate: -1, Method: http.MethodGet, Path: "/open-apis/im/v1/chats/" + targetChatID, Risk: "read"}
	if larkDecision(cfg, chatReadCall) != "allow" || larkHasAnyConnectorDeny(cfg, chatReadCall) || larkDeletionCall(chatReadCall) {
		return false
	}

	// Step 2: Verify the target chat is strictly p2p.
	chat, err := verifier.GetChat(verifyCtx, targetChatID)
	if err != nil || chat.ChatType != "p2p" {
		return false
	}

	// Step 3: Verify the p2p chat has zero bots and exactly one user matching selfOpenID.
	members, err := verifier.ListChatMembers(verifyCtx, targetChatID)
	if err != nil || members.HasMore || members.Truncated {
		return false
	}
	if members.Bots != 0 || members.BotTotal != 0 {
		return false
	}
	if len(members.Users) != 1 || (members.UserTotal > 0 && members.UserTotal != 1) {
		return false
	}
	return members.Users[0] == selfOpenID
}

func extractLarkSelfDMTarget(c larkCall) (kind, chatID, messageID string, ok bool) {
	if c.CLI {
		if !hasExplicitLarkCLIUserActor(c.Args) {
			return "", "", "", false
		}
		switch c.Path {
		case "/im/+messages-send":
			if flagValue(c.Args, "--open-id") != "" || flagValue(c.Args, "--user-id") != "" || flagValue(c.Args, "--email") != "" || flagValue(c.Args, "--union-id") != "" {
				return "", "", "", false
			}
			cid := flagValue(c.Args, "--chat-id")
			if cid != "" && safeGatePathID(cid) && strings.HasPrefix(cid, "oc_") {
				return "send", cid, "", true
			}
			return "", "", "", false
		case "/im/+messages-reply":
			mid := flagValue(c.Args, "--message-id")
			if !safeGatePathID(mid) || !strings.HasPrefix(mid, "om_") {
				return "", "", "", false
			}
			return "reply", "", mid, true
		}
		if c.Method == "POST" {
			return extractOpenAPIMessageTarget(c.Path, c.Query, c.Body)
		}
		return "", "", "", false
	}
	if c.Method == "POST" && strings.Trim(c.Path, "/") == "open-apis/im/v1/messages" {
		return extractOpenAPIMessageTarget("/"+strings.Trim(c.Path, "/"), c.Query, c.Body)
	}
	k, cid, mid := larkMessageTarget(c)
	switch k {
	case "send":
		if safeGatePathID(cid) && strings.HasPrefix(cid, "oc_") {
			return "send", cid, "", true
		}
	case "reply":
		if safeGatePathID(mid) {
			return "reply", cid, mid, true
		}
	}
	return "", "", "", false
}

func extractOpenAPIMessageTarget(cleanPath, query, body string) (kind, chatID, messageID string, ok bool) {
	if cleanPath == "/open-apis/im/v1/messages" {
		q, err := url.ParseQuery(query)
		if err != nil {
			return "", "", "", false
		}
		var payload struct {
			ReceiveID string `json:"receive_id"`
		}
		if json.Unmarshal([]byte(body), &payload) != nil || payload.ReceiveID == "" {
			return "", "", "", false
		}
		if q.Get("receive_id_type") == "chat_id" && safeGatePathID(payload.ReceiveID) && strings.HasPrefix(payload.ReceiveID, "oc_") {
			return "send", payload.ReceiveID, "", true
		}
		return "", "", "", false
	}
	if strings.HasPrefix(cleanPath, "/open-apis/im/v1/messages/") && strings.HasSuffix(cleanPath, "/reply") {
		rest := strings.TrimPrefix(cleanPath, "/open-apis/im/v1/messages/")
		mid := strings.TrimSuffix(rest, "/reply")
		if !strings.Contains(mid, "/") && safeGatePathID(mid) && strings.HasPrefix(mid, "om_") {
			return "reply", "", mid, true
		}
	}
	return "", "", "", false
}

func hasExplicitLarkCLIUserActor(args []string) bool {
	if flagValue(args, "--as") != "user" {
		return false
	}
	count := 0
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "--as" || strings.HasPrefix(a, "--as=") {
			count++
		}
	}
	return count == 1
}

func extractLarkMessageText(c larkCall) (string, bool) {
	if c.CLI {
		return extractLarkCLIMessageText(c)
	}
	return extractLarkHTTPMessageText(c)
}

func extractLarkHTTPMessageText(c larkCall) (string, bool) {
	if kind, _, _ := larkMessageTarget(c); kind != "" || isLarkThreadMessagePath(c) {
		if _, text, ok := editableTextFields(c.Body); ok && strings.TrimSpace(text) != "" {
			return text, true
		}
		if text, ok := extractWrappedContentText(c.Body); ok {
			return text, true
		}
	}
	cleanPath := "/" + strings.Trim(c.Path, "/")
	if c.Method == "POST" && isOpenAPIMessagePath(cleanPath) {
		return extractOpenAPITextContent(c.Body)
	}
	return "", false
}

func isLarkThreadMessagePath(c larkCall) bool {
	if !strings.EqualFold(c.Method, "POST") {
		return false
	}
	parts := strings.Split(strings.Trim(c.Path, "/"), "/")
	return len(parts) == 3 && parts[0] == "threads" && safeGatePathID(parts[1]) && (parts[2] == "messages" || parts[2] == "replies")
}

// extractWrappedContentText extracts message text from HTTP bodies carrying a "content" field
// as either a JSON-encoded string (e.g. {"content":"{\"text\":\"hi\"}"}) or a nested object
// (e.g. {"content":{"text":"hi"}}).
func extractWrappedContentText(body string) (string, bool) {
	if !inspectableJSONObject([]byte(body)) {
		return "", false
	}
	var payload struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal([]byte(body), &payload) != nil || len(payload.Content) == 0 {
		return "", false
	}
	var asStr string
	if json.Unmarshal(payload.Content, &asStr) == nil {
		trimmed := strings.TrimSpace(asStr)
		if trimmed == "" {
			return "", false
		}
		if strings.HasPrefix(trimmed, "{") {
			if _, text, ok := editableTextFields(trimmed); ok && strings.TrimSpace(text) != "" {
				return text, true
			}
			return "", false
		}
		return trimmed, true
	}
	if _, text, ok := editableTextFields(string(payload.Content)); ok && strings.TrimSpace(text) != "" {
		return text, true
	}
	return "", false
}

func extractLarkCLIMessageText(c larkCall) (string, bool) {
	switch c.Path {
	case "/im/+messages-send", "/im/+messages-reply":
		return extractLarkCLIShortcutText(c.Args)
	}
	if c.Method == "POST" && isOpenAPIMessagePath(c.Path) {
		return extractOpenAPITextContent(c.Body)
	}
	return "", false
}

func isOpenAPIMessagePath(cleanPath string) bool {
	if cleanPath == "/open-apis/im/v1/messages" {
		return true
	}
	if strings.HasPrefix(cleanPath, "/open-apis/im/v1/messages/") && strings.HasSuffix(cleanPath, "/reply") {
		rest := strings.TrimPrefix(cleanPath, "/open-apis/im/v1/messages/")
		mid := strings.TrimSuffix(rest, "/reply")
		return !strings.Contains(mid, "/") && safeGatePathID(mid) && strings.HasPrefix(mid, "om_")
	}
	return false
}

func extractOpenAPITextContent(body string) (string, bool) {
	if !inspectableJSONObject([]byte(body)) {
		return "", false
	}
	var payload struct {
		MsgType string          `json:"msg_type"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal([]byte(body), &payload) != nil {
		return "", false
	}
	if payload.MsgType != "text" || len(payload.Content) == 0 {
		return "", false
	}
	var contentJSON string
	if json.Unmarshal(payload.Content, &contentJSON) != nil {
		return "", false
	}
	_, text, ok := editableTextFields(contentJSON)
	if !ok || strings.TrimSpace(text) == "" {
		return "", false
	}
	return text, true
}

func extractLarkCLIShortcutText(args []string) (string, bool) {
	var bodyFlag string
	bodyCount := 0
	for _, a := range args {
		if a == "--" {
			break
		}
		if !strings.HasPrefix(a, "-") {
			continue
		}
		key, _, _ := strings.Cut(a, "=")
		switch key {
		case "--card", "--post", "--image", "--image-key", "--file", "--file-key",
			"--audio", "--video", "--media", "--sticker", "--share-chat", "--share-user",
			"--interactive", "--data", "--body":
			return "", false
		case "--text", "--markdown", "--content":
			bodyFlag = key
			bodyCount++
		}
	}
	if bodyCount != 1 {
		return "", false
	}
	if msgType := flagValue(args, "--msg-type"); msgType != "" && msgType != "text" && msgType != "markdown" {
		return "", false
	}
	val := flagValue(args, bodyFlag)
	if strings.TrimSpace(val) == "" || strings.HasPrefix(val, "@") {
		return "", false
	}
	if bodyFlag == "--content" && strings.HasPrefix(strings.TrimSpace(val), "{") {
		_, text, ok := editableTextFields(val)
		if !ok || strings.TrimSpace(text) == "" {
			return "", false
		}
		return text, true
	}
	return val, true
}

func validLarkOpenID(id string) bool {
	if !strings.HasPrefix(id, "ou_") || len(id) < 4 || len(id) > 128 || strings.TrimSpace(id) != id {
		return false
	}
	for i := 3; i < len(id); i++ {
		ch := id[i]
		if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '_' || ch == '-') {
			return false
		}
	}
	return true
}

type cliLarkSelfDMVerifier struct {
	cfg proto.AssistantLark
}

func (v *cliLarkSelfDMVerifier) runCLI(ctx context.Context, args ...string) ([]byte, error) {
	bin := "lark-cli"
	if v.cfg.CLI != nil && v.cfg.CLI.Bin != "" {
		bin = v.cfg.CLI.Bin
	}
	if !filepath.IsAbs(bin) {
		p, err := exec.LookPath(bin)
		if err != nil {
			return nil, err
		}
		bin = p
	}
	cli := v.cfg.CLI
	if cli == nil {
		cli = &proto.LarkCLI{}
	}
	fullArgs := append(larkCLIProfile(cli), args...)
	cmd := exec.CommandContext(ctx, bin, fullArgs...)
	cmd.Env = larkCLIEnv(bin)
	return cmd.Output()
}

func (v *cliLarkSelfDMVerifier) SelfOpenID(ctx context.Context) (string, error) {
	out, err := v.runCLI(ctx, "auth", "status", "--json")
	if err != nil {
		return "", err
	}
	var w struct {
		Identities struct {
			User struct {
				Status           string `json:"status"`
				Available        *bool  `json:"available"`
				OpenID           string `json:"openId"`
				OpenIDSnake      string `json:"open_id"`
				TokenStatus      string `json:"tokenStatus"`
				TokenStatusSnake string `json:"token_status"`
				RefreshExpiresAt string `json:"refreshExpiresAt"`
				RefreshExpSnake  string `json:"refresh_expires_at"`
			} `json:"user"`
		} `json:"identities"`
		User struct {
			Status           string `json:"status"`
			Available        *bool  `json:"available"`
			OpenID           string `json:"openId"`
			OpenIDSnake      string `json:"open_id"`
			TokenStatus      string `json:"tokenStatus"`
			TokenStatusSnake string `json:"token_status"`
			RefreshExpiresAt string `json:"refreshExpiresAt"`
			RefreshExpSnake  string `json:"refresh_expires_at"`
		} `json:"user"`
	}
	if err := json.Unmarshal(out, &w); err != nil {
		return "", err
	}
	u := w.Identities.User
	if u.Status == "" && u.TokenStatus == "" && u.TokenStatusSnake == "" && u.OpenID == "" && u.OpenIDSnake == "" {
		u = w.User
	}
	if u.Available != nil && !*u.Available {
		return "", errors.New("user identity unavailable")
	}
	status := strings.NewReplacer("-", "_", " ", "_").Replace(strings.ToLower(strings.TrimSpace(u.Status)))
	tok := strings.ToLower(strings.TrimSpace(u.TokenStatus))
	if tok == "" {
		tok = strings.ToLower(strings.TrimSpace(u.TokenStatusSnake))
	}
	if strings.Contains(tok, "expired") || strings.Contains(tok, "invalid") || strings.Contains(tok, "revoked") ||
		strings.Contains(status, "expired") || strings.Contains(status, "invalid") || strings.Contains(status, "revoked") {
		return "", errors.New("user token expired or revoked")
	}
	if status != "" {
		switch status {
		case "ready", "ok", "authenticated", "needs_refresh", "refresh_needed":
		default:
			return "", errors.New("user identity not ready")
		}
	} else if !strings.Contains(tok, "valid") && !strings.Contains(tok, "ready") {
		return "", errors.New("user identity status unknown")
	}
	refreshStr := u.RefreshExpiresAt
	if refreshStr == "" {
		refreshStr = u.RefreshExpSnake
	}
	if refreshStr != "" {
		if t, err := time.Parse(time.RFC3339Nano, refreshStr); err == nil && !t.After(time.Now()) {
			return "", errors.New("user refresh token expired")
		}
	}
	openID := u.OpenID
	if openID == "" {
		openID = u.OpenIDSnake
	}
	if !validLarkOpenID(openID) {
		return "", errors.New("invalid self open_id")
	}
	return openID, nil
}

func (v *cliLarkSelfDMVerifier) GetChat(ctx context.Context, chatID string) (larkSelfDMChat, error) {
	out, err := v.runCLI(ctx, "im", "chats", "get", "--chat-id="+chatID, "--as", "user", "--format", "json")
	if err != nil {
		return larkSelfDMChat{}, err
	}
	return decodeLarkSelfDMChat(out)
}

func decodeLarkSelfDMChat(out []byte) (larkSelfDMChat, error) {
	var chat struct {
		ChatType string `json:"chat_type"`
		ChatMode string `json:"chat_mode"`
		External *bool  `json:"external"`
	}
	if err := decodeLarkCLIEnvelope(out, &chat); err != nil {
		return larkSelfDMChat{}, err
	}
	if chat.External != nil && *chat.External {
		return larkSelfDMChat{}, errors.New("external chat is not a self-DM")
	}
	chatType := strings.TrimSpace(chat.ChatType)
	if chatType == "" {
		chatType = strings.TrimSpace(chat.ChatMode)
	}
	return larkSelfDMChat{ChatType: chatType}, nil
}

func (v *cliLarkSelfDMVerifier) ListChatMembers(ctx context.Context, chatID string) (larkSelfDMChatMembers, error) {
	out, err := v.runCLI(ctx, "im", "+chat-members-list", "--chat-id", chatID, "--member-id-type", "open_id", "--page-all", "--page-limit", "10", "--page-delay", "0", "--as", "user", "--format", "json")
	if err != nil {
		return larkSelfDMChatMembers{}, err
	}
	return decodeLarkSelfDMChatMembers(out, chatID)
}

func decodeLarkSelfDMChatMembers(out []byte, chatID string) (larkSelfDMChatMembers, error) {
	type rawMember struct {
		MemberID string `json:"member_id"`
		OpenID   string `json:"open_id"`
	}
	var raw struct {
		ChatID      string       `json:"chat_id"`
		Users       *[]rawMember `json:"users"`
		Bots        *[]rawMember `json:"bots"`
		UserTotal   *int         `json:"user_total"`
		BotTotal    *int         `json:"bot_total"`
		Truncations []any        `json:"truncations"`
		HasMore     bool         `json:"has_more"`
	}
	if err := decodeLarkCLIEnvelope(out, &raw); err != nil {
		return larkSelfDMChatMembers{}, err
	}
	// Require explicit user membership AND explicit bot presence metadata (bots list or bot_total)
	// so omitted bot fields never default to zero and masquerade as proven zero-bot chats.
	if raw.Users == nil || (raw.Bots == nil && raw.BotTotal == nil) {
		return larkSelfDMChatMembers{}, errors.New("incomplete users/bots metadata in chat members")
	}
	if raw.ChatID != "" && raw.ChatID != chatID {
		return larkSelfDMChatMembers{}, errors.New("chat_id mismatch")
	}
	var users []string
	for _, m := range *raw.Users {
		oid := m.MemberID
		if !validLarkOpenID(oid) {
			oid = m.OpenID
		}
		if !validLarkOpenID(oid) {
			return larkSelfDMChatMembers{}, errors.New("invalid member open_id")
		}
		users = append(users, oid)
	}
	bots := 0
	if raw.Bots != nil {
		bots = len(*raw.Bots)
	}
	userTotal := 0
	if raw.UserTotal != nil {
		userTotal = *raw.UserTotal
	}
	botTotal := 0
	if raw.BotTotal != nil {
		botTotal = *raw.BotTotal
	}
	return larkSelfDMChatMembers{
		Users:     users,
		Bots:      bots,
		UserTotal: userTotal,
		BotTotal:  botTotal,
		HasMore:   raw.HasMore,
		Truncated: len(raw.Truncations) > 0,
	}, nil
}

func (v *cliLarkSelfDMVerifier) GetMessageChatID(ctx context.Context, messageID string) (string, error) {
	out, err := v.runCLI(ctx, "api", "GET", "/open-apis/im/v1/messages/"+messageID)
	if err != nil {
		return "", err
	}
	return decodeLarkSelfDMMessageChatID(out, messageID)
}

func decodeLarkSelfDMMessageChatID(out []byte, messageID string) (string, error) {
	if !validateStrictJSONNoDuplicateKeys(out) {
		return "", errors.New("invalid or duplicate-key lark-cli JSON")
	}
	root, ok := decodeStrictJSONObject(string(out))
	if !ok || root == nil {
		return "", errors.New("invalid lark-cli JSON object")
	}
	if okRaw, exists := root["ok"]; exists && strings.TrimSpace(string(okRaw)) != "null" {
		var okVal bool
		if err := json.Unmarshal(okRaw, &okVal); err != nil || !okVal {
			return "", errors.New("lark-cli returned ok=false")
		}
	}
	if codeRaw, exists := root["code"]; exists {
		code := strings.Trim(strings.TrimSpace(string(codeRaw)), `"`)
		if code != "" && code != "null" && code != "0" {
			return "", errors.New("lark-cli returned error code")
		}
	}
	if errRaw, exists := root["error"]; exists && strings.TrimSpace(string(errRaw)) != "null" {
		return "", errors.New("lark-cli returned error payload")
	}
	payload := root
	if dataRaw, exists := root["data"]; exists {
		if strings.TrimSpace(string(dataRaw)) == "null" {
			return "", errors.New("null data envelope in lark-cli JSON")
		}
		// Reject ambiguous envelopes that carry any resource or chat ownership field outside data.
		for _, k := range []string{"items", "message", "message_id", "messageId", "id", "chat_id", "chatId", "conversation_id", "conversationId", "feed_id", "feedId", "chat", "conversation"} {
			if _, has := root[k]; has {
				return "", errors.New("ambiguous outer fields alongside data envelope")
			}
		}
		sub, subOK := decodeStrictJSONObject(string(dataRaw))
		if !subOK || sub == nil {
			return "", errors.New("invalid data object in lark-cli JSON")
		}
		payload = sub
	}
	itemsRaw, hasItems := payload["items"]
	if hasItems && strings.TrimSpace(string(itemsRaw)) == "null" {
		hasItems = false
	}
	msgRaw, hasMessage := payload["message"]
	if hasMessage && strings.TrimSpace(string(msgRaw)) == "null" {
		hasMessage = false
	}
	if hasItems && hasMessage {
		return "", errors.New("ambiguous response containing both items and message")
	}
	// Reject ambiguous sibling resource/chat ownership fields directly on payload/data alongside items or message.
	if hasItems || hasMessage {
		for _, k := range []string{"chat_id", "chatId", "conversation_id", "conversationId", "feed_id", "feedId", "message_id", "messageId", "id", "chat", "conversation"} {
			if _, has := payload[k]; has {
				return "", errors.New("ambiguous sibling ownership field alongside items/message")
			}
		}
	}
	decodeStrictNonNullString := func(raw json.RawMessage) (string, bool) {
		if strings.TrimSpace(string(raw)) == "null" {
			return "", false
		}
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return "", false
		}
		return strings.TrimSpace(s), true
	}
	decodeStrictMsgObj := func(raw json.RawMessage) (mid, cid string, err error) {
		obj, objOK := decodeStrictJSONObject(string(raw))
		if !objOK || obj == nil {
			return "", "", errors.New("invalid message object")
		}
		midRaw, hasMID := obj["message_id"]
		if !hasMID {
			return "", "", errors.New("message_id missing")
		}
		var okStr bool
		if mid, okStr = decodeStrictNonNullString(midRaw); !okStr {
			return "", "", errors.New("non-string or null message_id")
		}
		// Reject any present null, non-string, or conflicting message ID alias on the message object.
		for _, k := range []string{"messageId", "id"} {
			if aliasRaw, exists := obj[k]; exists {
				alias, okAlias := decodeStrictNonNullString(aliasRaw)
				if !okAlias || alias != mid {
					return "", "", errors.New("conflicting, null, or non-string message id alias")
				}
			}
		}
		cidRaw, hasCID := obj["chat_id"]
		if !hasCID {
			return "", "", errors.New("chat_id missing")
		}
		if cid, okStr = decodeStrictNonNullString(cidRaw); !okStr {
			return "", "", errors.New("non-string or null chat_id")
		}
		// Reject any present null, non-string, or conflicting chat/conversation/feed ID alias on the message object.
		for _, k := range []string{"chatId", "conversation_id", "conversationId", "feed_id", "feedId"} {
			if aliasRaw, exists := obj[k]; exists {
				alias, okAlias := decodeStrictNonNullString(aliasRaw)
				if !okAlias || alias != cid {
					return "", "", errors.New("conflicting, null, or non-string chat id alias")
				}
			}
		}
		for _, nested := range []string{"chat", "conversation"} {
			if nRaw, exists := obj[nested]; exists {
				if strings.TrimSpace(string(nRaw)) == "null" {
					return "", "", errors.New("null nested chat object")
				}
				sub, subOK := decodeStrictJSONObject(string(nRaw))
				if !subOK || sub == nil {
					return "", "", errors.New("invalid nested chat object")
				}
				if idRaw, hasID := sub["id"]; hasID {
					alias, okAlias := decodeStrictNonNullString(idRaw)
					if !okAlias || alias != cid {
						return "", "", errors.New("conflicting, null, or non-string nested chat id")
					}
				}
			}
		}
		return mid, cid, nil
	}
	if hasItems {
		var rawItems []json.RawMessage
		if err := json.Unmarshal(itemsRaw, &rawItems); err != nil || len(rawItems) == 0 {
			return "", errors.New("invalid or empty items array")
		}
		var matched string
		for _, rawItem := range rawItems {
			mid, cid, err := decodeStrictMsgObj(rawItem)
			if err != nil {
				return "", err
			}
			if mid != messageID {
				continue
			}
			if cid == "" {
				return "", errors.New("empty chat_id for message")
			}
			if matched != "" && matched != cid {
				return "", errors.New("conflicting chat_ids for message")
			}
			matched = cid
		}
		if matched == "" {
			return "", errors.New("message_id not found in items")
		}
		return matched, nil
	}
	if hasMessage {
		mid, cid, err := decodeStrictMsgObj(msgRaw)
		if err != nil {
			return "", err
		}
		if mid != messageID || cid == "" {
			return "", errors.New("message_id mismatch or chat_id missing")
		}
		return cid, nil
	}
	return "", errors.New("message chat_id missing")
}

func decodeLarkCLIEnvelope(out []byte, dst any) error {
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("invalid lark-cli JSON")
	}
	var env struct {
		OK    *bool           `json:"ok"`
		Code  json.RawMessage `json:"code"`
		Error json.RawMessage `json:"error"`
		Data  json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return err
	}
	if env.OK != nil && !*env.OK {
		return errors.New("lark-cli returned ok=false")
	}
	code := strings.Trim(strings.TrimSpace(string(env.Code)), `"`)
	if code != "" && code != "null" && code != "0" {
		return errors.New("lark-cli returned error code")
	}
	if len(bytes.TrimSpace(env.Error)) > 0 && string(bytes.TrimSpace(env.Error)) != "null" {
		return errors.New("lark-cli returned error payload")
	}
	payload := trimmed
	if len(bytes.TrimSpace(env.Data)) > 0 && string(bytes.TrimSpace(env.Data)) != "null" {
		payload = env.Data
	}
	return json.Unmarshal(payload, dst)
}
