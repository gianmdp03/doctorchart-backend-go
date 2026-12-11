package googlemeet

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/syntah/doctorchart-backend-go/internal/api"
)

// Routes registers the doctor-facing Google Meet integration endpoints.
// Passing a nil Service registers disabled fallback routes so the UI receives a clean state.
func Routes(mux *http.ServeMux, s *Service) {
	wrap := func(fn func(http.ResponseWriter, *http.Request, string) error) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			identity := api.User(r.Context())
			if identity.UserID == "" {
				api.WriteError(w, api.Failure(401, "UNAUTHENTICATED", "Se requiere autenticación."))
				return
			}
			if !identity.HasRole("COMPANY") && !identity.HasRole("SUPER_ADMIN") {
				api.WriteError(w, api.Failure(403, "FORBIDDEN", "Acceso denegado."))
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
			defer cancel()
			if err := fn(w, r.WithContext(ctx), identity.UserID); err != nil {
				api.WriteError(w, err)
			}
		}
	}

	mux.HandleFunc("GET /api/doctorchart/integrations/google", wrap(func(w http.ResponseWriter, r *http.Request, user string) error {
		if s == nil {
			api.WriteJSON(w, http.StatusOK, Status{Configured: false, Connected: false, Status: StatusDisconnected})
			return nil
		}
		status, err := s.GetStatus(r.Context(), user)
		if err != nil {
			return err
		}
		api.WriteJSON(w, http.StatusOK, status)
		return nil
	}))

	mux.HandleFunc("POST /api/doctorchart/integrations/google/start", wrap(func(w http.ResponseWriter, r *http.Request, user string) error {
		if s == nil {
			return api.Failure(503, "GOOGLE_MEET_NOT_CONFIGURED", "La integración con Google Meet no está configurada en este entorno.")
		}
		r.Body = http.MaxBytesReader(w, r.Body, 2048)
		origin := strings.TrimSpace(r.Header.Get("Origin"))
		if r.ContentLength != 0 {
			body, err := api.Decode(w, r)
			if err != nil {
				return err
			}
			if err := api.Only(body, "origin"); err != nil {
				return err
			}
			if raw, ok := body["origin"].(string); ok && strings.TrimSpace(raw) != "" {
				origin = strings.TrimSpace(raw)
			}
		}
		authURL, err := s.Start(r.Context(), user, origin)
		if err != nil {
			return err
		}
		api.WriteJSON(w, http.StatusOK, map[string]string{"authUrl": authURL})
		return nil
	}))

	mux.HandleFunc("POST /api/doctorchart/integrations/google/callback", wrap(func(w http.ResponseWriter, r *http.Request, user string) error {
		if s == nil {
			return api.Failure(503, "GOOGLE_MEET_NOT_CONFIGURED", "La integración con Google Meet no está configurada en este entorno.")
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		body, err := api.Decode(w, r)
		if err != nil {
			return err
		}
		if err := api.Only(body, "code", "state"); err != nil {
			return err
		}
		code, _ := body["code"].(string)
		state, _ := body["state"].(string)
		status, err := s.Callback(r.Context(), user, code, state)
		if err != nil {
			return err
		}
		api.WriteJSON(w, http.StatusOK, status)
		return nil
	}))

	mux.HandleFunc("DELETE /api/doctorchart/integrations/google", wrap(func(w http.ResponseWriter, r *http.Request, user string) error {
		if s == nil {
			return api.Failure(503, "GOOGLE_MEET_NOT_CONFIGURED", "La integración con Google Meet no está configurada en este entorno.")
		}
		status, err := s.Disconnect(r.Context(), user)
		if err != nil {
			return err
		}
		api.WriteJSON(w, http.StatusOK, status)
		return nil
	}))

	mux.HandleFunc("POST /api/doctorchart/bookings/{id}/meeting/retry", wrap(func(w http.ResponseWriter, r *http.Request, user string) error {
		if s == nil {
			return api.Failure(503, "GOOGLE_MEET_NOT_CONFIGURED", "La integración con Google Meet no está configurada en este entorno.")
		}
		rawID := r.PathValue("id")
		bookingID, err := strconv.ParseInt(rawID, 10, 64)
		if err != nil || bookingID <= 0 || strconv.FormatInt(bookingID, 10) != rawID {
			return api.Invalid("El identificador del turno no es válido.")
		}
		meeting, err := s.RetryBookingMeeting(r.Context(), user, bookingID)
		if err != nil {
			return err
		}
		api.WriteJSON(w, http.StatusOK, meeting)
		return nil
	}))
}
