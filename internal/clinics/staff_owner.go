package clinics

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/syntah/doctorchart-backend-go/internal/api"
	"github.com/syntah/doctorchart-backend-go/internal/billing"
	"github.com/syntah/doctorchart-backend-go/internal/telephone"
)

type staffAccess struct {
	ID                  string   `json:"id"`
	Email               string   `json:"email"`
	Name                string   `json:"name"`
	Phone               string   `json:"phone"`
	Version             string   `json:"version"`
	Active              bool     `json:"active"`
	Activated           bool     `json:"activated"`
	Permissions         []string `json:"permissions"`
	ClinicIDs           []string `json:"clinicIds"`
	SpecialtyContextIDs []int64  `json:"specialtyContextIds"`
}
type staffAccessRequest struct {
	Email               string   `json:"email"`
	Name                string   `json:"name"`
	Phone               *string  `json:"phone"`
	ExpectedVersion     string   `json:"expectedVersion"`
	Permissions         []string `json:"permissions"`
	ClinicIDs           []string `json:"clinicIds"`
	SpecialtyContextIDs []int64  `json:"specialtyContextIds"`
}

func normalizeStaffPhone(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if !strings.HasPrefix(trimmed, "+") {
		return "", field("phone", "INVALID_PHONE")
	}
	phone, valid := telephone.Normalize(trimmed)
	// staff_access requires at least eight digits in its stored E.164 values.
	if !valid || len(phone) < 9 {
		return "", field("phone", "INVALID_PHONE")
	}
	return phone, nil
}
func staffRight(snapshot billing.Snapshot) error {
	if snapshot.SecretaryManagement == nil || !*snapshot.SecretaryManagement || !snapshot.ClinicManagement {
		return api.Failure(403, "SECRETARY_MANAGEMENT_DISABLED", "La cobertura del médico no habilita secretaría.")
	}
	return nil
}
func (s *Service) staffOwnerRoutes(mux *http.ServeMux, wrap func(func(http.ResponseWriter, *http.Request, string) error) http.HandlerFunc) {
	mux.HandleFunc("GET /api/doctorchart/secretaries", wrap(s.staffOwnerList))
	mux.HandleFunc("POST /api/doctorchart/secretaries/invitations", wrap(func(w http.ResponseWriter, r *http.Request, u string) error {
		return s.staffOwnerWrite(w, r, u, "invite")
	}))
	mux.HandleFunc("PUT /api/doctorchart/secretaries/{id}", wrap(func(w http.ResponseWriter, r *http.Request, u string) error {
		return s.staffOwnerWrite(w, r, u, "edit")
	}))
	mux.HandleFunc("DELETE /api/doctorchart/secretaries/{id}", wrap(func(w http.ResponseWriter, r *http.Request, u string) error {
		return s.staffOwnerWrite(w, r, u, "revoke")
	}))
}
func readStaffAccess(ctx context.Context, q scheduleReader, workspace int64) ([]staffAccess, error) {
	rows, err := q.Query(ctx, `
		SELECT a.id::text, a.email, a.name, a.phone, a.version::text, a.active, a.account_id IS NOT NULL, a.permissions,
		       COALESCE(ARRAY(SELECT c.clinic_id::text FROM staff_access_clinics c WHERE c.access_id = a.id ORDER BY c.clinic_id), ARRAY[]::text[]),
		       COALESCE(ARRAY(SELECT s.specialty_context_id FROM staff_access_specialties s WHERE s.access_id = a.id ORDER BY s.specialty_context_id), ARRAY[]::bigint[])
		FROM staff_access a
		WHERE a.workspace_id = $1
		ORDER BY a.email
	`, workspace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []staffAccess{}
	for rows.Next() {
		var a staffAccess
		if err = rows.Scan(&a.ID, &a.Email, &a.Name, &a.Phone, &a.Version, &a.Active, &a.Activated, &a.Permissions, &a.ClinicIDs, &a.SpecialtyContextIDs); err != nil {
			return nil, err
		}
		items = append(items, a)
	}
	return items, rows.Err()
}
func (s *Service) staffOwnerList(w http.ResponseWriter, r *http.Request, user string) error {
	w.Header().Set("Cache-Control", "no-store, private")
	workspace, err := s.workspace(r.Context(), user)
	if err != nil {
		return err
	}
	items, err := readStaffAccess(r.Context(), s.pool, workspace)
	if err != nil {
		return err
	}
	capabilities := map[string]any{"manage": false, "reason": "ENTITLEMENTS_UNAVAILABLE", "validUntil": nil}
	snapshot, e := s.staffRights.ResolveForCapabilities(r.Context(), user)
	if e == nil {
		capabilities["validUntil"] = snapshot.ValidUntil
		if staffRight(snapshot) == nil {
			capabilities["manage"] = true
			capabilities["reason"] = nil
		} else {
			capabilities["reason"] = "SECRETARY_MANAGEMENT_DISABLED"
		}
	}
	api.WriteJSON(w, 200, map[string]any{"serverNow": time.Now().UTC(), "items": items, "capabilities": capabilities})
	return nil
}
func (s *Service) staffOwnerWrite(w http.ResponseWriter, r *http.Request, user, op string) error {
	workspace, err := s.workspace(r.Context(), user)
	if err != nil {
		return err
	}
	var req staffAccessRequest
	var snapshot billing.Snapshot
	if op != "revoke" {
		if err = decodePublic(w, r, &req); err != nil {
			return err
		}
		if !validStaffPermissionsAndScopes(req.Permissions, req.ClinicIDs, req.SpecialtyContextIDs) {
			return api.Invalid("Seleccioná consultorios, especialidades y permisos válidos.")
		}
		snapshot, err = s.staffRights.Resolve(r.Context(), user)
		if err != nil {
			return unavailable()
		}
		if err = staffRight(snapshot); err != nil {
			return err
		}
		if op == "invite" {
			req.Email, err = staffEmail(req.Email)
			if err != nil {
				return err
			}
			req.Name = strings.TrimSpace(req.Name)
			if len([]rune(req.Name)) < 1 || len([]rune(req.Name)) > 160 {
				return api.Invalid("Revisá el nombre.")
			}
		} else if req.Name != "" {
			req.Name = strings.TrimSpace(req.Name)
			if len([]rune(req.Name)) < 1 || len([]rune(req.Name)) > 160 {
				return api.Invalid("Revisá el nombre.")
			}
		}
	}
	if op != "invite" && !opaqueID.MatchString(r.PathValue("id")) {
		return staffForbidden()
	}
	tx, err := s.pool.Begin(r.Context())
	if err != nil {
		return err
	}
	defer tx.Rollback(context.Background())
	if op != "revoke" {
		if err = s.staffRights.Fence(r.Context(), tx, snapshot); err != nil {
			return unavailable()
		}
	}
	if _, err = tx.Exec(r.Context(), "SELECT id FROM doctor_workspaces WHERE id=$1 FOR UPDATE", workspace); err != nil {
		return err
	}
	if op != "revoke" {
		if err = s.staffRights.Fence(r.Context(), tx, snapshot); err != nil {
			return unavailable()
		}
	}
	id := r.PathValue("id")
	var version string
	if op == "invite" {
		id = newOpaqueID()

		var existing, savedPhone string
		var activated, active bool
		err = tx.QueryRow(r.Context(), "SELECT id::text,account_id IS NOT NULL,active,phone FROM staff_access WHERE workspace_id=$1 AND email=$2", workspace, req.Email).Scan(&existing, &activated, &active, &savedPhone)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if activated {
			return api.Failure(409, "STAFF_ACCESS_EXISTS", "La relación ya está activada. Editala desde la lista.")
		}
		if !active {
			if quotaErr := staffSeatAvailable(r.Context(), tx, workspace, snapshot); quotaErr != nil {
				return quotaErr
			}
		}
		rawPhone := ""
		if req.Phone != nil {
			rawPhone = strings.TrimSpace(*req.Phone)
		}
		phone := savedPhone
		if rawPhone != savedPhone {
			phone, err = normalizeStaffPhone(rawPhone)
			if err != nil {
				return err
			}
		}
		if existing != "" {
			id = existing
			if _, err = tx.Exec(r.Context(), "UPDATE staff_invitations SET consumed_at=COALESCE(consumed_at,clock_timestamp()) WHERE access_id=$1", id); err != nil {
				return err
			}
			_, err = tx.Exec(r.Context(), "UPDATE staff_access SET name=$1,permissions=$2,active=true,version=version+1,phone=$4 WHERE id=$3", req.Name, req.Permissions, id, phone)
		} else {
			_, err = tx.Exec(r.Context(), "INSERT INTO staff_access(id,workspace_id,email,name,permissions,phone) VALUES($1,$2,$3,$4,$5,$6)", id, workspace, req.Email, req.Name, req.Permissions, phone)
		}

	} else {
		var active bool
		var savedName, savedPhone string
		err = tx.QueryRow(r.Context(), "SELECT version::text,active,name,phone FROM staff_access WHERE id=$1 AND workspace_id=$2 FOR UPDATE", id, workspace).Scan(&version, &active, &savedName, &savedPhone)
		if errors.Is(err, pgx.ErrNoRows) {
			return staffForbidden()
		}
		if err != nil {
			return err
		}
		if op == "edit" {
			if version != req.ExpectedVersion {
				return api.Failure(409, "VERSION_CONFLICT", "La asignación cambió. Recargá la lista.")
			}
			if !active {
				if err = staffSeatAvailable(r.Context(), tx, workspace, snapshot); err != nil {
					return err
				}
			}
			nextName := savedName
			if req.Name != "" {
				nextName = req.Name
			}
			nextPhone := savedPhone
			if req.Phone != nil {
				rawPhone := strings.TrimSpace(*req.Phone)
				if rawPhone != savedPhone {
					nextPhone, err = normalizeStaffPhone(rawPhone)
					if err != nil {
						return err
					}
				}
			}
			_, err = tx.Exec(r.Context(), "UPDATE staff_access SET name=$1,phone=$2,permissions=$3,active=true,version=version+1 WHERE id=$4", nextName, nextPhone, req.Permissions, id)
		} else {
			_, err = tx.Exec(r.Context(), "UPDATE staff_access SET active=false,version=version+1 WHERE id=$1", id)
		}
	}
	if err != nil {
		return err
	}
	if _, err = tx.Exec(r.Context(), "DELETE FROM staff_access_clinics WHERE access_id=$1", id); err != nil {
		return err
	}
	if _, err = tx.Exec(r.Context(), "DELETE FROM staff_access_specialties WHERE access_id=$1", id); err != nil {
		return err
	}
	if op != "revoke" {
		seen := map[string]bool{}
		for _, clinic := range req.ClinicIDs {
			if _, err = decimal(clinic, true); err != nil {
				return err
			}
			if seen[clinic] {
				return api.Invalid("Consultorio duplicado.")
			}
			seen[clinic] = true
			var valid bool
			if err = tx.QueryRow(r.Context(), "SELECT EXISTS(SELECT 1 FROM clinics WHERE id=$1 AND workspace_id=$2 AND status<>'ARCHIVED')", clinic, workspace).Scan(&valid); err != nil {
				return err
			}
			if !valid {
				return missing()
			}
			if _, err = tx.Exec(r.Context(), "INSERT INTO staff_access_clinics(access_id,workspace_id,clinic_id) VALUES($1,$2,$3)", id, workspace, clinic); err != nil {
				return err
			}
		}
		seenSpec := map[int64]bool{}
		for _, specID := range req.SpecialtyContextIDs {
			if specID <= 0 {
				return api.Invalid("Especialidad inválida.")
			}
			if seenSpec[specID] {
				return api.Invalid("Especialidad duplicada.")
			}
			seenSpec[specID] = true
			var valid bool
			if err = tx.QueryRow(r.Context(), "SELECT EXISTS(SELECT 1 FROM doctor_specialty_contexts WHERE id=$1 AND workspace_id=$2 AND onboarding_completed)", specID, workspace).Scan(&valid); err != nil {
				return err
			}
			if !valid {
				return missing()
			}
			if _, err = tx.Exec(r.Context(), "INSERT INTO staff_access_specialties(access_id,workspace_id,specialty_context_id) VALUES($1,$2,$3)", id, workspace, specID); err != nil {
				return err
			}
		}
	}
	var code string
	expiry := time.Now().UTC().Add(6 * time.Hour)
	if op == "invite" {
		code = staffToken()
		_, err = tx.Exec(r.Context(), "INSERT INTO staff_invitations(token_hash,access_id,expires_at) VALUES($1,$2,$3)", staffHash(code), id, expiry)
	}
	if op == "revoke" {
		_, err = tx.Exec(r.Context(), "UPDATE staff_invitations SET consumed_at=COALESCE(consumed_at,clock_timestamp()) WHERE access_id=$1", id)
	}
	if err != nil {
		return err
	}
	emailQueued := op == "invite" && s.notices != nil
	if emailQueued {
		if err = s.notices.Invitation(r.Context(), tx, id, req.Email, code, s.staffOrigin, expiry); err != nil {
			return err
		}
	}
	if err = staffAudit(r.Context(), tx, "", id, "OWNER_"+strings.ToUpper(op)); err != nil {
		return err
	}
	if err = tx.Commit(r.Context()); err != nil {
		return err
	}
	if op == "invite" {
		api.WriteJSON(w, 201, map[string]any{"id": id, "invitationCode": code, "expiresAt": expiry, "emailQueued": emailQueued})
	} else if op == "revoke" {
		w.WriteHeader(204)
	} else {
		items, e := readStaffAccess(r.Context(), s.pool, workspace)
		if e != nil {
			return e
		}
		for _, a := range items {
			if a.ID == id {
				api.WriteJSON(w, 200, a)
				break
			}
		}
	}
	return nil
}

func staffSeatAvailable(ctx context.Context, tx pgx.Tx, workspace int64, snapshot billing.Snapshot) error {
	p := snapshot.PlanPolicy
	if p == nil || p.MaxSecretaries < 0 {
		return nil
	}
	var used int64
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM staff_access WHERE workspace_id=$1 AND active", workspace).Scan(&used); err != nil {
		return err
	}
	if used >= p.MaxSecretaries {
		return api.Failure(409, "SECRETARY_LIMIT_REACHED", "Se alcanzó el cupo de secretarías activas de tu cobertura.")
	}
	return nil
}
