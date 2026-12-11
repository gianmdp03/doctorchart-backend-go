package googlemeet

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

func TestNewConfigValidation(t *testing.T) {
	validKey := base64.StdEncoding.EncodeToString(make([]byte, 32))

	if s, err := New(nil, Config{Enabled: false}); err != nil || s != nil {
		t.Fatalf("expected nil service when disabled, got %v, %v", s, err)
	}
	if _, err := New(nil, Config{Enabled: true, ClientID: "id", ClientSecret: "sec", EncryptionKey: "bad", RedirectOrigins: []string{"https://doctorchart.bycode.com.ar"}}); err == nil {
		t.Fatal("expected invalid encryption key error")
	}
	if _, err := New(nil, Config{Enabled: true, ClientID: "id", ClientSecret: "sec", EncryptionKey: validKey, RedirectOrigins: []string{"http://doctorchart.bycode.com.ar"}}); err == nil {
		t.Fatal("expected non-https non-localhost origin error")
	}
	if _, err := New(nil, Config{Enabled: true, ClientID: "id", ClientSecret: "sec", EncryptionKey: validKey, RedirectOrigins: []string{"https://doctorchart.bycode.com.ar/extra"}}); err == nil {
		t.Fatal("expected origin with path error")
	}
	s, err := New(nil, Config{
		Enabled:         true,
		ClientID:        "client-id",
		ClientSecret:    "client-secret",
		EncryptionKey:   validKey,
		RedirectOrigins: []string{"https://doctorchart.bycode.com.ar", "http://localhost:4202", "https://localhost:4302"},
	})
	if err != nil || s == nil {
		t.Fatalf("expected valid config, got err=%v", err)
	}
	uri, err := s.resolveRedirectURI("https://doctorchart.bycode.com.ar")
	if err != nil || uri != "https://doctorchart.bycode.com.ar"+CallbackPath {
		t.Fatalf("unexpected redirect uri: %q err=%v", uri, err)
	}
	if _, err := s.resolveRedirectURI("https://evil.example.com"); err == nil {
		t.Fatal("expected disallowed origin to fail")
	}
}

func TestSealAndOpenRoundTrip(t *testing.T) {
	validKey := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	s, err := New(nil, Config{
		Enabled:         true,
		ClientID:        "id",
		ClientSecret:    "sec",
		EncryptionKey:   validKey,
		RedirectOrigins: []string{"https://doctorchart.bycode.com.ar"},
	})
	if err != nil {
		t.Fatal(err)
	}
	sealed := s.seal([]byte("super-secret-refresh-token"), refreshAAD(42))
	if strings.Contains(string(sealed), "super-secret-refresh-token") {
		t.Fatal("plaintext leaked into ciphertext")
	}
	plain, err := s.open(sealed, refreshAAD(42))
	if err != nil || string(plain) != "super-secret-refresh-token" {
		t.Fatalf("roundtrip failed: %q err=%v", string(plain), err)
	}
	if _, err := s.open(sealed, refreshAAD(99)); err == nil {
		t.Fatal("expected AAD mismatch to fail")
	}
}

func TestDisabledRoutesReturnCleanStatus(t *testing.T) {
	mux := http.NewServeMux()
	Routes(mux, nil)
	r := httptest.NewRequest(http.MethodGet, "/api/doctorchart/integrations/google", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	// Without Gateway identity middleware, must reject unauthenticated.
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without user identity, got %d", w.Code)
	}
}

func TestCreateMeetSpaceParsesValidResponseAndRejectsMalformed(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer test-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":        "spaces/abc123",
				"meetingCode": "abc-defg-hij",
				"meetingUri":  "https://meet.google.com/abc-defg-hij",
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"name":        "spaces/bad",
			"meetingCode": "bad",
			"meetingUri":  "https://evil.example/abc",
		})
	}))
	defer srv.Close()

	validKey := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	s, err := NewWithClient(nil, Config{
		Enabled:         true,
		ClientID:        "id",
		ClientSecret:    "sec",
		EncryptionKey:   validKey,
		RedirectOrigins: []string{"https://doctorchart.bycode.com.ar"},
		MeetAPIURL:      srv.URL,
	}, srv.Client())
	if err != nil {
		t.Fatal(err)
	}

	space, authFail, err := s.createMeetSpace(t.Context(), "test-token")
	if err != nil || authFail || space.MeetingURI != "https://meet.google.com/abc-defg-hij" {
		t.Fatalf("unexpected space result: %+v authFail=%v err=%v", space, authFail, err)
	}
	if _, _, err := s.createMeetSpace(t.Context(), "test-token"); err == nil {
		t.Fatal("expected non-meet URL to be rejected")
	}
	if _, authFail, err := s.createMeetSpace(t.Context(), "wrong-token"); err == nil || !authFail {
		t.Fatalf("expected authFail on 401, got authFail=%v err=%v", authFail, err)
	}
}

func TestPKCEChallengeMatchesS256(t *testing.T) {
	verifier := randomToken(32)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	if len(verifier) < 43 || len(challenge) != 43 {
		t.Fatalf("unexpected PKCE lengths: verifier=%d challenge=%d", len(verifier), len(challenge))
	}
	u, err := url.Parse(defaultAuthURL)
	if err != nil || u.Scheme != "https" {
		t.Fatalf("invalid default auth url: %v", err)
	}
}
