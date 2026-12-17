package api

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

type Identity struct {
	UserID          string
	Roles           []string
	Plan            string
	ClinicalName    string
	ClinicalLicense string
}
type identityKey struct{}

func User(ctx context.Context) Identity { id, _ := ctx.Value(identityKey{}).(Identity); return id }
func WithUser(ctx context.Context, id Identity) context.Context {
	return context.WithValue(ctx, identityKey{}, id)
}
func (id Identity) HasRole(role string) bool {
	return slices.Contains(id.Roles, "ROLE_"+role)
}

type FieldError struct {
	Path string `json:"path"`
	Code string `json:"code"`
}
type Error struct {
	Status  int          `json:"-"`
	Code    string       `json:"code"`
	Message string       `json:"message"`
	Errors  []FieldError `json:"errors"`
	Details any          `json:"details,omitempty"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }
func Failure(status int, code, message string) *Error {
	return &Error{Status: status, Code: code, Message: message, Errors: []FieldError{}}
}
func Invalid(message string) *Error { return Failure(400, "INVALID_REQUEST", message) }

func WriteJSON(w http.ResponseWriter, status int, value any) {
	data, err := json.Marshal(value)
	if err != nil {
		slog.Error("encode response", "errorType", fmt.Sprintf("%T", err))
		WriteError(w, Failure(500, "INTERNAL_ERROR", "No se pudo completar la solicitud."))
		return
	}
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(status)
	if _, err := w.Write(data); err != nil {
		slog.Debug("response write failed", "errorType", fmt.Sprintf("%T", err))
	}
}
func WriteError(w http.ResponseWriter, err error) {
	var failure *Error
	if !errors.As(err, &failure) {
		slog.Error("request failed", "errorType", fmt.Sprintf("%T", err))
		failure = Failure(500, "INTERNAL_ERROR", "No se pudo completar la solicitud.")
	}
	WriteJSON(w, failure.Status, failure)
}

func Public(method, path string) bool {
	return method == "OPTIONS" || method == "GET" && (path == "/api/doctorchart/ping" || path == "/api/doctorchart/health") || method == "POST" && (path == "/internal/webhooks/billing/limits-updated" || path == "/api/doctorchart/internal/webhooks/billing/limits-updated")
}

func clinicalProfileText(encoded string, limit int) string {
	if len(encoded) > base64.RawURLEncoding.EncodedLen(limit) {
		return ""
	}
	value, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || !utf8.Valid(value) {
		return ""
	}
	return strings.Join(strings.Fields(string(value)), " ")
}

func Gateway(secret string, next http.Handler) http.Handler {
	next = WithTimeZone(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Match Spring Security's default headers, including errors.
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-XSS-Protection", "0")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Cache-Control", "no-cache, no-store, max-age=0, must-revalidate")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Expires", "0")
		if Public(r.Method, r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		securityError := func(err error) { w.Header().Set("Content-Type", "application/json;charset=UTF-8"); WriteError(w, err) }
		if JavaBlank(secret) {
			securityError(Failure(503, "AUTHENTICATION_UNAVAILABLE", "La autenticación no está disponible."))
			return
		}
		incoming := r.Header.Get("X-Gateway-Secret")
		if JavaBlank(incoming) {
			securityError(Failure(401, "UNAUTHENTICATED", "Se requiere autenticación."))
			return
		}
		if subtle.ConstantTimeCompare([]byte(incoming), []byte(secret)) != 1 {
			securityError(Failure(403, "FORBIDDEN", "Acceso denegado."))
			return
		}
		if PublicAppointments(r.Method, r.URL.Path) || StaffRoute(r.Method, r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		user := r.Header.Get("X-User-Id")
		if JavaBlank(user) {
			securityError(Failure(401, "UNAUTHENTICATED", "Se requiere autenticación."))
			return
		}
		id := Identity{
			UserID:          JavaTrim(user),
			Plan:            JavaTrim(r.Header.Get("X-User-Plan")),
			ClinicalName:    clinicalProfileText(r.Header.Get("X-Clinical-Author-Name"), 256),
			ClinicalLicense: clinicalProfileText(r.Header.Get("X-Clinical-Author-License"), 80),
		}
		for _, role := range strings.Split(r.Header.Get("X-User-Role"), ",") {
			role = JavaTrim(role)
			if !JavaBlank(role) {
				if !strings.HasPrefix(role, "ROLE_") {
					role = "ROLE_" + role
				}
				id.Roles = append(id.Roles, role)
			}
		}
		if (r.URL.Path == "/api/doctorchart/admin" || strings.HasPrefix(r.URL.Path, "/api/doctorchart/admin/")) && !id.HasRole("SUPER_ADMIN") {
			securityError(Failure(403, "FORBIDDEN", "Acceso denegado."))
			return
		}
		// The gateway resolves DoctorChart's own active, time-bounded benefit.
		// An empty/invalid benefit must never fall back to paid BASIC quotas.
		if !id.HasRole("SUPER_ADMIN") && !DoctorExportRoute(r.Method, r.URL.Path) {
			id.Plan = strings.ToUpper(strings.TrimSpace(id.Plan))
			expires, err := time.Parse(time.RFC3339Nano, r.Header.Get("X-User-Plan-Expires-At"))
			validTier := false
			switch id.Plan {
			case "FREE_TRIAL", "BASIC", "PRO", "UNLIMITED", "ENTERPRISE":
				validTier = true
			}
			if !validTier || err != nil || !expires.After(time.Now()) {
				securityError(Failure(403, "DOCTORCHART_PLAN_REQUIRED", "Tu acceso a DoctorChart no está vigente. Revisá tu suscripción."))
				return
			}
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), identityKey{}, id)))
	})
}

// Dispatch preserves Spring's route errors and implicit OPTIONS responses while
// keeping net/http responsible for route parameters and method-specific handlers.
func Dispatch(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pattern := mux.Handler(r); pattern != "" {
			mux.ServeHTTP(w, r)
			return
		}
		methods := []string{}
		for _, method := range []string{"GET", "HEAD", "POST", "PUT", "DELETE", "PATCH"} {
			probe := new(http.Request)
			*probe = *r
			probe.Method = method
			if _, pattern := mux.Handler(probe); pattern != "" {
				methods = append(methods, method)
			}
		}
		if len(methods) == 0 {
			w.Header().Set("Content-Type", "application/problem+json")
			WriteJSON(w, 404, map[string]any{"detail": "No se encontró el recurso.", "instance": r.URL.Path, "status": 404, "title": "Not Found"})
			return
		}
		if r.Method == "OPTIONS" {
			allow := strings.Join(append(methods, "OPTIONS"), ",")
			if r.Header.Get("Origin") != "" && r.Header.Get("Access-Control-Request-Method") != "" {
				allow = "GET, HEAD, POST, PUT, DELETE, OPTIONS, TRACE, PATCH"
			}
			w.Header().Set("Allow", allow)
			w.WriteHeader(200)
			return
		}
		WriteError(w, Failure(405, "METHOD_NOT_ALLOWED", "La operación no está disponible en esta ruta."))
	})
}

func Decode(w http.ResponseWriter, r *http.Request) (map[string]any, error) {
	r.Body = http.MaxBytesReader(w, r.Body, 26<<20)
	decoder := json.NewDecoder(r.Body)
	decoder.UseNumber()
	var value map[string]any
	if err := decoder.Decode(&value); err != nil || value == nil {
		return nil, Invalid("La solicitud contiene datos inválidos.")
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, Invalid("La solicitud contiene datos inválidos.")
	}
	return value, nil
}

var publicUUID = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$")

func IsUUID(value string) bool { return publicUUID.MatchString(value) }

func NewUUID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	raw[6] = raw[6]&15 | 64
	raw[8] = raw[8]&63 | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", raw[:4], raw[4:6], raw[6:8], raw[8:10], raw[10:]), nil
}

func MustNewUUID() string {
	value, err := NewUUID()
	if err != nil {
		panic("secure random unavailable")
	}
	return value
}

func PublicAppointments(method, p string) bool {
	if !strings.HasPrefix(p, "/api/doctorchart/public/appointments/") {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(p, "/api/doctorchart/public/appointments"), "/")
	if method == "GET" {
		if len(parts) == 4 && parts[1] == "doctors" && publicUUID.MatchString(parts[2]) && parts[3] == "avatar" {
			return true
		}
		return len(parts) == 2 && parts[1] == "doctors" || len(parts) == 3 && parts[1] == "doctors" && publicUUID.MatchString(parts[2]) || len(parts) == 6 && parts[1] == "doctors" && publicUUID.MatchString(parts[2]) && parts[3] == "clinics" && publicUUID.MatchString(parts[4]) && parts[5] == "availability"
	}
	if method != http.MethodPost {
		return false
	}
	switch strings.Join(parts[1:], "/") {
	case "challenge", "access/request", "access/verify", "my-bookings", "my-bookings/change", "my-bookings/logout":
		return true
	}
	return len(parts) == 4 && parts[1] == "doctors" && publicUUID.MatchString(parts[2]) && parts[3] == "bookings"
}

// StaffRoute is a transport allowlist, not authentication. DoctorChart checks
// its local session and per-owner rights; no Supabase identity is forwarded.
func StaffRoute(method, p string) bool {
	const base = "/api/doctorchart/staff/"
	if !strings.HasPrefix(p, base) {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(p, base), "/")
	if len(parts) == 1 {
		if method == "GET" {
			return parts[0] == "session" || parts[0] == "assignments"
		}
		if method == "POST" {
			switch parts[0] {
			case "login", "activate", "invitation", "logout", "password", "recovery-email", "recover-email":
				return true
			}
		}
		return false
	}
	if len(parts) == 3 && method == "POST" && parts[0] == "invitations" && publicUUID.MatchString(parts[1]) && parts[2] == "accept" {
		return true
	}
	if len(parts) < 3 || parts[0] != "owners" || !publicUUID.MatchString(parts[1]) {
		return false
	}
	decimal := func(s string) bool {
		if s == "" || s[0] == '0' || len(s) > 19 {
			return false
		}
		for _, c := range s {
			if c < '0' || c > '9' {
				return false
			}
		}
		return true
	}
	if method == "GET" && len(parts) == 5 && parts[2] == "clinics" && decimal(parts[3]) {
		return parts[4] == "bookings" || parts[4] == "availability" || parts[4] == "booking-form"
	}
	if method == "POST" && len(parts) == 3 && parts[2] == "bookings" {
		return true
	}
	if len(parts) == 5 && parts[2] == "bookings" && decimal(parts[3]) && (method == "PATCH" && parts[4] == "status" || method == "POST" && parts[4] == "reschedule") {
		return true
	}
	if method == "GET" && len(parts) == 3 && parts[2] == "patient-form" {
		return true
	}
	if (method == "GET" || method == "POST") && len(parts) == 3 && parts[2] == "patients" {
		return true
	}
	if method == "POST" && len(parts) == 4 && parts[2] == "patients" && parts[3] == "check-dni" {
		return true
	}
	if (method == "GET" || method == "PUT") && len(parts) == 4 && parts[2] == "patients" && decimal(parts[3]) {
		return true
	}
	if method == "GET" && len(parts) == 5 && parts[2] == "patients" && decimal(parts[3]) && (parts[4] == "prescriptions" || parts[4] == "clinical-summaries") {
		return true
	}
	return method == "GET" && len(parts) == 7 && parts[2] == "patients" && decimal(parts[3]) && (parts[4] == "prescriptions" || parts[4] == "clinical-summaries") && decimal(parts[5]) && parts[6] == "pdf"
}
