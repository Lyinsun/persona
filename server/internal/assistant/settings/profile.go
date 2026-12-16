package settings

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"

	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/assistantwire"
)

// WriteProfile writes the assistant profile with a validator on plain GETs.
// Filtered views and extension reads keep their original response.
func WriteProfile(w http.ResponseWriter, r *http.Request, profile any, extension bool) {
	if extension || !plainProfileGET(r) {
		apierr.WriteJSON(w, profile)
		return
	}

	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(profile); err != nil {
		apierr.Write(w, http.StatusInternalServerError, err)
		return
	}
	sum := sha256.Sum256(body.Bytes())
	tag := `W/"a1-` + hex.EncodeToString(sum[:16]) + `"`
	h := w.Header()
	h.Set("ETag", tag)
	h.Add("Vary", "Accept-Encoding")
	if assistantwire.WeakETagMatches(r.Header.Values("If-None-Match"), tag) {
		h.Del("Content-Length")
		w.WriteHeader(http.StatusNotModified)
		return
	}
	h.Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(body.Bytes())
}

func plainProfileGET(r *http.Request) bool {
	q := r.URL.Query()
	return r.Method == http.MethodGet && (len(q) == 0 || len(q) == 1 && q.Has("manager"))
}

// ZoneWritten preserves a picked timezone during device synchronization. An empty zone changes nothing.
func ZoneWritten(saved string, savedPicked *bool, zone string, picked *bool) string {
	if zone == "" || (picked == nil && savedPicked != nil && *savedPicked) {
		return saved
	}
	return zone
}
