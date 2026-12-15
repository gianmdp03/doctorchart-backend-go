package clinical

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/syntah/doctorchart-backend-go/internal/api"
	"github.com/syntah/doctorchart-backend-go/internal/clinics"
	"github.com/syntah/doctorchart-backend-go/internal/wizard"
)

// StaffAuthorizer verifies delegated secretary requests against clinics staff auth & entitlements.
type StaffAuthorizer interface {
	StaffEnabled() bool
	AuthorizeStaffClinical(r *http.Request, requiredAny []string, specialtyContextID int64) (*clinics.StaffClinicalGrant, error)
	AuditStaffEvent(ctx context.Context, accountID, accessID, kind string)
}

func (s *Service) staffHandle(
	mux *http.ServeMux,
	auth StaffAuthorizer,
	pattern string,
	requiredAny []string,
	fn func(http.ResponseWriter, *http.Request, *clinics.StaffClinicalGrant),
) {
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store, private")
		w.Header().Set("Referrer-Policy", "no-referrer")
		values := r.URL.Query()["specialtyContextId"]
		if len(values) != 1 || values[0] == "" {
			api.WriteError(w, api.Failure(400, "SPECIALTY_CONTEXT_REQUIRED", "Indicá el contexto clínico de la solicitud."))
			return
		}
		contextID, err := strconv.ParseInt(values[0], 10, 64)
		if err != nil || contextID <= 0 {
			api.WriteError(w, api.Invalid("El contexto clínico no es válido."))
			return
		}
		grant, err := auth.AuthorizeStaffClinical(r, requiredAny, contextID)
		if err != nil {
			if failure, ok := err.(*api.Error); ok && (failure.Status == 401 || failure.Status == 403) {
				auth.AuditStaffEvent(r.Context(), "", "", "AUTH_REJECTED")
			}
			api.WriteError(w, err)
			return
		}
		doctorName := s.staffDoctorDisplayName(r.Context(), grant.WorkspaceID)
		ownerIdentity := api.Identity{
			UserID:       grant.OwnerID,
			Roles:        []string{"ROLE_COMPANY"},
			Plan:         grant.Plan,
			ClinicalName: doctorName,
		}
		ctx := api.WithUser(r.Context(), ownerIdentity)
		ctx = api.WithSpecialtyContext(ctx, contextID)
		setup, err := s.workspaces.Setup(ctx, grant.OwnerID)
		if err != nil {
			api.WriteError(w, err)
			return
		}
		if setup == nil {
			api.WriteError(w, api.Failure(404, "SPECIALTY_CONTEXT_NOT_FOUND", "El contexto clínico no está disponible."))
			return
		}
		if !setup.Completed || len(setup.Definition) == 0 {
			api.WriteError(w, api.Failure(409, "ONBOARDING_REQUIRED", "Terminá la configuración de esta especialidad antes de atender."))
			return
		}
		fn(w, r.WithContext(ctx), grant)
	})
}

func (s *Service) staffDoctorDisplayName(ctx context.Context, workspaceID int64) string {
	var name string
	if err := s.pool.QueryRow(ctx, "SELECT COALESCE(NULLIF(btrim(name), ''), '') FROM booking_publications WHERE workspace_id=$1", workspaceID).Scan(&name); err == nil {
		return name
	}
	return ""
}

// StaffRoutes registers delegated secretary clinical and document endpoints under /api/doctorchart/staff/owners/{ownerId}.
func (s *Service) StaffRoutes(mux *http.ServeMux, auth StaffAuthorizer) {
	if auth == nil || !auth.StaffEnabled() {
		return
	}
	const base = "/api/doctorchart/staff/owners/{ownerId}"

	s.staffHandle(mux, auth, "GET "+base+"/patient-form", []string{clinics.PermPatientsCreate, clinics.PermPatientsEdit}, func(w http.ResponseWriter, r *http.Request, grant *clinics.StaffClinicalGrant) {
		setup, err := s.workspaces.Setup(r.Context(), grant.OwnerID)
		if err != nil {
			api.WriteError(w, err)
			return
		}
		api.WriteJSON(w, http.StatusOK, setup)
	})

	s.staffHandle(mux, auth, "GET "+base+"/patients", []string{clinics.PermPatientsView}, func(w http.ResponseWriter, r *http.Request, grant *clinics.StaffClinicalGrant) {
		query := cloneQueryWithout(r.URL.Query(), "disease")
		if f := query.Get("filter"); f == "VACCINE_PENDING" || f == "PENDING_VACCINE" {
			query.Del("filter")
		}
		value, err := s.ListPatients(r.Context(), grant.OwnerID, query)
		if err != nil {
			api.WriteError(w, err)
			return
		}
		if page, ok := value.(map[string]any); ok {
			if items, ok := page["content"].([]PatientList); ok {
				sanitized := make([]PatientList, len(items))
				for i, item := range items {
					item.Encounters = 0
					item.LastDate = nil
					item.LastEncounterDisease = nil
					item.Pending = false
					sanitized[i] = item
				}
				page["content"] = sanitized
			}
		}
		api.WriteJSON(w, http.StatusOK, value)
	})

	s.staffHandle(mux, auth, "POST "+base+"/patients/check-dni", []string{clinics.PermPatientsCreate, clinics.PermPatientsEdit}, func(w http.ResponseWriter, r *http.Request, grant *clinics.StaffClinicalGrant) {
		request, err := api.Decode(w, r)
		if err == nil {
			err = api.Only(request, "nationalId")
		}
		if err != nil {
			api.WriteError(w, err)
			return
		}
		dni, _ := request["nationalId"].(string)
		if !wizard.ValidNationalID(dni) {
			api.WriteError(w, api.Invalid("Ingresá un DNI de 6 a 8 dígitos, sin puntos."))
			return
		}
		ctx := r.Context()
		var patientID *int64
		err = s.transaction(ctx, true, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT (
				SELECT id FROM patients
				WHERE user_id=$1 AND specialty_context_id=$2 AND national_id=$3 AND annulled_at IS NULL
			)`, grant.OwnerID, grant.SpecialtyContextID, strings.TrimSpace(dni)).Scan(&patientID)
		})
		if err != nil {
			api.WriteError(w, err)
			return
		}
		duplicate := patientID != nil
		var visibleID *int64
		if grant.Has(clinics.PermPatientsView) {
			visibleID = patientID
		}
		api.WriteJSON(w, http.StatusOK, struct {
			Duplicate bool   `json:"duplicate"`
			PatientID *int64 `json:"patientId"`
		}{Duplicate: duplicate, PatientID: visibleID})
	})

	s.staffHandle(mux, auth, "POST "+base+"/patients", []string{clinics.PermPatientsCreate}, func(w http.ResponseWriter, r *http.Request, grant *clinics.StaffClinicalGrant) {
		request, err := api.Decode(w, r)
		if err != nil {
			api.WriteError(w, err)
			return
		}
		p, err := s.CreatePatient(r.Context(), api.User(r.Context()), request)
		if err != nil {
			api.WriteError(w, err)
			return
		}
		auth.AuditStaffEvent(r.Context(), grant.AccountID, grant.AccessID, "PATIENT_CREATED")
		if grant.Has(clinics.PermPatientsView) {
			api.WriteJSON(w, http.StatusCreated, sanitizeStaffPatient(p, grant.Has(clinics.PermPatientsEdit)))
			return
		}
		api.WriteJSON(w, http.StatusCreated, map[string]any{
			"id":                 p.ID,
			"specialtyContextId": p.ContextID,
			"fullName":           p.FullName,
			"created":            true,
		})
	})

	s.staffHandle(mux, auth, "GET "+base+"/patients/{patientId}", []string{clinics.PermPatientsView}, func(w http.ResponseWriter, r *http.Request, grant *clinics.StaffClinicalGrant) {
		id, err := pathID(r, "patientId")
		if err != nil {
			api.WriteError(w, err)
			return
		}
		p, err := s.GetPatient(r.Context(), grant.OwnerID, id)
		if err != nil {
			api.WriteError(w, err)
			return
		}
		api.WriteJSON(w, http.StatusOK, sanitizeStaffPatient(p, grant.Has(clinics.PermPatientsEdit)))
	})

	s.staffHandle(mux, auth, "PUT "+base+"/patients/{patientId}", []string{clinics.PermPatientsEdit}, func(w http.ResponseWriter, r *http.Request, grant *clinics.StaffClinicalGrant) {
		id, err := pathID(r, "patientId")
		if err != nil {
			api.WriteError(w, err)
			return
		}
		request, err := api.Decode(w, r)
		if err != nil {
			api.WriteError(w, err)
			return
		}
		p, err := s.UpdatePatient(r.Context(), grant.OwnerID, id, request)
		if err != nil {
			api.WriteError(w, err)
			return
		}
		auth.AuditStaffEvent(r.Context(), grant.AccountID, grant.AccessID, "PATIENT_UPDATED")
		api.WriteJSON(w, http.StatusOK, sanitizeStaffPatient(p, true))
	})

	s.staffHandle(mux, auth, "GET "+base+"/patients/{patientId}/prescriptions", []string{clinics.PermPrescriptionsPrint}, func(w http.ResponseWriter, r *http.Request, grant *clinics.StaffClinicalGrant) {
		id, err := pathID(r, "patientId")
		if err != nil {
			api.WriteError(w, err)
			return
		}
		result := []Prescription{}
		err = s.transaction(r.Context(), true, func(tx pgx.Tx) error {
			ctx := r.Context()
			if err := s.prescriptionAccess(ctx, tx, grant.OwnerID, id); err != nil {
				return err
			}
			rows, err := tx.Query(ctx, `SELECT id,patient_id,author_user_id,created_at,type,diagnosis_description,general_instructions,issuance_zone FROM patient_prescription_records WHERE annulled_at IS NULL AND patient_id=$1 AND author_user_id=$2 ORDER BY created_at DESC,id DESC`, id, grant.OwnerID)
			if err != nil {
				return err
			}
			for rows.Next() {
				var p Prescription
				var date time.Time
				if err := rows.Scan(&p.ID, &p.PatientID, &p.Author, &date, &p.Type, &p.Diagnosis, &p.Instructions, &p.IssuanceZone); err != nil {
					rows.Close()
					return err
				}
				p.Created = api.FormatInstant(date)
				result = append(result, p)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			for i := range result {
				if err := prescriptionChildren(ctx, tx, &result[i]); err != nil {
					return err
				}
			}
			return nil
		})
		clinicalReply(w, result, err, http.StatusOK)
	})

	s.staffHandle(mux, auth, "GET "+base+"/patients/{patientId}/prescriptions/{recordId}/pdf", []string{clinics.PermPrescriptionsPrint}, func(w http.ResponseWriter, r *http.Request, grant *clinics.StaffClinicalGrant) {
		patientID, id, err := pathIDPair(r, "patientId", "recordId")
		if err != nil {
			api.WriteError(w, err)
			return
		}
		doc, err := s.printableWithSignature(r.Context(), grant.OwnerID, patientID, id, false, "DEFAULT", nil)
		if err != nil {
			api.WriteError(w, err)
			return
		}
		result, err := s.printPDF(doc, r.URL.Query())
		if err != nil {
			api.WriteError(w, err)
			return
		}
		auth.AuditStaffEvent(r.Context(), grant.AccountID, grant.AccessID, "PRESCRIPTION_PRINTED")
		writeInlinePDF(w, fmt.Sprintf("receta-%d.pdf", id), result)
	})

	s.staffHandle(mux, auth, "GET "+base+"/patients/{patientId}/clinical-summaries", []string{clinics.PermSummariesDownload}, func(w http.ResponseWriter, r *http.Request, grant *clinics.StaffClinicalGrant) {
		patientID, err := pathID(r, "patientId")
		if err != nil {
			api.WriteError(w, err)
			return
		}
		items, err := s.ListClinicalSummaries(r.Context(), grant.OwnerID, patientID)
		clinicalReply(w, items, err, http.StatusOK)
	})

	s.staffHandle(mux, auth, "GET "+base+"/patients/{patientId}/clinical-summaries/{summaryId}/pdf", []string{clinics.PermSummariesDownload}, func(w http.ResponseWriter, r *http.Request, grant *clinics.StaffClinicalGrant) {
		patientID, id, err := pathIDPair(r, "patientId", "summaryId")
		if err != nil {
			api.WriteError(w, err)
			return
		}
		pdfBytes, filename, _, err := s.ClinicalSummaryPDF(r.Context(), api.User(r.Context()), patientID, id, "DEFAULT", nil)
		if err != nil {
			api.WriteError(w, err)
			return
		}
		auth.AuditStaffEvent(r.Context(), grant.AccountID, grant.AccessID, "SUMMARY_DOWNLOADED")
		writeInlinePDF(w, filename, pdfBytes)
	})
}

func cloneQueryWithout(q url.Values, excluded ...string) url.Values {
	out := make(url.Values, len(q))
	for k, vals := range q {
		skip := false
		for _, ex := range excluded {
			if k == ex {
				skip = true
				break
			}
		}
		if !skip {
			cp := make([]string, len(vals))
			copy(cp, vals)
			out[k] = cp
		}
	}
	return out
}

func sanitizeStaffPatient(p Patient, includeFormForEdit bool) Patient {
	p.Measurements = nil
	if !includeFormForEdit {
		p.Values = nil
		p.Results = nil
		p.Snapshot = nil
		p.Personal = nil
	}
	return p
}
