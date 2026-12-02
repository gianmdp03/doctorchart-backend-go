package clinical

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/syntah/doctorchart-backend-go/internal/api"
	"github.com/syntah/doctorchart-backend-go/internal/growth"
	"github.com/syntah/doctorchart-backend-go/internal/wizard"
	"github.com/syntah/doctorchart-backend-go/internal/workspace"
)

type CompleteHistoryOptions struct {
	From                string
	To                  string
	IncludeVaccinations bool
	IncludeGrowthCharts bool
	IncludeStudies      bool
	GrowthReference     string
	SignatureMode       string
	SignatureID         *int64
}

type completeHistoryPDFData struct {
	Patient        Patient
	IsPediatrics   bool
	PerinatalItems []pdfField
	HistoryItems   []pdfField
	Encounters     []Encounter
	Vaccinations   *Schedule
	Charts         []growth.PatientChart
	Studies        []study
	PeriodLabel    string
	AuthorName     string
	AuthorLicense  string
	Logo           *workspace.LogoAsset
	Signature      *workspace.SignatureAsset
	GeneratedAt    time.Time
	Zone           *time.Location
}

func parseCompleteHistoryBool(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "false", "0", "no":
		return false, nil
	case "true", "1", "yes", "si", "sí":
		return true, nil
	default:
		return false, api.Invalid("Los parámetros de impresión de historia clínica no son válidos.")
	}
}

func parseCompleteHistoryDate(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if _, err := time.Parse("2006-01-02", trimmed); err != nil {
		return "", api.Invalid("Las fechas de filtro deben tener formato YYYY-MM-DD.")
	}
	return trimmed, nil
}

func (s *Service) CompleteClinicalHistoryPDF(ctx context.Context, identity api.Identity, patientID int64, opts CompleteHistoryOptions) ([]byte, string, error) {
	now := time.Now()
	if s.pdfLimiter != nil && !s.pdfLimiter.allow(identity.UserID, now) {
		return nil, "", api.Failure(429, "PDF_RATE_LIMITED", "Se generaron demasiados PDFs en pocos segundos. Esperá unos instantes y reintentá.")
	}
	growthRef := strings.ToUpper(strings.TrimSpace(opts.GrowthReference))
	switch growthRef {
	case "", "AUTO":
		growthRef = "AUTO"
	case "OMS", "DOWN", "BOTH", "PRETERM":
	default:
		return nil, "", api.Invalid("La referencia de curvas de crecimiento no es válida.")
	}
	fromDate, err := parseCompleteHistoryDate(opts.From)
	if err != nil {
		return nil, "", err
	}
	toDate, err := parseCompleteHistoryDate(opts.To)
	if err != nil {
		return nil, "", err
	}
	if fromDate != "" && toDate != "" && fromDate > toDate {
		return nil, "", api.Invalid("La fecha de inicio no puede ser posterior a la fecha de fin.")
	}

	data := completeHistoryPDFData{
		GeneratedAt:   now,
		Zone:          s.viewZone(ctx),
		AuthorName:    strings.TrimSpace(identity.ClinicalName),
		AuthorLicense: strings.TrimSpace(identity.ClinicalLicense),
	}

	switch {
	case fromDate != "" && toDate != "":
		data.PeriodLabel = fmt.Sprintf("Período del %s al %s", formatLocalDate(fromDate), formatLocalDate(toDate))
	case fromDate != "":
		data.PeriodLabel = fmt.Sprintf("Consultas desde el %s", formatLocalDate(fromDate))
	case toDate != "":
		data.PeriodLabel = fmt.Sprintf("Consultas hasta el %s", formatLocalDate(toDate))
	}

	err = s.transaction(ctx, true, func(tx pgx.Tx) error {
		patient, err := ownedPatient(ctx, tx, identity.UserID, patientID)
		if err != nil {
			return err
		}
		if err := projectPatientInsurance(&patient); err != nil {
			return err
		}
		data.Patient = patient

		pediatrics, err := isPediatricsContext(ctx, tx, patient.ContextID)
		if err != nil {
			return err
		}
		data.IsPediatrics = pediatrics
		if pediatrics {
			data.PerinatalItems = collectPerinatalFields(patient)
		}
		data.HistoryItems = collectPatientBackgroundFields(patient)

		rows, err := tx.Query(ctx,
			"SELECT "+encounterColumns+encounterFrom+`
			WHERE e.patient_id=$1
			  AND ($2::text = '' OR (e.encounter_date AT TIME ZONE $4)::date >= $2::date)
			  AND ($3::text = '' OR (e.encounter_date AT TIME ZONE $4)::date <= $3::date)
			ORDER BY e.encounter_date ASC, e.id ASC`,
			patientID, fromDate, toDate, data.Zone.String())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			enc, err := scanEncounter(rows)
			if err != nil {
				return err
			}
			data.Encounters = append(data.Encounters, enc)
		}
		if err := rows.Err(); err != nil {
			return err
		}

		if s.workspaces != nil {
			sig, err := s.workspaces.ResolveSignature(ctx, tx, identity.UserID, opts.SignatureMode, opts.SignatureID)
			if err != nil {
				return err
			}
			data.Signature = sig
			license, logo, err := s.workspaces.ResolvePrintConfig(ctx, tx, identity.UserID, identity.ClinicalLicense)
			if err != nil {
				return err
			}
			data.AuthorLicense = license
			data.Logo = logo
		}

		if opts.IncludeVaccinations && s.hasFeature(ctx, tx, identity.UserID, "PATIENT_VACCINATION") {
			cal, err := loadCalendar(ctx, tx)
			if err != nil {
				return err
			}
			sched, err := s.schedule(ctx, tx, patient, cal)
			if err != nil {
				return err
			}
			data.Vaccinations = &sched
		}

		if opts.IncludeGrowthCharts && s.hasFeature(ctx, tx, identity.UserID, "GROWTH") {
			data.Charts, err = s.completeHistoryGrowthCharts(ctx, tx, patient, data.Encounters, data.Zone, growthRef)
			if err != nil {
				return err
			}
		}

		if opts.IncludeStudies && s.hasFeature(ctx, tx, identity.UserID, "STUDIES") {
			studyRows, err := tx.Query(ctx, "SELECT "+studyColumns+" FROM patient_medical_studies WHERE patient_id=$1 AND annulled_at IS NULL ORDER BY uploaded_at ASC, id ASC", patientID)
			if err != nil {
				return err
			}
			defer studyRows.Close()
			for studyRows.Next() {
				item, err := scanStudy(studyRows)
				if err != nil {
					return err
				}
				data.Studies = append(data.Studies, item)
			}
			if err := studyRows.Err(); err != nil {
				return err
			}
		}

		return nil
	})
	if err != nil {
		return nil, "", err
	}

	pdfBytes, err := renderCompleteClinicalHistoryPDF(data)
	if err != nil {
		return nil, "", err
	}
	return pdfBytes, fmt.Sprintf("historia-clinica-%s.pdf", patientPDFSlug(data.Patient.FullName, patientID)), nil
}

func (s *Service) hasFeature(ctx context.Context, tx pgx.Tx, userID, feature string) bool {
	if s.workspaces == nil {
		return false
	}
	err := s.workspaces.Feature(ctx, tx, userID, feature)
	if err == nil {
		return true
	}
	var failure *api.Error
	return !errors.As(err, &failure)
}

func collectPatientBackgroundFields(patient Patient) []pdfField {
	var fields []pdfField
	profile, _, err := readClinicalProfile(patient.Personal)
	if err == nil {
		var allergies, problems, meds []string
		for _, entry := range profile.Entries {
			if strings.EqualFold(entry.Status, "RESOLVED") || strings.TrimSpace(entry.Text) == "" {
				continue
			}
			label := strings.TrimSpace(entry.Text)
			if strings.TrimSpace(entry.Details) != "" {
				label += " (" + strings.TrimSpace(entry.Details) + ")"
			}
			switch entry.Kind {
			case "ALLERGY":
				allergies = append(allergies, label)
			case "PROBLEM":
				problems = append(problems, label)
			case "MEDICATION":
				meds = append(meds, label)
			}
		}
		if len(allergies) > 0 {
			fields = append(fields, pdfField{"Alergias", strings.Join(allergies, ", ")})
		} else if strings.TrimSpace(profile.NoKnownAllergiesAt) != "" {
			fields = append(fields, pdfField{"Alergias", "No se registraron alergias conocidas"})
		}
		if len(problems) > 0 {
			fields = append(fields, pdfField{"Patologías crónicas / antecedentes", strings.Join(problems, ", ")})
		}
		if len(meds) > 0 {
			fields = append(fields, pdfField{"Medicación habitual", strings.Join(meds, ", ")})
		}
	}
	if len(patient.Personal) > 0 && string(patient.Personal) != "null" {
		var personal map[string]any
		if json.Unmarshal(patient.Personal, &personal) == nil {
			if v, ok := personal["chronicOrPreviousDiseases"].(string); ok && strings.TrimSpace(v) != "" {
				fields = append(fields, pdfField{"Enfermedades crónicas o previas", strings.TrimSpace(v)})
			}
			if v, ok := personal["hospitalizationsOrSurgeries"].(string); ok && strings.TrimSpace(v) != "" {
				fields = append(fields, pdfField{"Internaciones o cirugías", strings.TrimSpace(v)})
			}
			if v, ok := personal["habitualMedication"].(string); ok && strings.TrimSpace(v) != "" {
				fields = append(fields, pdfField{"Medicación habitual (ficha)", strings.TrimSpace(v)})
			}
		}
	}
	if len(patient.Family) > 0 && string(patient.Family) != "null" {
		var family map[string]any
		if json.Unmarshal(patient.Family, &family) == nil {
			for _, spec := range []struct{ key, label string }{
				{"paternalDiseases", "Antecedentes paternos"},
				{"maternalDiseases", "Antecedentes maternos"},
				{"siblingDiseases", "Antecedentes en hermanos"},
			} {
				if v, ok := family[spec.key].(string); ok && strings.TrimSpace(v) != "" {
					fields = append(fields, pdfField{spec.label, strings.TrimSpace(v)})
				}
			}
		}
	}
	return fields
}

func (s *Service) completeHistoryGrowthCharts(ctx context.Context, tx pgx.Tx, patient Patient, encounters []Encounter, zone *time.Location, reference string) ([]growth.PatientChart, error) {
	sex, _, err := growthReferenceSex(patient, "")
	if err != nil || sex == "" {
		return nil, err
	}
	birth, err := time.Parse("2006-01-02", patient.BirthDate)
	if err != nil {
		return nil, nil
	}
	todayStr := time.Now().In(zone).Format("2006-01-02")
	today, err := time.Parse("2006-01-02", todayStr)
	if err != nil || birth.After(today) {
		return nil, nil
	}
	ageDays := int(today.Sub(birth).Hours() / 24)

	var observations []growth.Observation
	appendObs := func(source string, encID *int64, date string, m Measurements, mode string) {
		if m.Weight == nil && m.Height == nil && m.Head == nil {
			return
		}
		day, err := time.Parse("2006-01-02", date)
		if err != nil || day.Before(birth) || date > todayStr {
			return
		}
		d := int(day.Sub(birth).Hours() / 24)
		observations = append(observations, growth.Observation{
			Source: source, EncounterID: encID, Date: date, AgeDays: d,
			AgeFormatted: pediatricAge(birth, day),
			Weight:       m.Weight, Height: m.Height, Head: m.Head,
			Mode: growth.ResolveMeasurementMode(mode, d),
		})
	}

	if len(patient.Personal) > 0 && string(patient.Personal) != "null" {
		var personal struct {
			Birth *Measurements `json:"birthMeasurements"`
		}
		if json.Unmarshal(patient.Personal, &personal) == nil && personal.Birth != nil {
			appendObs("BIRTH", nil, patient.BirthDate, *personal.Birth, "")
		}
	}

	rows, err := tx.Query(ctx, `SELECT id,encounter_date,weight_kg,height_cm,head_circumference_cm,form_values FROM clinical_encounters WHERE patient_id=$1 AND annulled_at IS NULL ORDER BY encounter_date ASC, id ASC`, patient.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var eid int64
		var instant time.Time
		var m Measurements
		var raw json.RawMessage
		if err := rows.Scan(&eid, &instant, &m.Weight, &m.Height, &m.Head, &raw); err != nil {
			return nil, err
		}
		var vals map[string]any
		if len(raw) > 0 && string(raw) != "null" {
			vals, _ = wizard.Decode(raw)
		}
		mode, _ := vals["heightMeasurementMode"].(string)
		idCopy := eid
		appendObs("ENCOUNTER", &idCopy, instant.In(zone).Format("2006-01-02"), m, mode)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(observations) == 0 {
		return nil, nil
	}

	var charts []growth.PatientChart
	if reference != "DOWN" && reference != "PRETERM" {
		for _, chart := range s.growth.PatientCharts(sex, ageDays, observations) {
			if len(chart.Points) > 0 {
				charts = append(charts, chart)
			}
		}
	}
	includeDown := reference == "DOWN" || reference == "BOTH"
	if reference == "AUTO" {
		for _, enc := range encounters {
			if enc.Diagnosis != nil {
				diag := strings.ToLower(*enc.Diagnosis)
				if strings.Contains(diag, "síndrome de down") || strings.Contains(diag, "trisomía 21") {
					includeDown = true
					break
				}
			}
		}
	}
	if includeDown {
		charts = append(charts, downChartsForPatient(patient.BirthDate, sex, observations)...)
	}
	charts, err = appendPretermPDFCharts(charts, s.preterm, patient, sex, ageDays, observations, reference)
	if err != nil {
		return nil, err
	}
	return charts, nil
}

func renderCompleteClinicalHistoryPDF(data completeHistoryPDFData) ([]byte, error) {
	const docTitle = "Historia Clínica Completa"
	doc, err := newClinicalPDFDoc(docTitle, data.Patient.FullName, data.GeneratedAt, data.Zone)
	if err != nil {
		return nil, err
	}
	doc.renderEditorialHeader(
		docTitle,
		"Fecha de emisión",
		data.GeneratedAt.In(data.Zone).Format("02/01/2006 15:04"),
		data.AuthorName,
		data.AuthorLicense,
		data.Logo,
	)

	doc.renderPatientCard(data.Patient, data.GeneratedAt.In(data.Zone), "Edad actual")

	if data.IsPediatrics && len(data.PerinatalItems) > 0 {
		doc.sectionHeading("Antecedentes perinatológicos")
		doc.notes(data.PerinatalItems...)
	}

	if len(data.HistoryItems) > 0 {
		doc.sectionHeading("Antecedentes clínicos y familiares")
		doc.notes(data.HistoryItems...)
	}

	heading := fmt.Sprintf("Consultas registradas (%d)", len(data.Encounters))
	if data.PeriodLabel != "" {
		heading += " · " + data.PeriodLabel
	}
	doc.sectionHeading(heading)
	if len(data.Encounters) == 0 {
		doc.text(pdfPageLeft+4, pdfPageWidth-8, 14, "No hay consultas registradas en el período seleccionado.", "", 10, pdfMuted, "L")
		doc.pdf.Ln(6)
	} else {
		for _, enc := range data.Encounters {
			doc.renderEncounterBlock(enc, data.Zone, false)
		}
	}

	if data.Vaccinations != nil {
		var applied []pdfField
		for _, d := range data.Vaccinations.Doses {
			if d.Applied != nil && *d.Applied != "" {
				applied = append(applied, pdfField{
					label: d.VaccineName + " · " + d.Label,
					value: "Aplicada el " + formatLocalDate(*d.Applied),
				})
			}
		}
		doc.sectionHeading("Vacunación registrada")
		if len(applied) == 0 {
			doc.text(pdfPageLeft+4, pdfPageWidth-8, 14, "No se registraron vacunas aplicadas.", "", 10, pdfMuted, "L")
			doc.pdf.Ln(6)
		} else {
			doc.notes(applied...)
		}
	}

	if len(data.Charts) > 0 {
		doc.room(growthChartHeight + 30)
		doc.sectionHeading("Curvas de crecimiento")
		for _, chart := range data.Charts {
			doc.room(growthChartHeight)
			renderVectorGrowthChart(doc.pdf, doc.translate, chart, pdfPageLeft, pdfPageWidth)
		}
	}

	if len(data.Studies) > 0 {
		doc.sectionHeading(fmt.Sprintf("Estudios realizados (%d)", len(data.Studies)))
		var studyFields []pdfField
		for _, st := range data.Studies {
			dateStr := st.Uploaded
			if parsed, err := time.Parse(time.RFC3339Nano, st.Uploaded); err == nil {
				dateStr = parsed.In(data.Zone).Format("02/01/2006")
			}
			val := "Fecha: " + dateStr
			if st.OriginalFileName != "" {
				val += " · Archivo: " + st.OriginalFileName
			}
			if st.Description != nil && strings.TrimSpace(*st.Description) != "" {
				val += "\n" + strings.TrimSpace(*st.Description)
			}
			studyFields = append(studyFields, pdfField{st.Name, val})
		}
		doc.notes(studyFields...)
	}

	doc.renderSignatureBlock(data.Signature, data.AuthorName, data.AuthorLicense)
	return doc.bytes("No se pudo generar el PDF de la historia clínica completa: ")
}

func (s *Service) completeHistoryPrintRoute(mux *http.ServeMux) {
	s.handle(mux, "GET /api/doctorchart/patients/{patientId}/clinical-history/complete/pdf", func(w http.ResponseWriter, r *http.Request) {
		if err := prescriptionRole(r); err != nil {
			api.WriteError(w, err)
			return
		}
		patientID, err := pathID(r, "patientId")
		if err != nil {
			api.WriteError(w, err)
			return
		}
		sigMode, sigID, err := parseSignatureQuery(r)
		if err != nil {
			api.WriteError(w, err)
			return
		}
		q := r.URL.Query()
		incVacc, err := parseCompleteHistoryBool(q.Get("includeVaccinations"))
		if err != nil {
			api.WriteError(w, err)
			return
		}
		incGrowth, err := parseCompleteHistoryBool(q.Get("includeGrowthCharts"))
		if err != nil {
			api.WriteError(w, err)
			return
		}
		incStudies, err := parseCompleteHistoryBool(q.Get("includeStudies"))
		if err != nil {
			api.WriteError(w, err)
			return
		}
		opts := CompleteHistoryOptions{
			From:                q.Get("from"),
			To:                  q.Get("to"),
			IncludeVaccinations: incVacc,
			IncludeGrowthCharts: incGrowth,
			IncludeStudies:      incStudies,
			GrowthReference:     q.Get("growthReference"),
			SignatureMode:       sigMode,
			SignatureID:         sigID,
		}
		pdfBytes, filename, err := s.CompleteClinicalHistoryPDF(r.Context(), api.User(r.Context()), patientID, opts)
		if err != nil {
			api.WriteError(w, err)
			return
		}
		accessReference(r.Context(), &patientID, &patientID, nil)
		w.Header().Set("Content-Type", "application/pdf")
		w.Header().Set("Content-Disposition", `inline; filename="`+filename+`"`)
		w.Header().Set("Cache-Control", "private, no-cache, no-store, max-age=0, must-revalidate")
		w.Header().Set("Content-Length", fmt.Sprint(len(pdfBytes)))
		w.WriteHeader(200)
		_, _ = w.Write(pdfBytes)
	})
}
