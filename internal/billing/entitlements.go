package billing

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var ErrEntitlementsUnavailable = errors.New("effective entitlements unavailable")

type Snapshot struct {
	PlanPolicy          *PlanPolicy `json:"planPolicy,omitempty"`
	SecretaryManagement *bool       `json:"secretaryManagement,omitempty"`
	OnlineBooking       *bool       `json:"onlineBooking,omitempty"`
	OwnerID             string      `json:"ownerId"`
	Module              string      `json:"module"`
	Revision            string      `json:"revision"`
	IssuedAt            time.Time   `json:"issuedAt"`
	ValidUntil          time.Time   `json:"validUntil"`
	CoverageExpiresAt   *time.Time  `json:"coverageExpiresAt"`
	ClinicManagement    bool        `json:"clinicManagement"`
	MaxClinics          *int64      `json:"max_clinics"`
	generation          int64
	grace               bool
}

type PlanPolicy struct {
	AppointmentsEnabled     bool  `json:"appointmentsEnabled"`
	MaxAppointments         int64 `json:"maxAppointments"`
	TeleconsultationEnabled bool  `json:"teleconsultationEnabled"`
	MaxSecretaries          int64 `json:"maxSecretaries"`
}

func (s Snapshot) AllowsAppointments() bool {
	return s.PlanPolicy == nil || s.PlanPolicy.AppointmentsEnabled
}

func (s Snapshot) AllowsTeleconsultation() bool {
	return s.AllowsAppointments() && (s.PlanPolicy == nil || s.PlanPolicy.TeleconsultationEnabled)
}

const entitlementGraceWindow = 15 * time.Minute

// Memory holds only signed, bounded leases. PostgreSQL fences invalidation
// across instances and requests already in flight. Restart means empty cache.
type Entitlements struct {
	v4            bool
	v3            bool
	v2            bool
	pool          *pgxpool.Pool
	base, secret  string
	signingSecret string
	client        *http.Client
	mu            sync.Mutex
	cache         map[string]Snapshot
	refreshing    map[string]bool
	lifecycle     context.Context
	now           func() time.Time
}

func NewEntitlements(pool *pgxpool.Pool, base, secret string) *Entitlements {
	return &Entitlements{pool: pool, base: strings.TrimRight(base, "/"), secret: secret,
		client:     &http.Client{Timeout: 4 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		cache:      map[string]Snapshot{},
		refreshing: map[string]bool{},
		lifecycle:  context.Background(),
		now:        time.Now}
}

// WithLifecycle bounds background entitlement refreshes to the process context.
func (e *Entitlements) WithLifecycle(ctx context.Context) *Entitlements {
	if ctx != nil {
		e.lifecycle = ctx
	}
	return e
}

func (s Snapshot) valid(owner string, now time.Time) bool {
	if s.OwnerID != owner || s.Module != "DOCTORCHART" || len(s.Revision) != 64 || s.IssuedAt.After(now) || !s.ValidUntil.After(now) || s.ValidUntil.After(s.IssuedAt.Add(time.Minute)) {
		return false
	}
	if _, err := hex.DecodeString(s.Revision); err != nil {
		return false
	}
	if s.OnlineBooking != nil && *s.OnlineBooking && !s.ClinicManagement {
		return false
	}
	if p := s.PlanPolicy; p != nil {
		if p.MaxAppointments < -1 || p.MaxAppointments > math.MaxInt32 || p.MaxSecretaries < -1 || p.MaxSecretaries > math.MaxInt32 {
			return false
		}
		if !s.ClinicManagement && *p != (PlanPolicy{}) {
			return false
		}
	}
	if s.ClinicManagement {
		return s.CoverageExpiresAt != nil && !s.ValidUntil.After(*s.CoverageExpiresAt) && s.CoverageExpiresAt.After(now) && s.MaxClinics != nil && *s.MaxClinics >= -1 && *s.MaxClinics <= math.MaxInt32
	}
	return s.MaxClinics == nil
}

func (e *Entitlements) Resolve(ctx context.Context, owner string) (Snapshot, error) {
	return e.resolve(ctx, owner, 0)
}

const capabilitiesMinValidity = 25 * time.Second

// ResolveForCapabilities gives the UI time to renew before its current lease expires.
func (e *Entitlements) ResolveForCapabilities(ctx context.Context, owner string) (Snapshot, error) {
	return e.resolve(ctx, owner, capabilitiesMinValidity)
}

func sleepEntitlement(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (e *Entitlements) primaryEndpoint() string {
	endpoint := "/entitlements"
	if e.v2 {
		endpoint = "/entitlements-v2"
	}
	if e.v3 {
		endpoint = "/entitlements-v3"
	}
	if e.v4 {
		endpoint = "/entitlements-v4"
	}
	return endpoint
}

func (e *Entitlements) fetchEndpointOnce(ctx context.Context, owner, endpoint string) (Snapshot, bool, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", e.base+"/internal/doctorchart/owners/"+url.PathEscape(owner)+endpoint, nil)
	if err != nil {
		return Snapshot{}, false, ErrEntitlementsUnavailable
	}
	req.Header.Set("X-Internal-Secret", e.secret)
	response, err := e.client.Do(req)
	if err != nil {
		return Snapshot{}, !errors.Is(ctx.Err(), context.Canceled), ErrEntitlementsUnavailable
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		transient := response.StatusCode == http.StatusRequestTimeout || response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500
		return Snapshot{}, transient, ErrEntitlementsUnavailable
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 16385))
	if err != nil || len(body) > 16384 {
		return Snapshot{}, err != nil, ErrEntitlementsUnavailable
	}
	if !e.verifySignature(body, response.Header.Get("X-Entitlements-Signature")) {
		return Snapshot{}, false, ErrEntitlementsUnavailable
	}
	var snapshot Snapshot
	var required map[string]json.RawMessage
	expectedFields := 8
	if e.v2 {
		expectedFields = 9
	}
	if e.v3 {
		expectedFields = 10
	}
	if e.v4 {
		expectedFields = 11
	}
	if json.Unmarshal(body, &required) != nil || len(required) != expectedFields {
		return Snapshot{}, false, ErrEntitlementsUnavailable
	}
	for _, key := range []string{"ownerId", "module", "revision", "issuedAt", "validUntil", "coverageExpiresAt", "clinicManagement", "max_clinics"} {
		if _, ok := required[key]; !ok {
			return Snapshot{}, false, ErrEntitlementsUnavailable
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&snapshot); err != nil {
		return Snapshot{}, false, ErrEntitlementsUnavailable
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return Snapshot{}, false, ErrEntitlementsUnavailable
	}
	if e.v2 && snapshot.OnlineBooking == nil {
		return Snapshot{}, false, ErrEntitlementsUnavailable
	}
	if e.v3 && snapshot.SecretaryManagement == nil {
		return Snapshot{}, false, ErrEntitlementsUnavailable
	}
	if e.v4 {
		var policy map[string]json.RawMessage
		if snapshot.PlanPolicy == nil || json.Unmarshal(required["planPolicy"], &policy) != nil || len(policy) != 4 {
			return Snapshot{}, false, ErrEntitlementsUnavailable
		}
		for _, key := range []string{"appointmentsEnabled", "maxAppointments", "teleconsultationEnabled", "maxSecretaries"} {
			if raw := policy[key]; raw == nil || string(raw) == "null" {
				return Snapshot{}, false, ErrEntitlementsUnavailable
			}
		}
	}
	if !snapshot.valid(owner, e.now()) {
		return Snapshot{}, false, ErrEntitlementsUnavailable
	}
	return snapshot, false, nil
}

func (e *Entitlements) fetchWithFallback(ctx context.Context, owner string) (Snapshot, bool, error) {
	primary := e.primaryEndpoint()
	retryDelays := []time.Duration{100 * time.Millisecond, 250 * time.Millisecond}
	var transient bool
	for attempt := 0; attempt <= len(retryDelays); attempt++ {
		snapshot, isTransient, err := e.fetchEndpointOnce(ctx, owner, primary)
		if err == nil {
			return snapshot, false, nil
		}
		transient = isTransient
		if !isTransient || attempt == len(retryDelays) {
			break
		}
		if !sleepEntitlement(ctx, retryDelays[attempt]) {
			break
		}
	}
	// If the primary v4 endpoint failed transiently after retries, try the
	// alternative fallback endpoint on Billing (same secret & HMAC signature).
	if transient && e.v4 && ctx.Err() == nil {
		snapshot, isTransient, err := e.fetchEndpointOnce(ctx, owner, "/entitlements-fallback")
		if err == nil {
			return snapshot, false, nil
		}
		transient = transient || isTransient
	}
	return Snapshot{}, transient, ErrEntitlementsUnavailable
}

func (e *Entitlements) scheduleBackgroundRefresh(owner string) {
	if e.pool == nil {
		return
	}
	e.mu.Lock()
	if e.refreshing == nil {
		e.refreshing = map[string]bool{}
	}
	if e.refreshing[owner] {
		e.mu.Unlock()
		return
	}
	e.refreshing[owner] = true
	parent := e.lifecycle
	if parent == nil {
		parent = context.Background()
	}
	e.mu.Unlock()

	go func() {
		defer func() {
			e.mu.Lock()
			delete(e.refreshing, owner)
			e.mu.Unlock()
		}()
		delays := []time.Duration{
			2 * time.Second, 4 * time.Second, 8 * time.Second,
			15 * time.Second, 20 * time.Second, 30 * time.Second,
		}
		for _, delay := range delays {
			if !sleepEntitlement(parent, delay) {
				return
			}
			attemptCtx, cancel := context.WithTimeout(parent, 8*time.Second)
			var generation int64
			err := e.pool.QueryRow(attemptCtx, "SELECT generation FROM clinic_entitlement_epoch WHERE id=1").Scan(&generation)
			if err != nil {
				cancel()
				continue
			}
			snapshot, _, fetchErr := e.fetchWithFallback(attemptCtx, owner)
			if fetchErr != nil {
				cancel()
				continue
			}
			snapshot.generation = generation
			var current int64
			err = e.pool.QueryRow(attemptCtx, "SELECT generation FROM clinic_entitlement_epoch WHERE id=1").Scan(&current)
			cancel()
			if err == nil && current == generation {
				e.mu.Lock()
				if len(e.cache) >= 1024 {
					clear(e.cache)
				}
				e.cache[owner] = snapshot
				e.mu.Unlock()
				slog.Info("entitlements background refresh recovered")
				return
			}
		}
	}()
}

func (e *Entitlements) resolve(ctx context.Context, owner string, minValidity time.Duration) (Snapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var generation int64
	if err := e.pool.QueryRow(ctx, "SELECT generation FROM clinic_entitlement_epoch WHERE id=1").Scan(&generation); err != nil {
		return Snapshot{}, ErrEntitlementsUnavailable
	}
	e.mu.Lock()
	cached, ok := e.cache[owner]
	e.mu.Unlock()
	now := e.now()
	if ok && cached.generation == generation && cached.valid(owner, now) && cached.ValidUntil.Sub(now) > minValidity {
		return cached, nil
	}
	if e.secret == "" {
		return Snapshot{}, ErrEntitlementsUnavailable
	}
	snapshot, transient, err := e.fetchWithFallback(ctx, owner)
	if err != nil {
		// Stale-while-revalidate grace: if this owner already had a verified,
		// non-invalidated active snapshot whose real subscription coverage has
		// NOT expired, keep serving within the bounded grace window while
		// refreshing silently in the background.
		now = e.now()
		if transient && ok && cached.generation == generation && cached.ClinicManagement &&
			cached.CoverageExpiresAt != nil && cached.CoverageExpiresAt.After(now) &&
			now.Sub(cached.ValidUntil) <= entitlementGraceWindow {
			graceSnap := cached
			graceSnap.grace = true
			extended := now.Add(time.Minute)
			if cached.CoverageExpiresAt.Before(extended) {
				extended = *cached.CoverageExpiresAt
			}
			graceSnap.ValidUntil = extended
			e.scheduleBackgroundRefresh(owner)
			return graceSnap, nil
		}
		return Snapshot{}, ErrEntitlementsUnavailable
	}
	snapshot.generation = generation
	var current int64
	if err := e.pool.QueryRow(ctx, "SELECT generation FROM clinic_entitlement_epoch WHERE id=1").Scan(&current); err != nil || current != generation {
		return Snapshot{}, ErrEntitlementsUnavailable
	}
	e.mu.Lock()
	if len(e.cache) >= 1024 {
		clear(e.cache)
	}
	e.cache[owner] = snapshot
	e.mu.Unlock()
	return snapshot, nil
}

// Fence is acquired before the owner quota lock and held through commit.
func (e *Entitlements) Fence(ctx context.Context, tx pgx.Tx, s Snapshot) error {
	var generation int64
	if err := tx.QueryRow(ctx, "SELECT generation FROM clinic_entitlement_epoch WHERE id=1 FOR SHARE").Scan(&generation); err != nil {
		return ErrEntitlementsUnavailable
	}
	now := e.now()
	if generation != s.generation {
		return ErrEntitlementsUnavailable
	}
	if s.grace {
		if !s.ClinicManagement || s.CoverageExpiresAt == nil || !s.CoverageExpiresAt.After(now) || !s.ValidUntil.After(now) || s.ValidUntil.After(*s.CoverageExpiresAt) {
			return ErrEntitlementsUnavailable
		}
		return nil
	}
	if !s.valid(s.OwnerID, now) {
		return ErrEntitlementsUnavailable
	}
	return nil
}

func (e *Entitlements) Invalidate(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	result, err := e.pool.Exec(ctx, "UPDATE clinic_entitlement_epoch SET generation=generation+1 WHERE id=1")
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return ErrEntitlementsUnavailable
	}
	return nil
}

// WithSigningSecret sets a dedicated HMAC verification key for entitlement
// responses so signature verification is independent from X-Internal-Secret.
func (e *Entitlements) WithSigningSecret(secret string) *Entitlements {
	e.signingSecret = secret
	return e
}

func (e *Entitlements) effectiveSigningSecret() string {
	if strings.TrimSpace(e.signingSecret) != "" {
		return e.signingSecret
	}
	return e.secret
}

func (e *Entitlements) verifySignature(body []byte, header string) bool {
	signature, err := hex.DecodeString(header)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(e.effectiveSigningSecret()))
	mac.Write(body)
	return hmac.Equal(signature, mac.Sum(nil))
}

// PublicBookings uses a separate signed v2 lease cache; v1 remains strict/legacy compatible.
func (e *Entitlements) PublicBookings() *Entitlements {
	if e.v4 {
		return e
	}
	next := NewEntitlements(e.pool, e.base, e.secret)
	next.signingSecret = e.signingSecret
	next.lifecycle = e.lifecycle
	next.v2 = true
	return next
}

func (e *Entitlements) Secretaries() *Entitlements {
	if e.v4 {
		return e
	}
	next := e.PublicBookings()
	next.v3 = true
	return next
}

func (e *Entitlements) WithPlanPolicy() *Entitlements {
	next := e.Secretaries()
	next.v4 = true
	return next
}
