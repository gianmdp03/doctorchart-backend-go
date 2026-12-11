package clinics

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/syntah/doctorchart-backend-go/internal/api"
	"github.com/syntah/doctorchart-backend-go/internal/googlemeet"
)

type mockGoogleState struct {
	expectedChallenge string
	revokedCount      atomic.Int32
	meetCalls         atomic.Int32
	invalidGrant      atomic.Bool
	omitMeetScope     atomic.Bool
	meetUnavailable   atomic.Bool
}

func newMockGoogleServer(t *testing.T, st *mockGoogleState) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		grantType := r.FormValue("grant_type")
		if grantType == "authorization_code" {
			verifier := r.FormValue("code_verifier")
			sum := sha256.Sum256([]byte(verifier))
			challenge := base64.RawURLEncoding.EncodeToString(sum[:])
			if st.expectedChallenge != "" && challenge != st.expectedChallenge {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
				return
			}
			scope := googlemeet.DefaultScopes
			if st.omitMeetScope.Load() {
				scope = "openid https://www.googleapis.com/auth/userinfo.email"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "access-token-1",
				"refresh_token": "refresh-token-1",
				"expires_in":    3600,
				"scope":         scope,
				"token_type":    "Bearer",
			})
			return
		}
		if grantType == "refresh_token" {
			if st.invalidGrant.Load() {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "access-token-refreshed",
				"expires_in":   3600,
				"scope":        googlemeet.DefaultScopes,
				"token_type":   "Bearer",
			})
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"sub":   "google-sub-doctor-1",
			"email": "dra.teleconsulta@gmail.com",
		})
	})
	mux.HandleFunc("/revoke", func(w http.ResponseWriter, r *http.Request) {
		st.revokedCount.Add(1)
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/v2/spaces", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if st.meetUnavailable.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		n := st.meetCalls.Add(1)
		code := fmt.Sprintf("abc-defg-%03d", n)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"name":        fmt.Sprintf("spaces/space-%d", n),
			"meetingCode": code,
			"meetingUri":  "https://meet.google.com/" + code,
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func googleMeetBookingFixture(t *testing.T) (*fixture, *googlemeet.Service, *mockGoogleState, Clinic, time.Time) {
	t.Helper()
	f := newFixture(t)
	f.limit.Store(-1)
	f.online.Store(true)
	st := &mockGoogleState{}
	srv := newMockGoogleServer(t, st)
	encKey := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	gm, err := googlemeet.NewWithClient(f.runtime, googlemeet.Config{
		Enabled:         true,
		ClientID:        "test-client-id",
		ClientSecret:    "test-client-secret",
		EncryptionKey:   encKey,
		RedirectOrigins: []string{"https://doctorchart.bycode.com.ar"},
		AuthURL:         srv.URL + "/auth",
		TokenURL:        srv.URL + "/token",
		UserInfoURL:     srv.URL + "/userinfo",
		RevokeURL:       srv.URL + "/revoke",
		MeetAPIURL:      srv.URL + "/v2/spaces",
	}, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	googlemeet.Routes(mux, gm)
	NewWithBookings(f.runtime, f.rights, true, true).
		WithPublicBookings(true, "public-secret-fixture").
		WithStaff(true, "https://doctorchart.bycode.com.ar").
		WithGoogleMeet(gm).
		Routes(mux)
	f.handler = api.Gateway("gateway-fixture", api.Dispatch(mux))

	c := scheduleClinicFixture(t, f)
	assertCode(t, f.request("PATCH", "/clinics/"+c.ID, owner, `{"expectedVersion":"0","timezone":"UTC"}`), 200, "")
	day := time.Now().UTC().AddDate(0, 0, 2)
	start := time.Date(day.Year(), day.Month(), day.Day(), 14, 0, 0, 0, time.UTC)
	return f, gm, st, c, start
}

func linkGoogleAccount(t *testing.T, f *fixture, st *mockGoogleState) {
	t.Helper()
	startRes := f.request("POST", "/integrations/google/start", owner, `{"origin":"https://doctorchart.bycode.com.ar"}`)
	assertCode(t, startRes, 200, "")
	var startBody struct {
		AuthURL string `json:"authUrl"`
	}
	if err := json.Unmarshal(startRes.Body.Bytes(), &startBody); err != nil || startBody.AuthURL == "" {
		t.Fatal(startRes.Body.String(), err)
	}
	parsed, err := url.Parse(startBody.AuthURL)
	if err != nil {
		t.Fatal(err)
	}
	st.expectedChallenge = parsed.Query().Get("code_challenge")
	state := parsed.Query().Get("state")
	if state == "" || parsed.Query().Get("code_challenge_method") != "S256" || !strings.Contains(parsed.Query().Get("scope"), googlemeet.MeetScope) {
		t.Fatalf("unexpected oauth auth url params: %s", startBody.AuthURL)
	}
	cbRes := f.request("POST", "/integrations/google/callback", owner, fmt.Sprintf(`{"code":"auth-code-123","state":%q}`, state))
	assertCode(t, cbRes, 200, "")
	if !strings.Contains(cbRes.Body.String(), `"connected":true`) || !strings.Contains(cbRes.Body.String(), `"dra.teleconsulta@gmail.com"`) {
		t.Fatalf("unexpected callback status: %s", cbRes.Body.String())
	}
	// Replay of the same state must fail.
	assertCode(t, f.request("POST", "/integrations/google/callback", owner, fmt.Sprintf(`{"code":"auth-code-123","state":%q}`, state)), 400, "GOOGLE_OAUTH_STATE_INVALID")
}

func TestGoogleMeetRequiredForTeleconsultationAndGeneratesLinks(t *testing.T) {
	f, gm, st, _, start := googleMeetBookingFixture(t)
	ctxID := contextID(t, f, owner)

	// 1. Status starts disconnected.
	statusRes := f.request("GET", "/integrations/google", owner, "")
	assertCode(t, statusRes, 200, "")
	if !strings.Contains(statusRes.Body.String(), `"configured":true`) || !strings.Contains(statusRes.Body.String(), `"connected":false`) {
		t.Fatalf("unexpected initial status: %s", statusRes.Body.String())
	}

	// 2. Enabling teleconsultation without Google linked must fail with 409 GOOGLE_MEET_NOT_CONNECTED.
	assertCode(t, f.request("PUT", "/teleconsultations/"+ctxID, owner, `{"enabled":true}`), 409, "GOOGLE_MEET_NOT_CONNECTED")

	// 3. Reject callback if doctor did not grant Meet scope.
	st.omitMeetScope.Store(true)
	startBad := f.request("POST", "/integrations/google/start", owner, `{"origin":"https://doctorchart.bycode.com.ar"}`)
	assertCode(t, startBad, 200, "")
	var sb struct {
		AuthURL string `json:"authUrl"`
	}
	_ = json.Unmarshal(startBad.Body.Bytes(), &sb)
	uBad, _ := url.Parse(sb.AuthURL)
	st.expectedChallenge = uBad.Query().Get("code_challenge")
	assertCode(t, f.request("POST", "/integrations/google/callback", owner, fmt.Sprintf(`{"code":"c","state":%q}`, uBad.Query().Get("state"))), 400, "GOOGLE_MEET_SCOPE_REQUIRED")
	st.omitMeetScope.Store(false)

	// 4. Link doctor's Google account via OAuth + PKCE.
	linkGoogleAccount(t, f, st)

	// Verify tokens are encrypted in PostgreSQL (no plaintext leakage).
	var rawRefresh string
	if err := f.pool.QueryRow(t.Context(), "SELECT encode(refresh_token_ciphertext, 'escape') FROM doctor_google_connections LIMIT 1").Scan(&rawRefresh); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rawRefresh, "refresh-token-1") {
		t.Fatal("refresh token stored in plaintext")
	}
	if err := gm.ValidateKey(t.Context()); err != nil {
		t.Fatalf("ValidateKey failed on encrypted connection: %v", err)
	}

	// 5. Now enabling teleconsultation succeeds!
	setting := toggleTeleconsultation(t, f, ctxID, true)
	if setting.ClinicID == "" {
		t.Fatal("expected virtual clinic id")
	}
	assertCode(t, f.request("PATCH", "/clinics/"+setting.ClinicID, owner, `{"expectedVersion":"1","timezone":"UTC"}`), 200, "")
	weekday := (int(start.Weekday())+6)%7 + 1
	assertCode(t, f.request("PUT", "/clinics/"+setting.ClinicID+"/schedule", owner,
		fmt.Sprintf(`{"expectedVersion":"0","blocks":[{"specialtyContextId":%q,"weekday":%d,"start":"14:00","end":"16:00","slotDurationMinutes":30}]}`, ctxID, weekday)), 200, "")

	// 6. Publish teleconsultation and book a public appointment -> receives real Meet link!
	pub := f.request("PUT", "/booking-publication", owner,
		fmt.Sprintf(`{"expectedVersion":"0","name":"Dra. Meet","description":"","published":true,"specialtyContextIds":[%q],"clinics":[{"clinicId":%q,"enabled":true,"address":""}],"questions":[]}`, ctxID, setting.ClinicID))
	assertCode(t, pub, 200, "")
	var pubDoc Publication
	_ = json.Unmarshal(pub.Body.Bytes(), &pubDoc)

	dir := pubRequest(f, "GET", "/public/appointments/doctors?modality=TELECONSULTATION", "", nil)
	assertCode(t, dir, 200, "")
	var dirResp struct {
		Items []PublicDoctor `json:"items"`
	}
	_ = json.Unmarshal(dir.Body.Bytes(), &dirResp)
	if len(dirResp.Items) != 1 || len(dirResp.Items[0].Clinics) != 1 {
		t.Fatalf("expected published teleconsultation doctor: %s", dir.Body.String())
	}
	publicClinicID := dirResp.Items[0].Clinics[0].ID

	// Solve public challenge and create public teleconsultation booking.
	chRes := pubRequest(f, "POST", "/public/appointments/challenge", "", map[string]any{})
	assertCode(t, chRes, 200, "")
	var proof struct{ Token string }
	_ = json.Unmarshal(chRes.Body.Bytes(), &proof)
	solution := ""
	for n := 0; ; n++ {
		v := strconv.Itoa(n)
		hash := sha256.Sum256([]byte(proof.Token + "." + v))
		if hash[0] == 0 && hash[1] == 0 && hash[2]&192 == 0 {
			solution = v
			break
		}
	}

	reqBody := PublicBookingRequest{
		ClinicID:        publicClinicID,
		ContextID:       ctxID,
		Start:           start.Format(time.RFC3339),
		ContactName:     "Paciente Meet",
		AttendeeName:    "Paciente Meet",
		ContactPhone:    "011 15-4444-5555",
		DocumentCountry: "AR",
		DocumentType:    "DNI",
		Document:        "30123456",
		Email:           "paciente@example.com",
		FormVersion:     pubDoc.Version,
		Answers:         map[string]string{},
		Challenge:       proof.Token,
		Solution:        solution,
	}
	bookRes := pubRequest(f, "POST", "/public/appointments/doctors/"+pubDoc.PublicID+"/bookings", newBookingKey(), reqBody)
	assertCode(t, bookRes, 201, "")
	if !strings.Contains(bookRes.Body.String(), `"meetingUrl":"https://meet.google.com/abc-defg-001"`) ||
		!strings.Contains(bookRes.Body.String(), `"meetingStatus":"READY"`) {
		t.Fatalf("expected meetingUrl in public booking receipt, got: %s", bookRes.Body.String())
	}

	// 7. Doctor sees meetingUrl on GET /bookings.
	listRes := f.request("GET", "/bookings?from="+start.Add(-time.Hour).Format(time.RFC3339)+"&to="+start.Add(2*time.Hour).Format(time.RFC3339), owner, "")
	assertCode(t, listRes, 200, "")
	var list []Booking
	_ = json.Unmarshal(listRes.Body.Bytes(), &list)
	if len(list) != 1 || list[0].MeetingURL != "https://meet.google.com/abc-defg-001" || list[0].MeetingStatus != googlemeet.MeetingReady {
		t.Fatalf("doctor expected meetingUrl on booking, got: %+v", list)
	}
	bookingID := list[0].ID

	// 8. Staff projection MUST NEVER expose meetingUrl or meetingStatus.
	rawBooking, _ := json.Marshal(list[0])
	staffDoc, err := staffBookingDocument(rawBooking)
	if err != nil {
		t.Fatal(err)
	}
	staffJSON, _ := json.Marshal(staffDoc)
	if strings.Contains(string(staffJSON), "meet.google.com") || strings.Contains(string(staffJSON), "meetingUrl") || strings.Contains(string(staffJSON), "meetingStatus") {
		t.Fatalf("staff projection leaked meeting info: %s", string(staffJSON))
	}

	// 9. Cancelling booking marks meeting CANCELLED and hides meetingUrl.
	cancelRes := bookingRequestFixture(f, "PATCH", "/bookings/"+bookingID+"/status", owner, newBookingKey(), `{"expectedVersion":"1","status":"CANCELLED"}`)
	assertCode(t, cancelRes, 200, "")
	getAfterCancel := f.request("GET", "/bookings/"+bookingID, owner, "")
	assertCode(t, getAfterCancel, 200, "")
	var cancelled Booking
	_ = json.Unmarshal(getAfterCancel.Body.Bytes(), &cancelled)
	if cancelled.MeetingURL != "" || cancelled.MeetingStatus != googlemeet.MeetingCancelled {
		t.Fatalf("expected hidden meetingUrl after cancel, got: %+v", cancelled)
	}

	// 10. Transient failure during booking creation leaves PENDING and background worker provisions on retry.
	st.meetUnavailable.Store(true)
	slot2 := start.Add(30 * time.Minute)
	manualRes := bookingRequestFixture(f, "POST", "/bookings", owner, newBookingKey(), createBookingBody(setting.ClinicID, slot2))
	assertCode(t, manualRes, 201, "")
	var pendingBooking Booking
	_ = json.Unmarshal(manualRes.Body.Bytes(), &pendingBooking)
	if pendingBooking.MeetingURL != "" || pendingBooking.MeetingStatus != googlemeet.MeetingPending {
		t.Fatalf("expected PENDING meeting on transient Google 503, got: %+v", pendingBooking)
	}

	st.meetUnavailable.Store(false)
	retryRes := f.request("POST", "/bookings/"+pendingBooking.ID+"/meeting/retry", owner, "")
	assertCode(t, retryRes, 200, "")
	if !strings.Contains(retryRes.Body.String(), `"meetingUrl":"https://meet.google.com/abc-defg-002"`) {
		t.Fatalf("expected generated meetingUrl on manual retry, got: %s", retryRes.Body.String())
	}

	// 11. Disconnect revokes token and hides doctor from public teleconsultation directory.
	discRes := f.request("DELETE", "/integrations/google", owner, "")
	assertCode(t, discRes, 200, "")
	if st.revokedCount.Load() != 1 {
		t.Fatalf("expected token revocation call, got %d", st.revokedCount.Load())
	}
	dirAfter := pubRequest(f, "GET", "/public/appointments/doctors?modality=TELECONSULTATION", "", nil)
	assertCode(t, dirAfter, 200, "")
	if strings.Contains(dirAfter.Body.String(), "Dra. Meet") {
		t.Fatalf("disconnected doctor should not appear for teleconsultation: %s", dirAfter.Body.String())
	}
}
