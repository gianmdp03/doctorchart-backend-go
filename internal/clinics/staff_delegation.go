package clinics

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/syntah/doctorchart-backend-go/internal/api"
	"github.com/syntah/doctorchart-backend-go/internal/billing"
)

type staffKey struct{}
type staffAdmission struct {
	validUntil                       time.Time
	session                          staffSession
	owner, access, operation, clinic string
}

func staffFrom(ctx context.Context) *staffAdmission {
	a, _ := ctx.Value(staffKey{}).(*staffAdmission)
	return a
}

// Runs under the M4 workspace lock, after the commercial fence; permission
// removal and booking mutations therefore cannot pass one another unnoticed.
func (a *staffAdmission) check(ctx context.Context, tx pgx.Tx, workspace int64, snapshot billing.Snapshot, previous Booking, request bookingRequest) error {
	if err := staffRight(snapshot); err != nil {
		return err
	}
	var valid bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM staff_sessions WHERE token_hash=$1 AND account_id=$2 AND revoked_at IS NULL AND expires_at>clock_timestamp())`, a.session.hash, a.session.ID).Scan(&valid); err != nil {
		return err
	}
	if !valid {
		return staffUnauth()
	}
	// Hold the account row so recovery/password change cannot revoke a session
	// concurrently between its check and committing this operation.
	if _, err := tx.Exec(ctx, "SELECT id FROM staff_accounts WHERE id=$1 FOR SHARE", a.session.ID); err != nil {
		return err
	}
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM staff_sessions WHERE token_hash=$1 AND revoked_at IS NULL AND expires_at>clock_timestamp())`, a.session.hash).Scan(&valid); err != nil {
		return err
	}
	if !valid {
		return staffUnauth()
	}
	var permissions []string
	err := tx.QueryRow(ctx, "SELECT permissions FROM staff_access WHERE id=$1 AND workspace_id=$2 AND account_id=$3 AND active", a.access, workspace, a.session.ID).Scan(&permissions)
	if errors.Is(err, pgx.ErrNoRows) {
		return staffForbidden()
	}
	if err != nil {
		return err
	}
	if a.operation != "" && !slices.Contains(permissions, a.operation) {
		return staffForbidden()
	}
	clinics := []string{}
	if a.clinic != "" {
		clinics = append(clinics, a.clinic)
	}
	if previous.ID != "" {
		clinics = append(clinics, previous.ClinicID)
	}
	if request.ClinicID != "" {
		clinics = append(clinics, request.ClinicID)
	}
	for _, clinic := range clinics {
		if _, err = decimal(clinic, true); err != nil {
			return err
		}
		if err = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM staff_access_clinics a JOIN clinics c ON c.id=a.clinic_id WHERE a.access_id=$1 AND a.clinic_id=$2 AND c.workspace_id=$3 AND c.status<>'ARCHIVED')", a.access, clinic, workspace).Scan(&valid); err != nil {
			return err
		}
		if !valid {
			return missing()
		}
	}
	if request.PatientID != nil {
		return staffForbidden()
	}
	return nil
}
func staffBookingDocument(raw json.RawMessage) (map[string]any, error) {
	var b map[string]any
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, err
	}
	document := staffFields(b, "id", "clinicId", "start", "end", "status", "version",
		"attendeeName", "contactName", "contactPhone", "createdAt", "updatedAt", "specialtyContextId", "rescheduleResponse")
	if clinic, ok := b["clinicSnapshot"].(map[string]any); ok {
		document["clinicSnapshot"] = staffFields(clinic, "name", "timezone", "modality")
	}
	if specialty, ok := b["specialty"].(map[string]any); ok {
		document["specialty"] = staffFields(specialty, "id", "code", "name")
	}
	return document, nil
}
func staffFields(source map[string]any, keys ...string) map[string]any {
	result := make(map[string]any, len(keys))
	for _, key := range keys {
		if value, ok := source[key].(string); ok {
			result[key] = value
		}
	}
	return result
}

func (s *Service) staffReadTx(r *http.Request, a *staffAdmission) (pgx.Tx, error) {
	snapshot, err := s.staffRights.Resolve(r.Context(), a.owner)
	if err != nil {
		return nil, unavailable()
	}
	a.validUntil = snapshot.ValidUntil
	tx, err := s.pool.Begin(r.Context())
	if err != nil {
		return nil, err
	}
	fail := func(err error) (pgx.Tx, error) { _ = tx.Rollback(context.Background()); return nil, err }
	if err = s.staffRights.Fence(r.Context(), tx, snapshot); err != nil {
		return fail(unavailable())
	}
	var workspace int64
	if err = tx.QueryRow(r.Context(), "SELECT id FROM doctor_workspaces WHERE user_id=$1 FOR SHARE", a.owner).Scan(&workspace); err != nil {
		return fail(err)
	}
	if err = a.check(r.Context(), tx, workspace, snapshot, Booking{}, bookingRequest{}); err != nil {
		return fail(err)
	}
	return tx, nil
}
func (s *Service) staffDelegatedRoutes(mux *http.ServeMux, wrap func(func(http.ResponseWriter, *http.Request) error) http.HandlerFunc) {
	mux.HandleFunc("GET "+staffBase+"/assignments", wrap(s.staffAssignments))
	base := staffBase + "/owners/{ownerId}"
	mux.HandleFunc("GET "+base+"/clinics/{clinicId}/bookings", wrap(s.staffBookings))
	mux.HandleFunc("GET "+base+"/clinics/{clinicId}/booking-form", wrap(s.getStaffBookingForm))
	mux.HandleFunc("GET "+base+"/clinics/{clinicId}/availability", wrap(func(w http.ResponseWriter, r *http.Request) error {
		a, err := s.staffAdmission(r, "view")
		if err != nil {
			return err
		}
		a.clinic = r.PathValue("clinicId")
		r.SetPathValue("id", a.clinic)
		// availabilityFor performs the authorization again inside its read lock.
		return s.availability(w, r.WithContext(context.WithValue(r.Context(), staffKey{}, a)), a.owner)
	}))
	for _, route := range []struct{ pattern, op string }{{"POST " + base + "/bookings", "create"}, {"PATCH " + base + "/bookings/{id}/status", "status"}, {"POST " + base + "/bookings/{id}/reschedule", "reschedule"}} {
		mux.HandleFunc(route.pattern, wrap(func(w http.ResponseWriter, r *http.Request) error { return s.staffMutate(w, r, route.op) }))
	}
}
func (s *Service) staffAdmission(r *http.Request, op string) (*staffAdmission, error) {
	session, err := s.staffSession(r, r.Method != "GET")
	if err != nil {
		return nil, err
	}
	owner := r.PathValue("ownerId")
	if owner == "" || len(owner) > 100 {
		return nil, staffForbidden()
	}
	var access string
	err = s.pool.QueryRow(r.Context(), "SELECT a.id::text FROM staff_access a JOIN doctor_workspaces w ON w.id=a.workspace_id WHERE a.account_id=$1 AND w.user_id=$2 AND a.active", session.ID, owner).Scan(&access)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, staffForbidden()
	}
	if err != nil {
		return nil, err
	}
	return &staffAdmission{session: session, owner: owner, access: access, operation: op}, nil
}
func (s *Service) staffMutate(w http.ResponseWriter, r *http.Request, op string) error {
	a, err := s.staffAdmission(r, op)
	if err != nil {
		return err
	}
	request, key, hash, err := decodeBooking(w, r, op)
	if err != nil {
		return err
	}
	var previous Booking
	if op != "create" {
		if _, err = decimal(r.PathValue("id"), true); err != nil {
			return err
		}
		previous = Booking{ID: r.PathValue("id")}
	}
	if op == "status" && request.Status == "CANCELLED" {
		a.operation = "cancel"
	}
	if request.PatientID != nil {
		return staffForbidden()
	}
	key = "staff:" + staffHash(a.session.ID+":"+a.access+":"+key)
	r = r.WithContext(context.WithValue(r.Context(), staffKey{}, a))
	return s.applyBooking(w, r, a.owner, op, previous, request, key, hash, nil)
}
func (s *Service) staffBookings(w http.ResponseWriter, r *http.Request) error {
	a, err := s.staffAdmission(r, "view")
	if err != nil {
		return err
	}
	a.clinic = r.PathValue("clinicId")
	q := r.URL.Query()
	for key, values := range q {
		if len(values) != 1 || key != "from" && key != "to" && key != "page" && key != "size" {
			return api.Invalid("Consulta inválida.")
		}
	}
	from, err := bookingInstant(q.Get("from"))
	if err != nil {
		return err
	}
	to, err := bookingInstant(q.Get("to"))
	if err != nil || !to.After(from) || to.Sub(from) > 93*24*time.Hour {
		return api.Invalid("Rango inválido.")
	}
	page, size := int64(0), int64(100)
	if q.Has("page") {
		page, err = decimal(q.Get("page"), false)
		if err != nil {
			return err
		}
	}
	if q.Has("size") {
		size, err = decimal(q.Get("size"), true)
		if err != nil {
			return err
		}
	}
	if size > 100 || page > math.MaxInt64/size {
		return api.Invalid("Paginación inválida.")
	}
	tx, err := s.staffReadTx(r, a)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.Background())
	rows, err := tx.Query(r.Context(), "SELECT "+bookingColumns+" FROM bookings b WHERE clinic_id=$1 AND start_at<$3 AND end_at>$2 ORDER BY start_at,id LIMIT $4 OFFSET $5", a.clinic, from, to, size+1, page*size)
	if err != nil {
		return err
	}
	items := []map[string]any{}
	for rows.Next() {
		b, e := scanBooking(rows)
		if e != nil {
			rows.Close()
			return e
		}
		raw, _ := json.Marshal(b)
		doc, e := staffBookingDocument(raw)
		if e != nil {
			rows.Close()
			return e
		}
		items = append(items, doc)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	more := len(items) > int(size)
	if more {
		items = items[:size]
	}
	api.WriteJSON(w, 200, map[string]any{"items": items, "page": page, "size": size, "hasMore": more})
	return nil
}
func (s *Service) staffAssignments(w http.ResponseWriter, r *http.Request) error {
	session, err := s.staffSession(r, false)
	if err != nil {
		return err
	}
	rows, err := s.pool.Query(r.Context(), `
		SELECT w.user_id, a.id::text, COALESCE(NULLIF(btrim(p.name), ''), 'Profesional asignado')
		FROM staff_access a
		JOIN doctor_workspaces w ON w.id = a.workspace_id
		LEFT JOIN booking_publications p ON p.workspace_id = a.workspace_id
		WHERE a.account_id = $1 AND a.active
		ORDER BY a.id
		LIMIT 100
	`, session.ID)
	if err != nil {
		return err
	}
	type relation struct{ owner, id, doctorName string }
	relations := []relation{}
	for rows.Next() {
		var rel relation
		if err = rows.Scan(&rel.owner, &rel.id, &rel.doctorName); err != nil {
			rows.Close()
			return err
		}
		relations = append(relations, rel)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	items := []map[string]any{}
	doctors := []map[string]any{}
	unavailableOwners := []map[string]any{}
	for _, rel := range relations {
		a := &staffAdmission{session: session, owner: rel.owner, access: rel.id, operation: ""}
		tx, e := s.staffReadTx(r, a)
		if e != nil {
			if failure, ok := e.(*api.Error); ok && (failure.Status == 403 || failure.Status == 401) {
				if failure.Code == "SECRETARY_MANAGEMENT_DISABLED" {
					unavailableOwners = append(unavailableOwners, map[string]any{
						"ownerId":    rel.owner,
						"doctorName": rel.doctorName,
						"reason":     failure.Code,
					})
				}
				continue
			}
			return e
		}
		var permissions []string
		if e = tx.QueryRow(r.Context(), "SELECT permissions FROM staff_access WHERE id=$1", rel.id).Scan(&permissions); e != nil {
			tx.Rollback(context.Background())
			return e
		}
		doctorClinics := []map[string]any{}
		if slices.Contains(permissions, PermAgendaView) {
			clinics, ce := tx.Query(r.Context(), `
				SELECT c.id::text, c.name, c.timezone, c.modality
				FROM staff_access_clinics x
				JOIN clinics c ON c.id = x.clinic_id
				WHERE x.access_id = $1 AND c.status <> 'ARCHIVED'
				ORDER BY c.id
			`, rel.id)
			if ce != nil {
				tx.Rollback(context.Background())
				return ce
			}
			for clinics.Next() {
				var id, name, zone, modality string
				if ce = clinics.Scan(&id, &name, &zone, &modality); ce != nil {
					break
				}
				clinicDoc := map[string]any{
					"ownerId": rel.owner, "accessId": rel.id, "clinicId": id, "clinicName": name,
					"doctorName": rel.doctorName, "timezone": zone, "modality": modality,
					"permissions": permissions, "validUntil": a.validUntil,
				}
				items = append(items, clinicDoc)
				doctorClinics = append(doctorClinics, map[string]any{
					"clinicId": id, "clinicName": name, "timezone": zone, "modality": modality,
				})
			}
			if ce == nil {
				ce = clinics.Err()
			}
			clinics.Close()
			if ce != nil {
				tx.Rollback(context.Background())
				return ce
			}
		}
		doctorSpecialties := []map[string]any{}
		if hasClinicalPermission(permissions) {
			specs, se := tx.Query(r.Context(), `
				SELECT sc.id, sc.specialty_id, sp.code, sp.display_name
				FROM staff_access_specialties x
				JOIN doctor_specialty_contexts sc ON sc.id = x.specialty_context_id AND sc.workspace_id = x.workspace_id
				JOIN specialties sp ON sp.id = sc.specialty_id
				WHERE x.access_id = $1 AND sc.onboarding_completed
				ORDER BY sp.display_name, sc.id
			`, rel.id)
			if se != nil {
				tx.Rollback(context.Background())
				return se
			}
			for specs.Next() {
				var contextID, specialtyID int64
				var code, name string
				if se = specs.Scan(&contextID, &specialtyID, &code, &name); se != nil {
					break
				}
				doctorSpecialties = append(doctorSpecialties, map[string]any{
					"id":          contextID,
					"specialtyId": specialtyID,
					"code":        code,
					"name":        name,
				})
			}
			if se == nil {
				se = specs.Err()
			}
			specs.Close()
			if se != nil {
				tx.Rollback(context.Background())
				return se
			}
		}
		tx.Rollback(context.Background())
		if len(doctorClinics) > 0 || len(doctorSpecialties) > 0 {
			doctors = append(doctors, map[string]any{
				"ownerId":     rel.owner,
				"accessId":    rel.id,
				"doctorName":  rel.doctorName,
				"permissions": permissions,
				"validUntil":  a.validUntil,
				"clinics":     doctorClinics,
				"specialties": doctorSpecialties,
			})
		}
	}
	api.WriteJSON(w, 200, map[string]any{
		"serverNow":   time.Now().UTC(),
		"items":       items,
		"doctors":     doctors,
		"unavailable": unavailableOwners,
	})
	return nil
}
