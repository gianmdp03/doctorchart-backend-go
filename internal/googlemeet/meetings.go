package googlemeet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/syntah/doctorchart-backend-go/internal/api"
)

type meetSpaceResponse struct {
	Name        string `json:"name"`
	MeetingURI  string `json:"meetingUri"`
	MeetingCode string `json:"meetingCode"`
}

// SchedulePending inserts a PENDING meeting record inside the booking transaction.
func SchedulePending(ctx context.Context, tx pgx.Tx, workspaceID, bookingID int64) error {
	_, err := tx.Exec(ctx, `INSERT INTO booking_teleconsultation_meetings(booking_id,workspace_id,provider,status,attempts,next_retry_at)
		VALUES($1,$2,'GOOGLE_MEET','PENDING',0,clock_timestamp())
		ON CONFLICT (booking_id) DO UPDATE SET
			status = CASE WHEN booking_teleconsultation_meetings.status='READY' THEN 'READY' ELSE 'PENDING' END,
			next_retry_at = CASE WHEN booking_teleconsultation_meetings.status='READY' THEN NULL ELSE clock_timestamp() END,
			last_error = CASE WHEN booking_teleconsultation_meetings.status='READY' THEN '' ELSE booking_teleconsultation_meetings.last_error END,
			updated_at = clock_timestamp()`, bookingID, workspaceID)
	return err
}

// CancelBookingMeeting transitions an existing meeting record to CANCELLED inside a booking transaction.
func CancelBookingMeeting(ctx context.Context, tx pgx.Tx, bookingID int64) error {
	_, err := tx.Exec(ctx, `UPDATE booking_teleconsultation_meetings
		SET status='CANCELLED', next_retry_at=NULL, updated_at=clock_timestamp()
		WHERE booking_id=$1`, bookingID)
	return err
}

// EnsureBookingMeeting provisions a Google Meet space for a teleconsultation booking outside any SQL transaction.
func (s *Service) EnsureBookingMeeting(ctx context.Context, workspaceID, bookingID int64) (Meeting, error) {
	if s == nil {
		return Meeting{}, nil
	}
	// Ensure a row exists first.
	_, err := s.pool.Exec(ctx, `INSERT INTO booking_teleconsultation_meetings(booking_id,workspace_id,provider,status,attempts,next_retry_at)
		VALUES($1,$2,'GOOGLE_MEET','PENDING',0,clock_timestamp())
		ON CONFLICT (booking_id) DO NOTHING`, bookingID, workspaceID)
	if err != nil {
		return Meeting{}, err
	}

	var current Meeting
	var attempts int
	err = s.pool.QueryRow(ctx, `SELECT booking_id::text, provider, status, meeting_url, meeting_code, last_error, attempts
		FROM booking_teleconsultation_meetings WHERE booking_id=$1 AND workspace_id=$2`, bookingID, workspaceID).
		Scan(&current.BookingID, &current.Provider, &current.Status, &current.MeetingURL, &current.MeetingCode, &current.LastError, &attempts)
	if err != nil {
		return Meeting{}, err
	}
	if current.Status == MeetingReady || current.Status == MeetingCancelled {
		return current, nil
	}

	token, err := s.validAccessToken(ctx, workspaceID)
	if err != nil {
		if IsReauthRequired(err) {
			s.recordMeetingFailure(ctx, bookingID, attempts+1, true, "GOOGLE_REAUTH_REQUIRED")
			return Meeting{BookingID: current.BookingID, Provider: "GOOGLE_MEET", Status: MeetingFailed, LastError: "GOOGLE_REAUTH_REQUIRED"}, err
		}
		s.recordMeetingFailure(ctx, bookingID, attempts+1, false, "GOOGLE_TOKEN_UNAVAILABLE")
		return Meeting{BookingID: current.BookingID, Provider: "GOOGLE_MEET", Status: MeetingPending, LastError: "GOOGLE_TOKEN_UNAVAILABLE"}, err
	}

	space, authFailure, err := s.createMeetSpace(ctx, token)
	if err != nil {
		if authFailure {
			s.markNeedsReauth(ctx, workspaceID, "meet_unauthorized")
			s.recordMeetingFailure(ctx, bookingID, attempts+1, true, "GOOGLE_REAUTH_REQUIRED")
			return Meeting{BookingID: current.BookingID, Provider: "GOOGLE_MEET", Status: MeetingFailed, LastError: "GOOGLE_REAUTH_REQUIRED"}, errReauthRequired
		}
		s.recordMeetingFailure(ctx, bookingID, attempts+1, false, "GOOGLE_MEET_UNAVAILABLE")
		return Meeting{BookingID: current.BookingID, Provider: "GOOGLE_MEET", Status: MeetingPending, LastError: "GOOGLE_MEET_UNAVAILABLE"}, err
	}

	_, err = s.pool.Exec(ctx, `UPDATE booking_teleconsultation_meetings
		SET status='READY', space_name=$2, meeting_code=$3, meeting_url=$4,
		    attempts=attempts+1, next_retry_at=NULL, last_error='', updated_at=clock_timestamp()
		WHERE booking_id=$1 AND status<>'CANCELLED'`,
		bookingID, space.Name, space.MeetingCode, space.MeetingURI)
	if err != nil {
		return Meeting{}, err
	}

	return s.GetBookingMeeting(ctx, workspaceID, bookingID)
}

func (s *Service) createMeetSpace(ctx context.Context, accessToken string) (meetSpaceResponse, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.meetAPIURL, bytes.NewReader([]byte("{}")))
	if err != nil {
		return meetSpaceResponse{}, false, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return meetSpaceResponse{}, false, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return meetSpaceResponse{}, false, err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return meetSpaceResponse{}, true, fmt.Errorf("google meet auth status %d", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return meetSpaceResponse{}, false, fmt.Errorf("google meet api status %d", resp.StatusCode)
	}
	var space meetSpaceResponse
	if err := json.Unmarshal(body, &space); err != nil {
		return meetSpaceResponse{}, false, err
	}
	space.Name = strings.TrimSpace(space.Name)
	space.MeetingCode = strings.TrimSpace(space.MeetingCode)
	space.MeetingURI = strings.TrimSpace(space.MeetingURI)
	if space.Name == "" || space.MeetingCode == "" || !strings.HasPrefix(space.MeetingURI, "https://meet.google.com/") {
		return meetSpaceResponse{}, false, errors.New("invalid google meet space response")
	}
	return space, false, nil
}

func meetingRetryDelay(attempt int) time.Duration {
	switch {
	case attempt <= 1:
		return 30 * time.Second
	case attempt == 2:
		return 2 * time.Minute
	case attempt == 3:
		return 5 * time.Minute
	case attempt == 4:
		return 15 * time.Minute
	default:
		return 30 * time.Minute
	}
}

func (s *Service) recordMeetingFailure(ctx context.Context, bookingID int64, attempts int, terminal bool, code string) {
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	status := MeetingPending
	var nextRetry *time.Time
	if terminal || attempts >= 6 {
		status = MeetingFailed
	} else {
		t := time.Now().UTC().Add(meetingRetryDelay(attempts))
		nextRetry = &t
	}
	_, _ = s.pool.Exec(cleanCtx, `UPDATE booking_teleconsultation_meetings
		SET status=$2, attempts=$3, next_retry_at=$4, last_error=$5, updated_at=clock_timestamp()
		WHERE booking_id=$1 AND status NOT IN ('READY','CANCELLED')`,
		bookingID, status, attempts, nextRetry, code)
}

func (s *Service) GetBookingMeeting(ctx context.Context, workspaceID, bookingID int64) (Meeting, error) {
	var m Meeting
	err := s.pool.QueryRow(ctx, `SELECT booking_id::text, provider, status,
			CASE WHEN status='READY' THEN meeting_url ELSE '' END,
			CASE WHEN status='READY' THEN meeting_code ELSE '' END,
			last_error
		FROM booking_teleconsultation_meetings
		WHERE booking_id=$1 AND workspace_id=$2`, bookingID, workspaceID).
		Scan(&m.BookingID, &m.Provider, &m.Status, &m.MeetingURL, &m.MeetingCode, &m.LastError)
	if errors.Is(err, pgx.ErrNoRows) {
		return Meeting{}, nil
	}
	return m, err
}

// RetryBookingMeeting lets the doctor manually trigger Google Meet link generation for an active teleconsultation booking.
func (s *Service) RetryBookingMeeting(ctx context.Context, userID string, bookingID int64) (Meeting, error) {
	workspaceID, err := s.workspaceIDForUser(ctx, userID)
	if err != nil {
		return Meeting{}, err
	}
	var modality, status string
	err = s.pool.QueryRow(ctx, `SELECT b.clinic_snapshot->>'modality', b.status
		FROM bookings b WHERE b.id=$1 AND b.workspace_id=$2`, bookingID, workspaceID).
		Scan(&modality, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return Meeting{}, api.Failure(404, "BOOKING_NOT_FOUND", "No se encontró la reserva.")
	}
	if err != nil {
		return Meeting{}, err
	}
	if modality != "TELECONSULTATION" {
		return Meeting{}, api.Failure(409, "BOOKING_NOT_TELECONSULTATION", "Solo los turnos de teleconsulta generan enlace de Google Meet.")
	}
	if status == "CANCELLED" || status == "COMPLETED" || status == "NO_SHOW" {
		return Meeting{}, api.Failure(409, "BOOKING_STATE_CONFLICT", "No se puede generar un enlace para un turno finalizado o cancelado.")
	}
	active, err := s.HasActiveConnection(ctx, s.pool, workspaceID)
	if err != nil {
		return Meeting{}, err
	}
	if !active {
		return Meeting{}, api.Failure(409, "GOOGLE_MEET_NOT_CONNECTED", "Vinculá tu cuenta de Google para generar enlaces de Google Meet.")
	}
	_, err = s.pool.Exec(ctx, `INSERT INTO booking_teleconsultation_meetings(booking_id,workspace_id,provider,status,attempts,next_retry_at)
		VALUES($1,$2,'GOOGLE_MEET','PENDING',0,clock_timestamp())
		ON CONFLICT (booking_id) DO UPDATE SET
			status = CASE WHEN booking_teleconsultation_meetings.status='READY' THEN 'READY' ELSE 'PENDING' END,
			next_retry_at = CASE WHEN booking_teleconsultation_meetings.status='READY' THEN NULL ELSE clock_timestamp() END,
			last_error = CASE WHEN booking_teleconsultation_meetings.status='READY' THEN '' ELSE '' END,
			updated_at = clock_timestamp()`, bookingID, workspaceID)
	if err != nil {
		return Meeting{}, err
	}
	m, ensureErr := s.EnsureBookingMeeting(ctx, workspaceID, bookingID)
	if ensureErr != nil {
		if IsReauthRequired(ensureErr) {
			return Meeting{}, api.Failure(409, "GOOGLE_MEET_REAUTH_REQUIRED", "Tu vinculación con Google venció o fue revocada. Volvé a vincular tu cuenta desde Consultorios y teleconsulta.")
		}
		return Meeting{}, api.Failure(502, "GOOGLE_MEET_UNAVAILABLE", "No pudimos generar el enlace de Google Meet en este momento. Reintentá en unos instantes.")
	}
	return m, nil
}

// ProcessPendingOnce processes due pending teleconsultation meetings and cleans expired OAuth states.
func (s *Service) ProcessPendingOnce(ctx context.Context) (int, error) {
	if s == nil {
		return 0, nil
	}
	_, _ = s.pool.Exec(ctx, "DELETE FROM doctor_google_oauth_states WHERE expires_at < clock_timestamp() - interval '1 hour'")

	rows, err := s.pool.Query(ctx, `SELECT m.workspace_id, m.booking_id
		FROM booking_teleconsultation_meetings m
		JOIN bookings b ON b.id=m.booking_id
		JOIN doctor_google_connections g ON g.workspace_id=m.workspace_id
		WHERE m.status='PENDING'
		  AND (m.next_retry_at IS NULL OR m.next_retry_at<=clock_timestamp())
		  AND b.status IN ('CONFIRMED','CHECKED_IN')
		  AND b.end_at>clock_timestamp()
		  AND g.status='ACTIVE'
		ORDER BY COALESCE(m.next_retry_at, m.created_at), m.booking_id
		LIMIT 10`)
	if err != nil {
		return 0, err
	}
	type item struct {
		workspaceID int64
		bookingID   int64
	}
	var batch []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.workspaceID, &it.bookingID); err != nil {
			rows.Close()
			return 0, err
		}
		batch = append(batch, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	processed := 0
	for _, it := range batch {
		if ctx.Err() != nil {
			break
		}
		callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		_, ensureErr := s.EnsureBookingMeeting(callCtx, it.workspaceID, it.bookingID)
		cancel()
		if ensureErr != nil {
			slog.Warn("google meet retry failed", "bookingId", it.bookingID)
		}
		processed++
	}
	return processed, nil
}

// Run starts the background retry loop for pending Google Meet spaces.
func (s *Service) Run(ctx context.Context) {
	if s == nil {
		return
	}
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
			_, _ = s.ProcessPendingOnce(ctx)
		case <-ticker.C:
			_, _ = s.ProcessPendingOnce(ctx)
		}
	}
}
