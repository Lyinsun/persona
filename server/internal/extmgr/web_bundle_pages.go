package extmgr

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/buswire"
	"github.com/nwverse/persona/server/internal/extension"
	"github.com/nwverse/persona/server/internal/extwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/rpc"
)

func (h *Manager) webBundleManagerID() string {
	return cmp.Or(h.opts.ManagerID, assistantwire.AssistantID)
}

func (h *Manager) webBundleRoutes(api *http.ServeMux) {
	for _, pattern := range extwire.Routes {
		if op := extwire.WebBundleRoute(pattern); op != "" {
			api.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
				switch op {
				case extwire.WebBundleServe, extwire.WebBundleInvoke:
					h.webBundleRuntime(w, r, op)
				default:
					h.webBundleOwner(w, r, op)
				}
			})
		}
	}
}

func (h *Manager) webBundleOwner(w http.ResponseWriter, r *http.Request, op extwire.WebBundleOperation) {
	w.Header().Set("Cache-Control", "no-store")
	p := extwire.WebBundleOwnerCommand{Proof: r.Header.Get(extwire.HeaderWebBundleOwnerProof)}
	if p.Proof == "" {
		writeExtensionResponseError(w, r, http.StatusForbidden, extwire.CodeWebBundleOwner, i18n.Err("web-bundle.owner_required"))
		return
	}
	if h.opts.Hub == nil || h.extensions == nil {
		writeWebBundleError(w, r, errBusOffline)
		return
	}
	var run func(context.Context, extwire.WebBundleReviewRun) extwire.WebBundleReviewResult
	var reviewErr error
	var out extwire.WebBundleOwnerReply
	lang := h.requestLang(r)
	ctx := i18n.With(r.Context(), lang)
	if op == extwire.WebBundleReview {
		// For review the Hub forwards only the validated selector, if any.
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&p.Reviewer); err != io.EOF && (err != nil || p.Reviewer == nil || dec.Decode(new(any)) != io.EOF) {
			writeExtensionResponseError(w, r, http.StatusBadRequest, extwire.CodeWebBundleInvalidReviewer, i18n.Err("web-bundle.invalid_request"))
			return
		}
		// Model resolution can open a credential. Finish it before taking
		// the registry operation lock that fences the sealed activation.
		if h.opts.WebBundleReviewer != nil {
			p.MachineID, run, reviewErr = h.opts.WebBundleReviewer(ctx, p.Reviewer)
			p.RunOnManager = p.MachineID == ""
		}
	}
	err := h.extensions.reg.WithWebBundleExtension(r.PathValue("id"), func(ext *extension.Extension) error {
		if ext != nil {
			p.Current = ext.WebBundleReviewSnapshot(h.webBundleManagerID(), r.PathValue("page"), h.verifiedProvenance(ctx, ext.Record))
		}
		if p.Current != nil && op == extwire.WebBundleReview {
			if reviewErr != nil {
				return reviewErr
			}
			if run == nil {
				return &rpc.Error{Code: string(extwire.ReviewUnavailable), Message: "the isolated reviewer is unavailable"}
			}
		}
		var err error
		out, err = buswire.Call(r.Context(), h.opts.Hub, extwire.WebBundleOwnerMethod, p)
		if err == nil && p.Current != nil {
			out.Status.ExtensionName = ext.L10n.Name(lang, ext.Full.Name)
			for _, item := range ext.Full.WebBundleItems() {
				if item.ID == r.PathValue("page") {
					out.Status.PageTitle = ext.L10n.UITitle(lang, item.ID, item.Title)
					break
				}
			}
		}
		return err
	})
	if err != nil {
		writeWebBundleError(w, r, err)
		return
	}
	if out.RevokedGrant != "" {
		h.webBundleUses.cancel(out.RevokedGrant)
	}
	if out.Run != nil && run != nil {
		go h.runWebBundleReview(*out.Run, run)
	}
	if op == extwire.WebBundleQuery && h.opts.WebBundleReviewOptions != nil {
		out.Status.ReviewOptions = h.opts.WebBundleReviewOptions(ctx)
	}
	out.Status.RiskReport = webBundleRiskReport(out.Status, lang)
	if op == extwire.WebBundleReview && out.Status.ReviewJobID != "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
	}
	writeJSON(w, out.Status)
}

func writeWebBundleError(w http.ResponseWriter, r *http.Request, err error) {
	var re *rpc.Error
	if errors.As(err, &re) {
		switch re.Code {
		case extwire.CodeWebBundleInvalidReviewer:
			writeExtensionResponseError(w, r, http.StatusBadRequest, re.Code, i18n.Err("web-bundle.invalid_request"))
			return
		case string(extwire.ReviewUnavailable):
			writeExtensionResponseError(w, r, http.StatusServiceUnavailable, re.Code, i18n.Err("web-bundle.review_unavailable"))
			return
		case extwire.CodeWebBundleOwner:
			writeExtensionResponseError(w, r, http.StatusForbidden, re.Code, i18n.Err("web-bundle.owner_required"))
			return
		case extwire.CodeWebBundleNotFound:
			writeExtensionResponseError(w, r, http.StatusNotFound, re.Code, i18n.Err("web-bundle.not_found"))
			return
		case extwire.CodeWebBundleStale:
			writeExtensionResponseError(w, r, http.StatusConflict, re.Code, i18n.Err("web-bundle.stale"))
			return
		case extwire.CodeWebBundleNeedsPass:
			writeExtensionResponseError(w, r, http.StatusConflict, re.Code, i18n.Err("web-bundle.needs_pass"))
			return
		}
	}
	writeExtensionResponseError(w, r, http.StatusServiceUnavailable, "web_bundle_unavailable", i18n.Err("web-bundle.unavailable"))
}

func webBundleRiskReport(status extwire.WebBundleStatus, l i18n.Lang) string {
	if status.ReviewJobID != "" {
		return i18n.T(l, "web-bundle.reviewing")
	}
	if status.Receipt == nil {
		return i18n.T(l, "web-bundle.unreviewed")
	}
	if status.Receipt.Failure != "" {
		return i18n.T(l, "web-bundle."+string(status.Receipt.Failure))
	}
	return status.Receipt.Summary
}

func (h *Manager) runWebBundleReview(run extwire.WebBundleReviewRun, review func(context.Context, extwire.WebBundleReviewRun) extwire.WebBundleReviewResult) {
	result := review(h.ctx, run)
	finishCtx, finish := context.WithTimeout(context.WithoutCancel(h.ctx), 5*time.Second)
	defer finish()
	binding := run.Job.Binding
	err := h.extensions.reg.WithWebBundleExtension(string(binding.Identity.ExtensionID), func(ext *extension.Extension) error {
		if !ext.MatchesWebBundle(binding.Identity, binding.Digest, run.Snapshot.SourceRevision) {
			return nil // The sealed activation has already been replaced.
		}
		_, err := buswire.Call(finishCtx, h.opts.Hub, extwire.WebBundleFinishMethod, extwire.WebBundleReviewCompletion{Binding: binding, Result: result})
		return err
	})
	var re *rpc.Error
	if err != nil && (!errors.As(err, &re) || re.Code != extwire.CodeWebBundleStale && re.Code != extwire.CodeWebBundleNotFound) {
		h.logf("custom Web review %s could not record a receipt: %v", run.Job.Binding.JobID, err)
	}
}
