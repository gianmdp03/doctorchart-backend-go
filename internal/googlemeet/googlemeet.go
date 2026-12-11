// Package googlemeet owns per-doctor Google OAuth2 linking and Google Meet REST API v2 spaces.
package googlemeet

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/syntah/doctorchart-backend-go/internal/api"
)

const (
	defaultAuthURL     = "https://accounts.google.com/o/oauth2/v2/auth"
	defaultTokenURL    = "https://oauth2.googleapis.com/token"
	defaultUserInfoURL = "https://openidconnect.googleapis.com/v1/userinfo"
	defaultRevokeURL   = "https://oauth2.googleapis.com/revoke"
	defaultMeetAPIURL  = "https://meet.googleapis.com/v2/spaces"

	CallbackPath  = "/clinics/google-callback"
	MeetScope     = "https://www.googleapis.com/auth/meetings.space.created"
	EmailScope    = "https://www.googleapis.com/auth/userinfo.email"
	OpenIDScope   = "openid"
	DefaultScopes = OpenIDScope + " " + EmailScope + " " + MeetScope

	StatusActive       = "ACTIVE"
	StatusNeedsReauth  = "NEEDS_REAUTH"
	StatusDisconnected = "DISCONNECTED"

	MeetingPending   = "PENDING"
	MeetingReady     = "READY"
	MeetingFailed    = "FAILED"
	MeetingCancelled = "CANCELLED"
)

type Config struct {
	Enabled         bool
	ClientID        string
	ClientSecret    string
	EncryptionKey   string
	RedirectOrigins []string

	// Optional endpoint overrides for deterministic testing.
	AuthURL     string
	TokenURL    string
	UserInfoURL string
	RevokeURL   string
	MeetAPIURL  string
}

type Status struct {
	Configured  bool       `json:"configured"`
	Connected   bool       `json:"connected"`
	Status      string     `json:"status"`
	Email       string     `json:"email,omitempty"`
	ConnectedAt *time.Time `json:"connectedAt,omitempty"`
	NeedsReauth bool       `json:"needsReauth"`
	LastError   string     `json:"lastError,omitempty"`
}

type Meeting struct {
	BookingID   string `json:"bookingId,omitempty"`
	Provider    string `json:"provider,omitempty"`
	Status      string `json:"status"`
	MeetingURL  string `json:"meetingUrl,omitempty"`
	MeetingCode string `json:"meetingCode,omitempty"`
	LastError   string `json:"lastError,omitempty"`
}

type Service struct {
	pool        *pgxpool.Pool
	cipher      cipher.AEAD
	httpClient  *http.Client
	clientID    string
	clientSec   string
	origins     map[string]struct{}
	originOrder []string

	authURL     string
	tokenURL    string
	userInfoURL string
	revokeURL   string
	meetAPIURL  string

	wake chan struct{}

	refreshMu   sync.Mutex
	refreshLock map[int64]*sync.Mutex
}

func New(pool *pgxpool.Pool, c Config) (*Service, error) {
	return NewWithClient(pool, c, nil)
}

func NewWithClient(pool *pgxpool.Pool, c Config, client *http.Client) (*Service, error) {
	if !c.Enabled {
		return nil, nil
	}
	if strings.TrimSpace(c.ClientID) == "" || strings.TrimSpace(c.ClientSecret) == "" {
		return nil, errors.New("GOOGLE_MEET_ENABLED requiere GOOGLE_OAUTH_CLIENT_ID y GOOGLE_OAUTH_CLIENT_SECRET.")
	}
	rawKey, err := base64.StdEncoding.DecodeString(strings.TrimSpace(c.EncryptionKey))
	if err != nil || len(rawKey) != 32 {
		return nil, errors.New("GOOGLE_MEET_ENABLED requiere GOOGLE_TOKENS_ENCRYPTION_KEY de 32 bytes en base64.")
	}
	block, err := aes.NewCipher(rawKey)
	if err != nil {
		return nil, errors.New("GOOGLE_TOKENS_ENCRYPTION_KEY inválida.")
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(c.RedirectOrigins) == 0 {
		return nil, errors.New("GOOGLE_MEET_ENABLED requiere al menos un origen en GOOGLE_OAUTH_REDIRECT_ORIGINS.")
	}
	origins := make(map[string]struct{}, len(c.RedirectOrigins))
	originOrder := make([]string, 0, len(c.RedirectOrigins))
	for _, raw := range c.RedirectOrigins {
		norm, err := parseAllowedOrigin(raw)
		if err != nil {
			return nil, fmt.Errorf("GOOGLE_OAUTH_REDIRECT_ORIGINS inválido (%s): %w", raw, err)
		}
		if _, exists := origins[norm]; !exists {
			origins[norm] = struct{}{}
			originOrder = append(originOrder, norm)
		}
	}
	if client == nil {
		client = &http.Client{Timeout: 12 * time.Second}
	}
	return &Service{
		pool:        pool,
		cipher:      aead,
		httpClient:  client,
		clientID:    strings.TrimSpace(c.ClientID),
		clientSec:   strings.TrimSpace(c.ClientSecret),
		origins:     origins,
		originOrder: originOrder,
		authURL:     firstNonEmpty(c.AuthURL, defaultAuthURL),
		tokenURL:    firstNonEmpty(c.TokenURL, defaultTokenURL),
		userInfoURL: firstNonEmpty(c.UserInfoURL, defaultUserInfoURL),
		revokeURL:   firstNonEmpty(c.RevokeURL, defaultRevokeURL),
		meetAPIURL:  firstNonEmpty(c.MeetAPIURL, defaultMeetAPIURL),
		wake:        make(chan struct{}, 1),
		refreshLock: map[int64]*sync.Mutex{},
	}, nil
}

func parseAllowedOrigin(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", errors.New("debe ser un origen exacto sin path ni parámetros")
	}
	if u.Scheme == "https" {
		return u.Scheme + "://" + u.Host, nil
	}
	if u.Scheme == "http" {
		host := u.Hostname()
		if host == "localhost" || host == "127.0.0.1" || host == "::1" {
			return u.Scheme + "://" + u.Host, nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return u.Scheme + "://" + u.Host, nil
		}
	}
	return "", errors.New("debe usar HTTPS (o HTTP solo para localhost)")
}

func firstNonEmpty(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return fallback
}

func (s *Service) seal(plain []byte, aad string) []byte {
	nonce := make([]byte, s.cipher.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		panic("secure random unavailable")
	}
	return s.cipher.Seal(nonce, nonce, plain, []byte(aad))
}

func (s *Service) open(ciphertext []byte, aad string) ([]byte, error) {
	n := s.cipher.NonceSize()
	if len(ciphertext) < n {
		return nil, errors.New("token ciphertext invalid")
	}
	plain, err := s.cipher.Open(nil, ciphertext[:n], ciphertext[n:], []byte(aad))
	if err != nil {
		return nil, errors.New("token ciphertext invalid")
	}
	return plain, nil
}

func randomToken(bytesLen int) string {
	buf := make([]byte, bytesLen)
	if _, err := rand.Read(buf); err != nil {
		panic("secure random unavailable")
	}
	return base64.RawURLEncoding.EncodeToString(buf)
}

func sha256Hex(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func refreshAAD(workspaceID int64) string {
	return fmt.Sprintf("doctorchart/google-refresh/v1:%d", workspaceID)
}

func accessAAD(workspaceID int64) string {
	return fmt.Sprintf("doctorchart/google-access/v1:%d", workspaceID)
}

func pkceAAD(stateHash string, workspaceID int64, userID string) string {
	return fmt.Sprintf("doctorchart/google-pkce/v1:%s:%d:%s", stateHash, workspaceID, userID)
}

func (s *Service) workspaceLock(workspaceID int64) *sync.Mutex {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	mu, ok := s.refreshLock[workspaceID]
	if !ok {
		mu = &sync.Mutex{}
		s.refreshLock[workspaceID] = mu
	}
	return mu
}

// ValidateKey refuses to start with a key that cannot decrypt stored Google connections.
func (s *Service) ValidateKey(ctx context.Context) error {
	var workspaceID int64
	var encrypted []byte
	err := s.pool.QueryRow(ctx, `SELECT workspace_id, refresh_token_ciphertext
		FROM doctor_google_connections
		WHERE status IN ('ACTIVE', 'NEEDS_REAUTH')
		ORDER BY workspace_id LIMIT 1`).Scan(&workspaceID, &encrypted)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = s.open(encrypted, refreshAAD(workspaceID))
	if err != nil {
		return errors.New("GOOGLE_TOKENS_ENCRYPTION_KEY no coincide con las conexiones de Google existentes.")
	}
	return nil
}

func (s *Service) workspaceIDForUser(ctx context.Context, userID string) (int64, error) {
	var id int64
	err := s.pool.QueryRow(ctx, "SELECT id FROM doctor_workspaces WHERE user_id=$1", userID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, api.Failure(409, "ONBOARDING_REQUIRED", "Completá la configuración del médico.")
	}
	return id, err
}

// HasActiveConnection reports whether a workspace currently has an ACTIVE Google Meet connection.
func (s *Service) HasActiveConnection(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, workspaceID int64) (bool, error) {
	var active bool
	err := q.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM doctor_google_connections WHERE workspace_id=$1 AND status='ACTIVE')", workspaceID).Scan(&active)
	return active, err
}

func (s *Service) GetStatus(ctx context.Context, userID string) (Status, error) {
	workspaceID, err := s.workspaceIDForUser(ctx, userID)
	if err != nil {
		return Status{}, err
	}
	return s.GetStatusByWorkspace(ctx, workspaceID)
}

func (s *Service) GetStatusByWorkspace(ctx context.Context, workspaceID int64) (Status, error) {
	out := Status{Configured: true, Status: StatusDisconnected}
	var email, status, lastErr string
	var connectedAt time.Time
	err := s.pool.QueryRow(ctx, `SELECT google_email, status, last_error_code, connected_at
		FROM doctor_google_connections WHERE workspace_id=$1`, workspaceID).
		Scan(&email, &status, &lastErr, &connectedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return Status{}, err
	}
	out.Status = status
	out.LastError = lastErr
	if status == StatusActive || status == StatusNeedsReauth {
		out.Email = email
		utc := connectedAt.UTC()
		out.ConnectedAt = &utc
	}
	out.Connected = status == StatusActive
	out.NeedsReauth = status == StatusNeedsReauth
	return out, nil
}
