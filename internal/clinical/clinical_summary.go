package clinical

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/syntah/doctorchart-backend-go/internal/api"
	"github.com/syntah/doctorchart-backend-go/internal/wizard"
)

const (
	maxSummaryLabelLength     = 120
	maxSummaryTitleLength     = 160
	maxSummaryLocationLength  = 120
	maxSummaryDiagnosisLength = 20000
	maxSummaryIllnessLength   = 40000
	maxSummaryTreatmentLength = 20000
	defaultSummaryDocTitle    = "Resumen de Historia Clínica"
)

// ClinicalSummaryDocument stores an editable, reusable summary of a patient's history.
type ClinicalSummaryDocument struct {
	ID                 int64  `json:"id"`
	PatientID          int64  `json:"patientId"`
	ContextID          int64  `json:"specialtyContextId"`
	Author             string `json:"authorUserId"`
	Label              string `json:"label"`
	DocumentTitle      string `json:"documentTitle"`
	Location           string `json:"location"`
	IncludePerinatal   bool   `json:"includePerinatal"`
	DiagnosisText      string `json:"diagnosisText"`
	PresentIllnessText string `json:"presentIllnessText"`
	TreatmentText      string `json:"treatmentText"`
	CreatedAt          string `json:"createdAt"`
	UpdatedAt          string `json:"updatedAt"`
	Version            int64  `json:"version"`
}

const clinicalSummaryColumns = "id,patient_id,specialty_context_id,author_user_id,label,document_title,location,include_perinatal,diagnosis_text,present_illness_text,treatment_text,created_at,updated_at,version"

func scanClinicalSummary(row pgx.Row) (ClinicalSummaryDocument, error) {
	var item ClinicalSummaryDocument
	var createdAt, updatedAt time.Time
	err := row.Scan(
		&item.ID,
		&item.PatientID,
		&item.ContextID,
		&item.Author,
		&item.Label,
		&item.DocumentTitle,
		&item.Location,
		&item.IncludePerinatal,
		&item.DiagnosisText,
		&item.PresentIllnessText,
		&item.TreatmentText,
		&createdAt,
		&updatedAt,
		&item.Version,
	)
	if err != nil {
		return item, err
	}
	item.CreatedAt = api.FormatInstant(createdAt)
	item.UpdatedAt = api.FormatInstant(updatedAt)
	return item, nil
}

func isPediatricsContext(ctx context.Context, tx pgx.Tx, contextID int64) (bool, error) {
	var pediatrics bool
	err := tx.QueryRow(ctx, `SELECT COALESCE((
		SELECT lower(s.code) = 'pediatrics'
		FROM doctor_specialty_contexts c
		JOIN specialties s ON s.id = c.specialty_id
		WHERE c.id = $1
	), false)`, contextID).Scan(&pediatrics)
	return pediatrics, err
}

func normalizeSummaryText(raw any, maxLen int, requiredMsg, tooLongMsg string) (string, error) {
	if raw == nil {
		return "", nil
	}
	text, ok := raw.(string)
	if !ok || !utf8.ValidString(text) || strings.ContainsRune(text, 0) {
		return "", api.Invalid(requiredMsg)
	}
	normalized := strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	trimmed := strings.TrimSpace(normalized)
	if api.JavaLength(trimmed) > maxLen {
		return "", api.Failure(400, "SUMMARY_TEXT_TOO_LONG", tooLongMsg)
	}
	return trimmed, nil
}

type clinicalSummaryInput struct {
	label            string
	documentTitle    string
	location         string
	includePerinatal bool
	diagnosis        string
	presentIllness   string
	treatment        string
}

func parseClinicalSummaryInput(body map[string]any, pediatrics bool) (clinicalSummaryInput, error) {
	var out clinicalSummaryInput
	label, err := normalizeSummaryText(body["label"], maxSummaryLabelLength, "Indicá un nombre de referencia para el resumen.", "El nombre de referencia admite hasta 120 caracteres.")
	if err != nil {
		return out, err
	}
	if api.JavaBlank(label) {
		return out, api.Failure(400, "SUMMARY_LABEL_REQUIRED", "Indicá un nombre de referencia para el resumen.")
	}
	docTitle, err := normalizeSummaryText(body["documentTitle"], maxSummaryTitleLength, "El título del documento no es válido.", "El título del documento admite hasta 160 caracteres.")
	if err != nil {
		return out, err
	}
	if api.JavaBlank(docTitle) {
		docTitle = defaultSummaryDocTitle
	}
	location, err := normalizeSummaryText(body["location"], maxSummaryLocationLength, "La localidad no es válida.", "La localidad admite hasta 120 caracteres.")
	if err != nil {
		return out, err
	}
	includePerinatal := false
	if raw, present := body["includePerinatal"]; present && raw != nil {
		flag, ok := raw.(bool)
		if !ok {
			return out, api.Invalid("El indicador de antecedentes perinatológicos no es válido.")
		}
		if pediatrics {
			includePerinatal = flag
		}
	}
	diagnosis, err := normalizeSummaryText(body["diagnosisText"], maxSummaryDiagnosisLength, "El diagnóstico no es válido.", "El diagnóstico admite hasta 20000 caracteres.")
	if err != nil {
		return out, err
	}
	presentIllness, err := normalizeSummaryText(body["presentIllnessText"], maxSummaryIllnessLength, "La enfermedad actual o antecedentes no es válida.", "La enfermedad actual admite hasta 40000 caracteres.")
	if err != nil {
		return out, err
	}
	treatment, err := normalizeSummaryText(body["treatmentText"], maxSummaryTreatmentLength, "El tratamiento no es válido.", "El tratamiento admite hasta 20000 caracteres.")
	if err != nil {
		return out, err
	}
	if api.JavaBlank(diagnosis) && api.JavaBlank(presentIllness) && api.JavaBlank(treatment) {
		return out, api.Failure(400, "SUMMARY_CONTENT_REQUIRED", "Completá al menos el diagnóstico, la enfermedad actual o el tratamiento.")
	}
	out = clinicalSummaryInput{
		label:            label,
		documentTitle:    docTitle,
		location:         location,
		includePerinatal: includePerinatal,
		diagnosis:        diagnosis,
		presentIllness:   presentIllness,
		treatment:        treatment,
	}
	return out, nil
}

func ownedClinicalSummary(ctx context.Context, tx pgx.Tx, userID string, patientID, id int64) (ClinicalSummaryDocument, error) {
	item, err := scanClinicalSummary(tx.QueryRow(ctx,
		`SELECT `+clinicalSummaryColumns+`
		FROM patient_clinical_summaries
		WHERE id=$1 AND patient_id=$2 AND author_user_id=$3 AND specialty_context_id=$4 AND annulled_at IS NULL`,
		id, patientID, userID, api.SpecialtyContextID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return item, api.Failure(404, "CLINICAL_SUMMARY_NOT_FOUND", "No se encontró el resumen de historia clínica.")
	}
	return item, err
}

func (s *Service) ListClinicalSummaries(ctx context.Context, userID string, patientID int64) ([]ClinicalSummaryDocument, error) {
	result := []ClinicalSummaryDocument{}
	err := s.transaction(ctx, true, func(tx pgx.Tx) error {
		patient, err := ownedPatient(ctx, tx, userID, patientID)
		if err != nil {
			return err
		}
		pediatrics, err := isPediatricsContext(ctx, tx, patient.ContextID)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx,
			`SELECT `+clinicalSummaryColumns+`
			FROM patient_clinical_summaries
			WHERE patient_id=$1 AND author_user_id=$2 AND specialty_context_id=$3 AND annulled_at IS NULL
			ORDER BY updated_at DESC, id DESC`,
			patientID, userID, api.SpecialtyContextID(ctx))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			item, err := scanClinicalSummary(rows)
			if err != nil {
				return err
			}
			if !pediatrics {
				item.IncludePerinatal = false
			}
			result = append(result, item)
		}
		return rows.Err()
	})
	return result, err
}

func (s *Service) GetClinicalSummary(ctx context.Context, userID string, patientID, id int64) (ClinicalSummaryDocument, error) {
	var result ClinicalSummaryDocument
	err := s.transaction(ctx, true, func(tx pgx.Tx) error {
		patient, err := ownedPatient(ctx, tx, userID, patientID)
		if err != nil {
			return err
		}
		pediatrics, err := isPediatricsContext(ctx, tx, patient.ContextID)
		if err != nil {
			return err
		}
		result, err = ownedClinicalSummary(ctx, tx, userID, patientID, id)
		if err == nil && !pediatrics {
			result.IncludePerinatal = false
		}
		return err
	})
	return result, err
}

func (s *Service) CreateClinicalSummary(ctx context.Context, userID string, patientID int64, body map[string]any) (ClinicalSummaryDocument, error) {
	var result ClinicalSummaryDocument
	if err := api.Only(body, "label", "documentTitle", "location", "includePerinatal", "diagnosisText", "presentIllnessText", "treatmentText"); err != nil {
		return result, err
	}
	err := s.transaction(ctx, false, func(tx pgx.Tx) error {
		if err := lockPatient(ctx, tx, userID, patientID); err != nil {
			return err
		}
		var workspaceID, contextID int64
		if err := tx.QueryRow(ctx,
			`SELECT workspace_id, specialty_context_id
			FROM patients
			WHERE id=$1 AND user_id=$2 AND specialty_context_id=$3 AND annulled_at IS NULL`,
			patientID, userID, api.SpecialtyContextID(ctx)).Scan(&workspaceID, &contextID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return api.Failure(404, "PATIENT_NOT_FOUND", "No se encontró el paciente.")
			}
			return err
		}
		pediatrics, err := isPediatricsContext(ctx, tx, contextID)
		if err != nil {
			return err
		}
		input, err := parseClinicalSummaryInput(body, pediatrics)
		if err != nil {
			return err
		}
		result, err = scanClinicalSummary(tx.QueryRow(ctx,
			`INSERT INTO patient_clinical_summaries
			(patient_id, workspace_id, specialty_context_id, author_user_id, label, document_title, location, include_perinatal, diagnosis_text, present_illness_text, treatment_text, created_at, updated_at, version)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, clock_timestamp(), clock_timestamp(), 0)
			RETURNING `+clinicalSummaryColumns,
			patientID, workspaceID, contextID, userID, input.label, input.documentTitle, input.location, input.includePerinatal, input.diagnosis, input.presentIllness, input.treatment))
		return err
	})
	return result, err
}

func (s *Service) UpdateClinicalSummary(ctx context.Context, userID string, patientID, id int64, body map[string]any) (ClinicalSummaryDocument, error) {
	var result ClinicalSummaryDocument
	if err := api.Only(body, "expectedVersion", "label", "documentTitle", "location", "includePerinatal", "diagnosisText", "presentIllnessText", "treatmentText", "reason"); err != nil {
		return result, err
	}
	expected, err := api.Version(body, false)
	if err != nil {
		return result, err
	}
	reason, err := revisionReason(body["reason"], false)
	if err != nil {
		return result, err
	}
	err = s.transaction(ctx, false, func(tx pgx.Tx) error {
		if err := lockPatient(ctx, tx, userID, patientID); err != nil {
			return err
		}
		current, err := ownedClinicalSummary(ctx, tx, userID, patientID, id)
		if err != nil {
			return err
		}
		if current.Version != *expected {
			return versionConflict()
		}
		pediatrics, err := isPediatricsContext(ctx, tx, current.ContextID)
		if err != nil {
			return err
		}
		input, err := parseClinicalSummaryInput(body, pediatrics)
		if err != nil {
			return err
		}
		if err := bindRevision(ctx, tx, userID, reason); err != nil {
			return err
		}
		result, err = scanClinicalSummary(tx.QueryRow(ctx,
			`UPDATE patient_clinical_summaries
			SET label=$3,
				document_title=$4,
				location=$5,
				include_perinatal=$6,
				diagnosis_text=$7,
				present_illness_text=$8,
				treatment_text=$9,
				updated_at=greatest(clock_timestamp(), updated_at + interval '1 microsecond'),
				version=version+1
			WHERE id=$1 AND patient_id=$2 AND version=$10 AND annulled_at IS NULL
			RETURNING `+clinicalSummaryColumns,
			id, patientID, input.label, input.documentTitle, input.location, input.includePerinatal, input.diagnosis, input.presentIllness, input.treatment, *expected))
		if errors.Is(err, pgx.ErrNoRows) {
			return versionConflict()
		}
		return err
	})
	return result, err
}

func (s *Service) AnnulClinicalSummary(ctx context.Context, userID string, patientID, id int64, request annulment) error {
	return s.transaction(ctx, false, func(tx pgx.Tx) error {
		if err := lockPatient(ctx, tx, userID, patientID); err != nil {
			return err
		}
		if _, err := ownedClinicalSummary(ctx, tx, userID, patientID, id); err != nil {
			return err
		}
		if err := bindRevision(ctx, tx, userID, request.reason); err != nil {
			return err
		}
		return annulOne(ctx, tx, "patient_clinical_summaries", id, request.expected)
	})
}

func collectPerinatalFields(patient Patient) []pdfField {
	var fields []pdfField
	seenLabels := map[string]bool{}
	seenKeys := map[string]bool{}
	perinatal, _ := readPerinatalInfo(patient.Personal)

	if form, err := wizard.Decode(patient.Snapshot); err == nil {
		if vals, err := wizard.Decode(patient.Values); err == nil {
			visible := wizard.VisibleValues(form, vals)
			if cats, ok := form["categories"].([]any); ok {
				for _, rawCat := range cats {
					cat, _ := rawCat.(map[string]any)
					if cat["key"] != "perinatal_history" {
						continue
					}
					if catFields, ok := cat["fields"].([]any); ok {
						for _, rawF := range catFields {
							f, _ := rawF.(map[string]any)
							k, _ := f["key"].(string)
							lbl, _ := f["label"].(string)
							if k == "gestationalAgeDays" {
								seenKeys[k] = true
								continue
							}
							if k == "gestationalAgeWeeks" && perinatal != nil {
								eg := fmt.Sprintf("%d sem", perinatal.GestationalAgeWeeks)
								if perinatal.GestationalAgeDays > 0 {
									eg = fmt.Sprintf("%d sem %d d", perinatal.GestationalAgeWeeks, perinatal.GestationalAgeDays)
								}
								fields = append(fields, pdfField{"Edad gestacional al nacer", eg})
								seenLabels["edad gestacional al nacer"] = true
								seenLabels[strings.ToLower(lbl)] = true
								seenKeys[k] = true
								seenKeys["gestationalAgeDays"] = true
								continue
							}
							if formatted := formatCustomValue(visible[k], f); formatted != "" && lbl != "" {
								fields = append(fields, pdfField{lbl, formatted})
								seenLabels[strings.ToLower(lbl)] = true
								seenKeys[k] = true
							}
						}
					}
				}
			}
		}
	}

	if perinatal != nil && !seenKeys["gestationalAgeWeeks"] {
		eg := fmt.Sprintf("%d sem", perinatal.GestationalAgeWeeks)
		if perinatal.GestationalAgeDays > 0 {
			eg = fmt.Sprintf("%d sem %d d", perinatal.GestationalAgeWeeks, perinatal.GestationalAgeDays)
		}
		fields = append(fields, pdfField{"Edad gestacional al nacer", eg})
	}
	if len(patient.Personal) > 0 && string(patient.Personal) != "null" {
		var personal struct {
			Birth *Measurements `json:"birthMeasurements"`
		}
		if json.Unmarshal(patient.Personal, &personal) == nil && personal.Birth != nil {
			if personal.Birth.Weight != nil && !seenKeys["birthWeightGrams"] && !seenKeys["birthWeightKg"] && !seenLabels["peso al nacer"] {
				fields = append(fields, pdfField{"Peso al nacer", fmt.Sprintf("%.3f kg", *personal.Birth.Weight)})
			}
			if personal.Birth.Height != nil && !seenKeys["birthLengthCm"] && !seenKeys["birthHeightCm"] && !seenLabels["longitud al nacer"] && !seenLabels["longitud / talla al nacer"] {
				fields = append(fields, pdfField{"Longitud al nacer", fmt.Sprintf("%.1f cm", *personal.Birth.Height)})
			}
			if personal.Birth.Head != nil && !seenKeys["birthHeadCircumferenceCm"] && !seenLabels["perímetro cefálico al nacer"] {
				fields = append(fields, pdfField{"Perímetro cefálico al nacer", fmt.Sprintf("%.1f cm", *personal.Birth.Head)})
			}
		}
	}
	return fields
}

func (s *Service) ClinicalSummaryRoutes(mux *http.ServeMux) {
	s.handle(mux, "GET /api/doctorchart/patients/{patientId}/clinical-summaries", func(w http.ResponseWriter, r *http.Request) {
		if err := prescriptionRole(r); err != nil {
			api.WriteError(w, err)
			return
		}
		patientID, err := pathID(r, "patientId")
		if err != nil {
			api.WriteError(w, err)
			return
		}
		items, err := s.ListClinicalSummaries(r.Context(), api.User(r.Context()).UserID, patientID)
		clinicalReply(w, items, err, http.StatusOK)
	})

	s.handle(mux, "POST /api/doctorchart/patients/{patientId}/clinical-summaries", func(w http.ResponseWriter, r *http.Request) {
		if err := prescriptionRole(r); err != nil {
			api.WriteError(w, err)
			return
		}
		patientID, err := pathID(r, "patientId")
		if err != nil {
			api.WriteError(w, err)
			return
		}
		body, err := api.Decode(w, r)
		if err != nil {
			api.WriteError(w, err)
			return
		}
		created, err := s.CreateClinicalSummary(r.Context(), api.User(r.Context()).UserID, patientID, body)
		if err == nil {
			accessReference(r.Context(), &created.ID, &patientID, &created.Version)
		}
		clinicalReply(w, created, err, http.StatusCreated)
	})

	s.handle(mux, "GET /api/doctorchart/patients/{patientId}/clinical-summaries/{summaryId}", func(w http.ResponseWriter, r *http.Request) {
		if err := prescriptionRole(r); err != nil {
			api.WriteError(w, err)
			return
		}
		patientID, err := pathID(r, "patientId")
		if err != nil {
			api.WriteError(w, err)
			return
		}
		id, err := pathID(r, "summaryId")
		if err != nil {
			api.WriteError(w, err)
			return
		}
		item, err := s.GetClinicalSummary(r.Context(), api.User(r.Context()).UserID, patientID, id)
		if err == nil {
			accessReference(r.Context(), &item.ID, &patientID, &item.Version)
		}
		clinicalReply(w, item, err, http.StatusOK)
	})

	s.handle(mux, "PUT /api/doctorchart/patients/{patientId}/clinical-summaries/{summaryId}", func(w http.ResponseWriter, r *http.Request) {
		if err := prescriptionRole(r); err != nil {
			api.WriteError(w, err)
			return
		}
		patientID, err := pathID(r, "patientId")
		if err != nil {
			api.WriteError(w, err)
			return
		}
		id, err := pathID(r, "summaryId")
		if err != nil {
			api.WriteError(w, err)
			return
		}
		body, err := api.Decode(w, r)
		if err != nil {
			api.WriteError(w, err)
			return
		}
		updated, err := s.UpdateClinicalSummary(r.Context(), api.User(r.Context()).UserID, patientID, id, body)
		if err == nil {
			accessReference(r.Context(), &updated.ID, &patientID, &updated.Version)
		}
		clinicalReply(w, updated, err, http.StatusOK)
	})

	s.handle(mux, "DELETE /api/doctorchart/patients/{patientId}/clinical-summaries/{summaryId}", func(w http.ResponseWriter, r *http.Request) {
		if err := prescriptionRole(r); err != nil {
			api.WriteError(w, err)
			return
		}
		patientID, err := pathID(r, "patientId")
		if err != nil {
			api.WriteError(w, err)
			return
		}
		id, err := pathID(r, "summaryId")
		if err != nil {
			api.WriteError(w, err)
			return
		}
		request, err := readAnnulment(w, r)
		if err != nil {
			api.WriteError(w, err)
			return
		}
		err = s.AnnulClinicalSummary(r.Context(), api.User(r.Context()).UserID, patientID, id, request)
		if err == nil {
			accessReference(r.Context(), &id, &patientID, nil)
		}
		clinicalReply(w, nil, err, http.StatusNoContent)
	})

	s.handle(mux, "GET /api/doctorchart/patients/{patientId}/clinical-summaries/{summaryId}/pdf", func(w http.ResponseWriter, r *http.Request) {
		if err := prescriptionRole(r); err != nil {
			api.WriteError(w, err)
			return
		}
		patientID, err := pathID(r, "patientId")
		if err != nil {
			api.WriteError(w, err)
			return
		}
		id, err := pathID(r, "summaryId")
		if err != nil {
			api.WriteError(w, err)
			return
		}
		sigMode, sigID, err := parseSignatureQuery(r)
		if err != nil {
			api.WriteError(w, err)
			return
		}
		pdfBytes, filename, version, err := s.ClinicalSummaryPDF(r.Context(), api.User(r.Context()), patientID, id, sigMode, sigID)
		if err != nil {
			api.WriteError(w, err)
			return
		}
		accessReference(r.Context(), &id, &patientID, &version)
		w.Header().Set("Content-Type", "application/pdf")
		w.Header().Set("Content-Disposition", `inline; filename="`+filename+`"`)
		w.Header().Set("Cache-Control", "private, no-cache, no-store, max-age=0, must-revalidate")
		w.Header().Set("Content-Length", fmt.Sprint(len(pdfBytes)))
		w.WriteHeader(200)
		_, _ = w.Write(pdfBytes)
	})
}
