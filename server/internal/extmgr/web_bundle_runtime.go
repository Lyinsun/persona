package extmgr

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"runtime"
	"slices"
	"strconv"
	"time"

	"github.com/nwverse/persona/sdk/go/wire"
	"github.com/nwverse/persona/server/internal/buswire"
	"github.com/nwverse/persona/server/internal/extension"
	"github.com/nwverse/persona/server/internal/extwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/rpc"
)

const webBundleActionWindow = 10 * time.Second

func (h *Manager) webBundleRuntime(w http.ResponseWriter, r *http.Request, op extwire.WebBundleOperation) {
	w.Header().Set("Cache-Control", "no-store")
	proof := r.Header.Get(extwire.HeaderWebBundleOwnerProof)
	if proof == "" {
		writeWebBundleError(w, r, &rpc.Error{Code: extwire.CodeWebBundleOwner})
		return
	}
	if h.opts.Hub == nil || h.extensions == nil {
		writeWebBundleError(w, r, errBusOffline)
		return
	}
	var request extwire.WebBundleActionRequest
	invoke := op == extwire.WebBundleInvoke
	if invoke && !readWebBundleAction(w, r, &request) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), uiTimeout)
	defer cancel()
	reply, err := buswire.Call(ctx, h.opts.Hub, extwire.WebBundleOwnerMethod, extwire.WebBundleOwnerCommand{Proof: proof})
	if err != nil {
		writeWebBundleError(w, r, err)
		return
	}
	use := reply.Use
	if use == nil || string(use.Identity.ExtensionID) != r.PathValue("id") || string(use.Identity.PageID) != r.PathValue("page") ||
		invoke && request.WebBundleInstance != use.WebBundleInstance ||
		!invoke && string(use.Digest) != r.URL.Query().Get("digest") {
		writeWebBundleError(w, r, webBundleStale())
		return
	}
	lease, p, err := h.openWebBundleUse(ctx, *use)
	if err != nil {
		writeWebBundleError(w, r, err)
		return
	}
	defer lease.Close()
	bundle := p.ActiveWebBundle(r.PathValue("page"))
	if invoke {
		h.webBundleAction(w, r, request, p, bundle, lease)
		return
	}
	encoded, err := bundle.Payload(use.WebBundleInstance).Encode()
	if err != nil {
		writeExtensionResponseError(w, r, http.StatusInternalServerError, "web_bundle_payload_too_large", i18n.Err("extension-source.package_too_big"))
		return
	}
	if err := lease.Check(); err != nil {
		writeWebBundleError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(encoded)
}

func webBundleStale() error { return &rpc.Error{Code: extwire.CodeWebBundleStale} }

func readWebBundleAction(w http.ResponseWriter, r *http.Request, in *extwire.WebBundleActionRequest) bool {
	body := http.MaxBytesReader(w, r.Body, extwire.WebBundleActionBytesMost)
	defer body.Close()
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if dec.Decode(in) != nil || dec.Decode(new(any)) != io.EOF || !in.Digest.Valid() ||
		in.PageRevision == "" || in.ActivationID == "" || in.GrantID == "" {
		writeExtensionResponseError(w, r, http.StatusBadRequest, "web_bundle_invalid_action", i18n.Err("web-bundle.invalid_request"))
		return false
	}
	if !in.UserGesture {
		writeExtensionResponseError(w, r, http.StatusForbidden, "web_bundle_gesture_required", i18n.Err("web-bundle.gesture_required"))
		return false
	}
	return true
}

func (h *Manager) webBundleAction(w http.ResponseWriter, r *http.Request, in extwire.WebBundleActionRequest,
	p *extension.Extension, bundle *extension.WebBundleSnapshot, lease *WebBundleLease) {
	action := r.PathValue("action")
	meta, allowed := bundle.Action(action)
	if bundle.Tier() != wire.WebBundleTierPrivileged || !allowed {
		writeExtensionResponseError(w, r, http.StatusForbidden, "web_bundle_action_forbidden", i18n.Err("web-bundle.action_forbidden"))
		return
	}
	if (meta.Confirm || meta.Destructive) && !in.Confirmed {
		writeExtensionResponseError(w, r, http.StatusForbidden, "web_bundle_confirmation_required", i18n.Err("web-bundle.confirmation_required"))
		return
	}
	id, page := p.Record.ID, r.PathValue("page")
	hp := h.extensions.runtimeAt(id)
	if hp == nil || hp.proc == nil || !hp.recordUpdatedAt.Equal(p.Record.UpdatedAt) {
		writeWebBundleError(w, r, errNoExtension)
		return
	}
	if !hp.webBundleActions.allow(page) {
		w.Header().Set("Retry-After", strconv.Itoa(int(webBundleActionWindow/time.Second)))
		writeExtensionResponseError(w, r, http.StatusTooManyRequests, "web_bundle_action_rate_limited", i18n.Err("web-bundle.action_rate_limited"))
		return
	}
	if !p.WebBundleBackendMatches(bundle, runtime.GOOS+"-"+runtime.GOARCH) {
		writeWebBundleError(w, r, webBundleStale())
		return
	}
	if err := lease.Check(); err != nil {
		writeWebBundleError(w, r, err)
		return
	}
	var result struct {
		Toast string `json:"toast"`
		View  struct {
			State extwire.WebBundlePageState `json:"state"`
		} `json:"view"`
	}
	items := p.Manifest.WebBundleItems()
	item := items[slices.IndexFunc(items, func(u extension.UIItem) bool { return u.ID == page })]
	slot, _ := extension.Slot(item.Placement)
	params := extension.UIParams{Contribution: page, Action: action, Values: in.Payload, Placement: item.Placement, Size: slot.Size,
		UIVersion: extension.UIVersion, Platform: cmp.Or(requestUIPlatform(r, ""), wire.PlatformWeb),
		ViewerDeviceID: viewerDeviceID(r.Context()), Locale: string(h.requestLang(r))}
	if err := hp.proc.Call(lease.Context(), extwire.MethodUIAction, params, &result); err != nil {
		if lease.Context().Err() != nil {
			writeWebBundleError(w, r, webBundleStale())
			return
		}
		writeExtensionResponseError(w, r, http.StatusBadGateway, "web_bundle_action_failed", i18n.Err("web-bundle.action_failed"))
		return
	}
	reply := extwire.WebBundleActionResponse{Toast: result.Toast, State: result.View.State}
	encoded, _ := json.Marshal(reply)
	if len(encoded) > extwire.WebBundleActionBytesMost {
		writeExtensionResponseError(w, r, http.StatusBadGateway, "web_bundle_action_failed", i18n.Err("web-bundle.action_failed"))
		return
	}
	writeJSON(w, reply)
}
