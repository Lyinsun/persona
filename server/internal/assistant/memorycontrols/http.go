package memorycontrols

import (
	"context"
	"errors"
	"net/http"
	"os"

	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/assistant/platform"
	"github.com/nwverse/persona/server/internal/assistant/requestrole"
	"github.com/nwverse/persona/server/internal/assistantwire"
)

var errUnavailable = errors.New("memory quality settings are unavailable")

// Host is the narrow part of the assistant that serves and persists memory controls.
type Host interface {
	platform.Routes
	Store() platform.Store
	RunCtx() context.Context
	Logf(string, ...any)
}

// Serve loads the saved controls and registers their owner-only read and write routes.
func Serve(host Host) {
	if err := Load(host.RunCtx(), host.Store()); err != nil {
		host.Logf("memory quality controls: load settings: %v", err)
	}
	serveHTTP(host.Handle, func() Store { return host.Store() })
}

func serveHTTP(handle func(string, http.HandlerFunc), store func() Store) {
	handle(assistantwire.RouteGetMemoryQualitySettings, func(w http.ResponseWriter, r *http.Request) {
		if !requestrole.Full(r) {
			apierr.Write(w, http.StatusForbidden, requestrole.ErrAnswerOnly)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		controls.Lock()
		defer controls.Unlock()
		var settings assistantwire.MemoryQualitySettings
		st := store()
		if st != nil {
			found, err := st.Setting(r.Context(), SettingsKey, &settings)
			if err != nil {
				apierr.Write(w, http.StatusServiceUnavailable, err)
				return
			}
			if found {
				controls.current.Store(&settings)
			} else {
				// Without a saved document the strategies fall back to the legacy environment gates. Report what they
				// resolve so a client echoing this snapshot into a full PUT cannot turn those switches off by accident.
				controls.current.Store(nil)
				settings = legacySettingsFromEnv(os.Getenv)
			}
		} else {
			controls.current.Store(nil)
			settings = legacySettingsFromEnv(os.Getenv)
		}
		apierr.WriteJSON(w, settings)
	})
	handle(assistantwire.RoutePutMemoryQualitySettings, func(w http.ResponseWriter, r *http.Request) {
		if !requestrole.Full(r) {
			apierr.Write(w, http.StatusForbidden, requestrole.ErrAnswerOnly)
			return
		}
		var settings assistantwire.MemoryQualitySettings
		if !apierr.ReadAdminJSON(w, r, &settings) {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if err := save(r.Context(), store(), settings); err != nil {
			apierr.Write(w, http.StatusServiceUnavailable, err)
			return
		}
		apierr.WriteJSON(w, settings)
	})
}
