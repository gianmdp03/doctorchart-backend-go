package billing

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRulesRetryAndFallbackEndpointRecovery(t *testing.T) {
	var primaryCalls atomic.Int32
	var fallbackCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/billing/limits/DOCTORCHART":
			primaryCalls.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/api/billing/limits":
			fallbackCalls.Add(1)
			fmt.Fprint(w, `[{"module":"DOCTORCHART","tier":"BASIC","limits":{"max_patients":111,"max_records_per_patient":222}},{"module":"POINTLY","tier":"BASIC","limits":{"max_clients":10}}]`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	rules := New(server.URL)
	if err := rules.EnsureFresh(context.Background()); err != nil {
		t.Fatalf("expected fallback endpoint to recover rules, got %v", err)
	}
	if !rules.Available() {
		t.Fatal("rules should be available after fallback recovery")
	}
	if got := rules.Int("BASIC", "max_patients", 0); got != 111 {
		t.Fatalf("expected max_patients=111 from fallback, got %d", got)
	}
	if primaryCalls.Load() != 3 || fallbackCalls.Load() != 1 {
		t.Fatalf("expected 3 primary attempts + 1 fallback attempt, got primary=%d fallback=%d", primaryCalls.Load(), fallbackCalls.Load())
	}
}

func TestEntitlementsFallbackEndpointUsedAfterPrimaryRetries(t *testing.T) {
	now := time.Date(2026, 12, 11, 15, 0, 0, 0, time.UTC)
	coverage := now.Add(24 * time.Hour)
	maxClinics := int64(3)
	flag := true
	snapshot := Snapshot{
		OwnerID:             "11111111-1111-4111-8111-111111111111",
		Module:              "DOCTORCHART",
		Revision:            strings.Repeat("a", 64),
		IssuedAt:            now,
		ValidUntil:          now.Add(time.Minute),
		CoverageExpiresAt:   &coverage,
		ClinicManagement:    true,
		MaxClinics:          &maxClinics,
		OnlineBooking:       &flag,
		SecretaryManagement: &flag,
		PlanPolicy: &PlanPolicy{
			AppointmentsEnabled:     true,
			MaxAppointments:         -1,
			TeleconsultationEnabled: true,
			MaxSecretaries:          2,
		},
	}

	var primaryCalls atomic.Int32
	var fallbackCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/entitlements-v4") {
			primaryCalls.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/entitlements-fallback") {
			fallbackCalls.Add(1)
			body, _ := json.Marshal(snapshot)
			mac := hmac.New(sha256.New, []byte("secret"))
			mac.Write(body)
			w.Header().Set("X-Entitlements-Signature", hex.EncodeToString(mac.Sum(nil)))
			_, _ = w.Write(body)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	e := NewEntitlements(nil, server.URL, "secret").WithPlanPolicy()
	e.now = func() time.Time { return now }
	got, _, err := e.fetchWithFallback(context.Background(), snapshot.OwnerID)
	if err != nil {
		t.Fatalf("expected fallback endpoint to succeed, got %v", err)
	}
	if !got.ClinicManagement || got.MaxClinics == nil || *got.MaxClinics != 3 {
		t.Fatalf("unexpected fallback snapshot: %+v", got)
	}
	if primaryCalls.Load() != 3 || fallbackCalls.Load() != 1 {
		t.Fatalf("expected 3 primary attempts + 1 fallback attempt, got primary=%d fallback=%d", primaryCalls.Load(), fallbackCalls.Load())
	}
}

func TestEntitlementsGracePreservesActivePlanDuringOutageAndStopsOnInvalidation(t *testing.T) {
	p := entitlementPool(t)
	var clockMu sync.RWMutex
	currentNow := time.Date(2026, 12, 11, 15, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.RLock()
		defer clockMu.RUnlock()
		return currentNow
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		currentNow = currentNow.Add(d)
		clockMu.Unlock()
	}
	coverage := getNow().Add(24 * time.Hour)
	maxClinics := int64(3)
	flag := true

	var down atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		issued := getNow()
		snapshot := Snapshot{
			OwnerID:             "11111111-1111-4111-8111-111111111111",
			Module:              "DOCTORCHART",
			Revision:            strings.Repeat("c", 64),
			IssuedAt:            issued,
			ValidUntil:          issued.Add(time.Minute),
			CoverageExpiresAt:   &coverage,
			ClinicManagement:    true,
			MaxClinics:          &maxClinics,
			OnlineBooking:       &flag,
			SecretaryManagement: &flag,
			PlanPolicy: &PlanPolicy{
				AppointmentsEnabled:     true,
				MaxAppointments:         -1,
				TeleconsultationEnabled: true,
				MaxSecretaries:          2,
			},
		}
		body, _ := json.Marshal(snapshot)
		mac := hmac.New(sha256.New, []byte("secret"))
		mac.Write(body)
		w.Header().Set("X-Entitlements-Signature", hex.EncodeToString(mac.Sum(nil)))
		_, _ = w.Write(body)
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e := NewEntitlements(p, server.URL, "secret").WithLifecycle(ctx).WithPlanPolicy()
	e.now = getNow

	// Initial healthy fetch caches verified snapshot.
	snap, err := e.Resolve(ctx, "11111111-1111-4111-8111-111111111111")
	if err != nil || !snap.ClinicManagement {
		t.Fatalf("initial resolve failed: %+v %v", snap, err)
	}

	// Billing goes down and the 60s lease expires, while real coverage still has 23h+ left.
	down.Store(true)
	advance(2 * time.Minute)
	graceSnap, err := e.Resolve(ctx, "11111111-1111-4111-8111-111111111111")
	if err != nil || !graceSnap.ClinicManagement || !graceSnap.grace {
		t.Fatalf("expected active subscription to stay usable in bounded grace during outage, got snap=%+v err=%v", graceSnap, err)
	}
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Fence(ctx, tx, graceSnap); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("grace snapshot should pass Fence while generation matches and coverage is active: %v", err)
	}
	_ = tx.Rollback(ctx)

	// Explicit invalidation (plan/limit changed) must immediately stop grace.
	if err := e.Invalidate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Resolve(ctx, "11111111-1111-4111-8111-111111111111"); err == nil {
		t.Fatal("invalidated snapshot must not be served from grace")
	}
}
