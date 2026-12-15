package clinics

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/syntah/doctorchart-backend-go/internal/api"
	"github.com/syntah/doctorchart-backend-go/internal/billing"
)

const (
	PermAgendaView         = "view"
	PermAgendaCreate       = "create"
	PermAgendaCancel       = "cancel"
	PermAgendaReschedule   = "reschedule"
	PermAgendaStatus       = "status"
	PermPatientsCreate     = "patients_create"
	PermPatientsView       = "patients_view"
	PermPatientsEdit       = "patients_edit"
	PermPrescriptionsPrint = "prescriptions_print"
	PermSummariesDownload  = "summaries_download"
)

var allStaffPermissions = map[string]struct{}{
	PermAgendaView:         {},
	PermAgendaCreate:       {},
	PermAgendaCancel:       {},
	PermAgendaReschedule:   {},
	PermAgendaStatus:       {},
	PermPatientsCreate:     {},
	PermPatientsView:       {},
	PermPatientsEdit:       {},
	PermPrescriptionsPrint: {},
	PermSummariesDownload:  {},
}

func isAgendaPermission(p string) bool {
	switch p {
	case PermAgendaView, PermAgendaCreate, PermAgendaCancel, PermAgendaReschedule, PermAgendaStatus:
		return true
	default:
		return false
	}
}

func isClinicalPermission(p string) bool {
	switch p {
	case PermPatientsCreate, PermPatientsView, PermPatientsEdit, PermPrescriptionsPrint, PermSummariesDownload:
		return true
	default:
		return false
	}
}

func hasClinicalPermission(permissions []string) bool {
	return slices.ContainsFunc(permissions, isClinicalPermission)
}

func validStaffPermissionsAndScopes(permissions []string, clinicIDs []string, specialtyContextIDs []int64) bool {
	if len(permissions) < 1 || len(permissions) > len(allStaffPermissions) {
		return false
	}
	seen := make(map[string]bool, len(permissions))
	hasAgenda := false
	hasClinical := false
	for _, p := range permissions {
		if seen[p] {
			return false
		}
		if _, ok := allStaffPermissions[p]; !ok {
			return false
		}
		seen[p] = true
		if isAgendaPermission(p) {
			hasAgenda = true
		}
		if isClinicalPermission(p) {
			hasClinical = true
		}
	}
	if hasAgenda && !seen[PermAgendaView] {
		return false
	}
	if (seen[PermPatientsEdit] || seen[PermPrescriptionsPrint] || seen[PermSummariesDownload]) && !seen[PermPatientsView] {
		return false
	}
	if hasAgenda {
		if len(clinicIDs) < 1 || len(clinicIDs) > 100 {
			return false
		}
	} else if len(clinicIDs) != 0 {
		return false
	}
	if hasClinical {
		if len(specialtyContextIDs) < 1 || len(specialtyContextIDs) > 100 {
			return false
		}
	} else if len(specialtyContextIDs) != 0 {
		return false
	}
	return true
}

// StaffClinicalGrant is the verified authorization context for a delegated clinical operation.
type StaffClinicalGrant struct {
	AccountID          string
	AccessID           string
	OwnerID            string
	WorkspaceID        int64
	SpecialtyContextID int64
	Permissions        []string
	Plan               string
	ValidUntil         time.Time
}

func (g *StaffClinicalGrant) Has(permission string) bool {
	return g != nil && slices.Contains(g.Permissions, permission)
}

// StaffEnabled reports whether delegated secretary routes are enabled on this service.
func (s *Service) StaffEnabled() bool {
	return s != nil && s.staffEnabled
}

func staffPlanFromSnapshot(snapshot billing.Snapshot) string {
	if snapshot.MaxClinics != nil && *snapshot.MaxClinics == -1 {
		return "UNLIMITED"
	}
	if snapshot.PlanPolicy != nil && (snapshot.PlanPolicy.MaxAppointments == -1 || snapshot.PlanPolicy.MaxSecretaries == -1) {
		return "UNLIMITED"
	}
	if snapshot.PlanPolicy != nil && (snapshot.PlanPolicy.TeleconsultationEnabled || snapshot.PlanPolicy.MaxSecretaries > 1) {
		return "PRO"
	}
	if snapshot.MaxClinics != nil && *snapshot.MaxClinics > 1 {
		return "PRO"
	}
	return "BASIC"
}

// AuthorizeStaffClinical verifies the secretary's cookie session, CSRF token (on writes),
// owner commercial entitlements, active delegation, required permission(s), and assigned specialty context.
func (s *Service) AuthorizeStaffClinical(r *http.Request, requiredAny []string, specialtyContextID int64) (*StaffClinicalGrant, error) {
	if !s.StaffEnabled() {
		return nil, api.Failure(404, "NOT_FOUND", "La ruta solicitada no existe.")
	}
	if specialtyContextID <= 0 {
		return nil, api.Invalid("El contexto clínico no es válido.")
	}
	mutate := r.Method != http.MethodGet && r.Method != http.MethodHead
	session, err := s.staffSession(r, mutate)
	if err != nil {
		return nil, err
	}
	owner := r.PathValue("ownerId")
	if owner == "" || len(owner) > 100 {
		return nil, staffForbidden()
	}
	var accessID string
	err = s.pool.QueryRow(r.Context(), `
		SELECT a.id::text
		FROM staff_access a
		JOIN doctor_workspaces w ON w.id = a.workspace_id
		WHERE a.account_id = $1 AND w.user_id = $2 AND a.active
	`, session.ID, owner).Scan(&accessID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, staffForbidden()
	}
	if err != nil {
		return nil, err
	}
	snapshot, err := s.staffRights.Resolve(r.Context(), owner)
	if err != nil {
		return nil, unavailable()
	}
	tx, err := s.pool.Begin(r.Context())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(context.Background())
	if err = s.staffRights.Fence(r.Context(), tx, snapshot); err != nil {
		return nil, unavailable()
	}
	if err = staffRight(snapshot); err != nil {
		return nil, err
	}
	var workspaceID int64
	if err = tx.QueryRow(r.Context(), "SELECT id FROM doctor_workspaces WHERE user_id=$1 FOR SHARE", owner).Scan(&workspaceID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, staffForbidden()
		}
		return nil, err
	}
	if _, err = tx.Exec(r.Context(), "SELECT id FROM staff_accounts WHERE id=$1 FOR SHARE", session.ID); err != nil {
		return nil, err
	}
	var valid bool
	if err = tx.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM staff_sessions WHERE token_hash=$1 AND account_id=$2 AND revoked_at IS NULL AND expires_at>clock_timestamp())`, session.hash, session.ID).Scan(&valid); err != nil {
		return nil, err
	}
	if !valid {
		return nil, staffUnauth()
	}
	var permissions []string
	err = tx.QueryRow(r.Context(), "SELECT permissions FROM staff_access WHERE id=$1 AND workspace_id=$2 AND account_id=$3 AND active", accessID, workspaceID, session.ID).Scan(&permissions)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, staffForbidden()
	}
	if err != nil {
		return nil, err
	}
	allowed := false
	for _, perm := range requiredAny {
		if slices.Contains(permissions, perm) {
			allowed = true
			break
		}
	}
	if !allowed {
		return nil, staffForbidden()
	}
	if err = tx.QueryRow(r.Context(), `
		SELECT EXISTS(
			SELECT 1
			FROM staff_access_specialties x
			JOIN doctor_specialty_contexts sc ON sc.id = x.specialty_context_id AND sc.workspace_id = x.workspace_id
			WHERE x.access_id = $1 AND x.workspace_id = $2 AND x.specialty_context_id = $3 AND sc.onboarding_completed
		)
	`, accessID, workspaceID, specialtyContextID).Scan(&valid); err != nil {
		return nil, err
	}
	if !valid {
		return nil, staffForbidden()
	}
	return &StaffClinicalGrant{
		AccountID:          session.ID,
		AccessID:           accessID,
		OwnerID:            owner,
		WorkspaceID:        workspaceID,
		SpecialtyContextID: specialtyContextID,
		Permissions:        slices.Clone(permissions),
		Plan:               staffPlanFromSnapshot(snapshot),
		ValidUntil:         snapshot.ValidUntil,
	}, nil
}

// AuditStaffEvent records a delegated security/activity event for a staff account.
func (s *Service) AuditStaffEvent(ctx context.Context, accountID, accessID, kind string) {
	if s == nil || s.pool == nil || kind == "" {
		return
	}
	_, _ = s.pool.Exec(ctx, "INSERT INTO staff_security_events(account_id,access_id,kind) VALUES(NULLIF($1,'')::uuid,NULLIF($2,'')::uuid,$3)", accountID, accessID, kind)
}
