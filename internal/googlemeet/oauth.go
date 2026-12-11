package googlemeet

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/syntah/doctorchart-backend-go/internal/api"
)

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
	TokenType    string `json:"token_type"`
	Error        string `json:"error"`
	ErrorDesc    string `json:"error_description"`
}

type userInfoResponse struct {
	Sub   string `json:"sub"`
	Email string `json:"email"`
}

func (s *Service) resolveRedirectURI(origin string) (string, error) {
	trimmed := strings.TrimSpace(origin)
	if trimmed == "" {
		if len(s.originOrder) == 1 {
			return s.originOrder[0] + CallbackPath, nil
		}
		return "", api.Failure(400, "GOOGLE_ORIGIN_REQUIRED", "No se pudo validar el origen de retorno para Google.")
	}
	norm, err := parseAllowedOrigin(trimmed)
	if err != nil {
		return "", api.Failure(403, "GOOGLE_ORIGIN_NOT_ALLOWED", "El origen de retorno de Google no está autorizado.")
	}
	if _, ok := s.origins[norm]; !ok {
		return "", api.Failure(403, "GOOGLE_ORIGIN_NOT_ALLOWED", "El origen de retorno de Google no está autorizado.")
	}
	return norm + CallbackPath, nil
}

// Start creates a single-use PKCE/state record and returns the Google OAuth2 authorization URL.
func (s *Service) Start(ctx context.Context, userID, origin string) (string, error) {
	workspaceID, err := s.workspaceIDForUser(ctx, userID)
	if err != nil {
		return "", err
	}
	redirectURI, err := s.resolveRedirectURI(origin)
	if err != nil {
		return "", err
	}
	state := randomToken(32)
	stateHash := sha256Hex(state)
	verifier := randomToken(32)
	challengeSum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(challengeSum[:])
	sealedVerifier := s.seal([]byte(verifier), pkceAAD(stateHash, workspaceID, userID))
	expiresAt := time.Now().UTC().Add(10 * time.Minute)

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return "", err
	}
	defer tx.Rollback(context.Background())

	if _, err = tx.Exec(ctx, "DELETE FROM doctor_google_oauth_states WHERE workspace_id=$1 AND (expires_at<=clock_timestamp() OR consumed_at IS NOT NULL)", workspaceID); err != nil {
		return "", err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO doctor_google_oauth_states(state_hash,workspace_id,user_id,pkce_verifier_ciphertext,redirect_uri,expires_at)
		VALUES($1,$2,$3,$4,$5,$6)`, stateHash, workspaceID, userID, sealedVerifier, redirectURI, expiresAt); err != nil {
		return "", err
	}
	if err = tx.Commit(ctx); err != nil {
		return "", err
	}

	params := url.Values{}
	params.Set("client_id", s.clientID)
	params.Set("redirect_uri", redirectURI)
	params.Set("response_type", "code")
	params.Set("scope", DefaultScopes)
	params.Set("access_type", "offline")
	params.Set("prompt", "consent select_account")
	params.Set("include_granted_scopes", "false")
	params.Set("state", state)
	params.Set("code_challenge", challenge)
	params.Set("code_challenge_method", "S256")

	return s.authURL + "?" + params.Encode(), nil
}

// Callback validates state+PKCE, exchanges the authorization code, verifies Meet scope and identity, and stores encrypted tokens.
func (s *Service) Callback(ctx context.Context, userID, code, state string) (Status, error) {
	code = strings.TrimSpace(code)
	state = strings.TrimSpace(state)
	if code == "" || state == "" {
		return Status{}, api.Failure(400, "GOOGLE_OAUTH_INVALID_CALLBACK", "Faltan datos de autorización de Google. Intentá vincular tu cuenta nuevamente.")
	}
	stateHash := sha256Hex(state)

	var workspaceID int64
	var sealedVerifier []byte
	var redirectURI string
	err := s.pool.QueryRow(ctx, `UPDATE doctor_google_oauth_states
		SET consumed_at = clock_timestamp()
		WHERE state_hash=$1 AND user_id=$2 AND consumed_at IS NULL AND expires_at>clock_timestamp()
		RETURNING workspace_id, pkce_verifier_ciphertext, redirect_uri`, stateHash, userID).
		Scan(&workspaceID, &sealedVerifier, &redirectURI)
	if errors.Is(err, pgx.ErrNoRows) {
		return Status{}, api.Failure(400, "GOOGLE_OAUTH_STATE_INVALID", "La sesión de vinculación con Google venció o ya fue utilizada. Intentá nuevamente.")
	}
	if err != nil {
		return Status{}, err
	}
	verifierBytes, err := s.open(sealedVerifier, pkceAAD(stateHash, workspaceID, userID))
	if err != nil {
		return Status{}, api.Failure(400, "GOOGLE_OAUTH_STATE_INVALID", "No se pudo validar la sesión de vinculación con Google. Intentá nuevamente.")
	}

	tok, err := s.exchangeCode(ctx, code, string(verifierBytes), redirectURI)
	if err != nil {
		return Status{}, err
	}
	if !hasScope(tok.Scope, MeetScope) {
		return Status{}, api.Failure(400, "GOOGLE_MEET_SCOPE_REQUIRED", "Necesitás autorizar el permiso de Google Meet para generar enlaces de teleconsulta.")
	}
	info, err := s.fetchUserInfo(ctx, tok.AccessToken)
	if err != nil {
		return Status{}, err
	}

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return Status{}, err
	}
	defer tx.Rollback(context.Background())

	var refreshCipher []byte
	if strings.TrimSpace(tok.RefreshToken) != "" {
		refreshCipher = s.seal([]byte(strings.TrimSpace(tok.RefreshToken)), refreshAAD(workspaceID))
	} else {
		var existingSub string
		var existingRefresh []byte
		qErr := tx.QueryRow(ctx, `SELECT google_subject, refresh_token_ciphertext
			FROM doctor_google_connections WHERE workspace_id=$1 FOR UPDATE`, workspaceID).
			Scan(&existingSub, &existingRefresh)
		if qErr == nil && existingSub == info.Sub && len(existingRefresh) > 0 {
			refreshCipher = existingRefresh
		} else {
			return Status{}, api.Failure(400, "GOOGLE_REFRESH_TOKEN_MISSING", "Google no entregó un acceso permanente. Quitá DoctorChart desde tu cuenta de Google e intentá vincular nuevamente.")
		}
	}

	accessCipher := s.seal([]byte(tok.AccessToken), accessAAD(workspaceID))
	expiresIn := tok.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = 3500
	}
	accessExpiresAt := time.Now().UTC().Add(time.Duration(expiresIn) * time.Second)
	scopes := strings.TrimSpace(tok.Scope)
	if scopes == "" {
		scopes = DefaultScopes
	}

	_, err = tx.Exec(ctx, `INSERT INTO doctor_google_connections(
			workspace_id, google_subject, google_email, refresh_token_ciphertext,
			access_token_ciphertext, access_token_expires_at, scopes, status,
			last_error_code, connected_at, disconnected_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,'ACTIVE','',clock_timestamp(),NULL,clock_timestamp())
		ON CONFLICT (workspace_id) DO UPDATE SET
			google_subject = EXCLUDED.google_subject,
			google_email = EXCLUDED.google_email,
			refresh_token_ciphertext = EXCLUDED.refresh_token_ciphertext,
			access_token_ciphertext = EXCLUDED.access_token_ciphertext,
			access_token_expires_at = EXCLUDED.access_token_expires_at,
			scopes = EXCLUDED.scopes,
			status = 'ACTIVE',
			last_error_code = '',
			connected_at = clock_timestamp(),
			disconnected_at = NULL,
			updated_at = clock_timestamp()`,
		workspaceID, info.Sub, info.Email, refreshCipher, accessCipher, accessExpiresAt, scopes)
	if err != nil {
		return Status{}, err
	}

	// Re-queue any future confirmed teleconsultation bookings that failed while reauth was needed.
	_, err = tx.Exec(ctx, `UPDATE booking_teleconsultation_meetings m
		SET status='PENDING', attempts=0, next_retry_at=clock_timestamp(), last_error='', updated_at=clock_timestamp()
		FROM bookings b
		WHERE m.booking_id=b.id
		  AND m.workspace_id=$1
		  AND m.status IN ('FAILED','PENDING')
		  AND b.status IN ('CONFIRMED','CHECKED_IN')
		  AND b.start_at>clock_timestamp()`, workspaceID)
	if err != nil {
		return Status{}, err
	}

	if err = tx.Commit(ctx); err != nil {
		return Status{}, err
	}
	s.notifyWorker()
	return s.GetStatusByWorkspace(ctx, workspaceID)
}

// Disconnect revokes Google tokens (best-effort) and marks the doctor's connection as DISCONNECTED.
func (s *Service) Disconnect(ctx context.Context, userID string) (Status, error) {
	workspaceID, err := s.workspaceIDForUser(ctx, userID)
	if err != nil {
		return Status{}, err
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return Status{}, err
	}
	defer tx.Rollback(context.Background())

	var refreshCipher []byte
	var status string
	err = tx.QueryRow(ctx, "SELECT refresh_token_ciphertext, status FROM doctor_google_connections WHERE workspace_id=$1 FOR UPDATE", workspaceID).
		Scan(&refreshCipher, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return Status{Configured: true, Status: StatusDisconnected}, nil
	}
	if err != nil {
		return Status{}, err
	}

	var tokenToRevoke string
	if len(refreshCipher) > 0 {
		if plain, decErr := s.open(refreshCipher, refreshAAD(workspaceID)); decErr == nil {
			tokenToRevoke = string(plain)
		}
	}

	_, err = tx.Exec(ctx, `UPDATE doctor_google_connections
		SET status='DISCONNECTED',
		    refresh_token_ciphertext=''::bytea,
		    access_token_ciphertext=''::bytea,
		    access_token_expires_at=NULL,
		    last_error_code='',
		    disconnected_at=clock_timestamp(),
		    updated_at=clock_timestamp()
		WHERE workspace_id=$1`, workspaceID)
	if err != nil {
		return Status{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Status{}, err
	}

	if tokenToRevoke != "" {
		revokeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = s.revokeToken(revokeCtx, tokenToRevoke)
	}
	return Status{Configured: true, Status: StatusDisconnected}, nil
}

func (s *Service) exchangeCode(ctx context.Context, code, verifier, redirectURI string) (tokenResponse, error) {
	form := url.Values{}
	form.Set("code", code)
	form.Set("client_id", s.clientID)
	form.Set("client_secret", s.clientSec)
	form.Set("redirect_uri", redirectURI)
	form.Set("grant_type", "authorization_code")
	form.Set("code_verifier", verifier)
	return s.postToken(ctx, form)
}

func (s *Service) refreshAccessToken(ctx context.Context, refreshToken string) (tokenResponse, error) {
	form := url.Values{}
	form.Set("refresh_token", refreshToken)
	form.Set("client_id", s.clientID)
	form.Set("client_secret", s.clientSec)
	form.Set("grant_type", "refresh_token")
	return s.postToken(ctx, form)
}

type googleTokenError struct {
	code string
}

func (e googleTokenError) Error() string {
	return "google oauth token error: " + e.code
}

func (s *Service) postToken(ctx context.Context, form url.Values) (tokenResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return tokenResponse{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return tokenResponse{}, api.Failure(502, "GOOGLE_UNAVAILABLE", "No pudimos comunicarnos con Google. Reintentá en unos instantes.")
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return tokenResponse{}, err
	}
	var tok tokenResponse
	_ = json.Unmarshal(body, &tok)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || tok.AccessToken == "" {
		if tok.Error == "invalid_grant" {
			return tokenResponse{}, googleTokenError{code: "invalid_grant"}
		}
		if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			return tokenResponse{}, api.Failure(400, "GOOGLE_OAUTH_EXCHANGE_FAILED", "No se pudo completar la vinculación con Google. Intentá nuevamente.")
		}
		return tokenResponse{}, api.Failure(502, "GOOGLE_UNAVAILABLE", "Google no respondió correctamente. Reintentá en unos instantes.")
	}
	return tok, nil
}

func (s *Service) fetchUserInfo(ctx context.Context, accessToken string) (userInfoResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.userInfoURL, nil)
	if err != nil {
		return userInfoResponse{}, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return userInfoResponse{}, api.Failure(502, "GOOGLE_UNAVAILABLE", "No pudimos verificar la cuenta de Google. Reintentá en unos instantes.")
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32*1024))
	if err != nil {
		return userInfoResponse{}, err
	}
	var info userInfoResponse
	if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &info) != nil || strings.TrimSpace(info.Sub) == "" || strings.TrimSpace(info.Email) == "" {
		return userInfoResponse{}, api.Failure(502, "GOOGLE_USERINFO_FAILED", "No pudimos obtener el correo de tu cuenta de Google. Intentá vincular nuevamente.")
	}
	info.Sub = strings.TrimSpace(info.Sub)
	info.Email = strings.TrimSpace(info.Email)
	return info, nil
}

func (s *Service) revokeToken(ctx context.Context, token string) error {
	form := url.Values{}
	form.Set("token", token)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.revokeURL, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

func (s *Service) validAccessToken(ctx context.Context, workspaceID int64) (string, error) {
	mu := s.workspaceLock(workspaceID)
	mu.Lock()
	defer mu.Unlock()

	var status string
	var refreshCipher, accessCipher []byte
	var expiresAt *time.Time
	err := s.pool.QueryRow(ctx, `SELECT status, refresh_token_ciphertext, access_token_ciphertext, access_token_expires_at
		FROM doctor_google_connections WHERE workspace_id=$1`, workspaceID).
		Scan(&status, &refreshCipher, &accessCipher, &expiresAt)
	if errors.Is(err, pgx.ErrNoRows) || status != StatusActive {
		return "", errReauthRequired
	}
	if err != nil {
		return "", err
	}
	if len(accessCipher) > 0 && expiresAt != nil && expiresAt.After(time.Now().UTC().Add(2*time.Minute)) {
		if plain, decErr := s.open(accessCipher, accessAAD(workspaceID)); decErr == nil && len(plain) > 0 {
			return string(plain), nil
		}
	}
	refreshBytes, err := s.open(refreshCipher, refreshAAD(workspaceID))
	if err != nil || len(refreshBytes) == 0 {
		return "", errReauthRequired
	}
	tok, err := s.refreshAccessToken(ctx, string(refreshBytes))
	if err != nil {
		var tokErr googleTokenError
		if errors.As(err, &tokErr) && tokErr.code == "invalid_grant" {
			s.markNeedsReauth(ctx, workspaceID, "invalid_grant")
			return "", errReauthRequired
		}
		return "", err
	}
	newAccessCipher := s.seal([]byte(tok.AccessToken), accessAAD(workspaceID))
	expiresIn := tok.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = 3500
	}
	newExpires := time.Now().UTC().Add(time.Duration(expiresIn) * time.Second)
	if strings.TrimSpace(tok.RefreshToken) != "" {
		newRefreshCipher := s.seal([]byte(strings.TrimSpace(tok.RefreshToken)), refreshAAD(workspaceID))
		_, _ = s.pool.Exec(ctx, `UPDATE doctor_google_connections
			SET access_token_ciphertext=$2, access_token_expires_at=$3, refresh_token_ciphertext=$4, last_error_code='', updated_at=clock_timestamp()
			WHERE workspace_id=$1 AND status='ACTIVE'`, workspaceID, newAccessCipher, newExpires, newRefreshCipher)
	} else {
		_, _ = s.pool.Exec(ctx, `UPDATE doctor_google_connections
			SET access_token_ciphertext=$2, access_token_expires_at=$3, last_error_code='', updated_at=clock_timestamp()
			WHERE workspace_id=$1 AND status='ACTIVE'`, workspaceID, newAccessCipher, newExpires)
	}
	return tok.AccessToken, nil
}

func (s *Service) markNeedsReauth(ctx context.Context, workspaceID int64, code string) {
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, _ = s.pool.Exec(cleanCtx, `UPDATE doctor_google_connections
		SET status='NEEDS_REAUTH', access_token_ciphertext=''::bytea, access_token_expires_at=NULL,
		    last_error_code=$2, updated_at=clock_timestamp()
		WHERE workspace_id=$1 AND status='ACTIVE'`, workspaceID, code)
}

func hasScope(granted, target string) bool {
	return slices.Contains(strings.Fields(granted), target)
}

var errReauthRequired = errors.New("google reauth required")

func IsReauthRequired(err error) bool {
	return errors.Is(err, errReauthRequired)
}

func (s *Service) notifyWorker() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) String() string {
	return fmt.Sprintf("googlemeet.Service{origins:%d}", len(s.originOrder))
}
