package clinical

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	pdfapi "github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/syntah/doctorchart-backend-go/internal/api"
	"github.com/syntah/doctorchart-backend-go/internal/growth"
	"github.com/syntah/doctorchart-backend-go/internal/workspace"
)

func TestRenderCompleteClinicalHistoryPDFWithMultipleEncountersAndCharts(t *testing.T) {
	zone, err := time.LoadLocation("America/Argentina/Buenos_Aires")
	if err != nil {
		t.Fatal(err)
	}
	refs, err := growth.Load()
	if err != nil {
		t.Fatal(err)
	}
	sex := "MALE"
	nid := "49111222"
	patient := Patient{
		ID: 1, FullName: "Tomás Fernández", BirthDate: "2024-01-01",
		NationalID: &nid, Gender: &sex,
		Values:    json.RawMessage(`{"sys_sex":"MALE"}`),
		Insurance: json.RawMessage(`{"providerName":"OSDE","affiliateNumber":"998877"}`),
	}
	w1, h1 := 6.5, 62.0
	w2, h2 := 9.8, 76.0
	d1, d2 := "Control sano 3 meses", "Control sano 12 meses"
	obs1 := growth.Observation{Source: "ENCOUNTER", Date: "2024-04-01", AgeDays: 91, AgeFormatted: "3 meses", Weight: &w1, Height: &h1, Mode: "RECUMBENT"}
	obs2 := growth.Observation{Source: "ENCOUNTER", Date: "2025-01-01", AgeDays: 366, AgeFormatted: "12 meses", Weight: &w2, Height: &h2, Mode: "RECUMBENT"}
	charts := refs.PatientCharts("MALE", 400, []growth.Observation{obs1, obs2})

	out, err := renderCompleteClinicalHistoryPDF(completeHistoryPDFData{
		Patient:        patient,
		IsPediatrics:   true,
		PerinatalItems: []pdfField{{"Edad gestacional", "39 sem"}},
		HistoryItems:   []pdfField{{"Alergias", "Sin alergias conocidas"}},
		Encounters: []Encounter{
			{EncounterSummary: EncounterSummary{ID: 1, Type: "FIRST_VISIT", Diagnosis: &d1, Measurements: Measurements{Weight: &w1, Height: &h1}, Specialty: workspace.Summary{Name: "Pediatría"}}, instant: time.Date(2024, 4, 1, 14, 0, 0, 0, time.UTC)},
			{EncounterSummary: EncounterSummary{ID: 2, Type: "FOLLOW_UP", Diagnosis: &d2, Measurements: Measurements{Weight: &w2, Height: &h2}, Specialty: workspace.Summary{Name: "Pediatría"}}, instant: time.Date(2025, 1, 1, 14, 0, 0, 0, time.UTC)},
		},
		Charts:      charts[:1],
		AuthorName:  "Dra. Pérez",
		GeneratedAt: time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC),
		Zone:        zone,
	})
	if err != nil {
		t.Fatal(err)
	}
	pdfDoc, err := pdfapi.ReadContext(context.Background(), bytes.NewReader(out), model.NewDefaultConfiguration())
	if err != nil || pdfDoc.EnsurePageCount() != nil || pdfDoc.PageCount < 1 {
		t.Fatalf("invalid complete history PDF: %v", err)
	}
	for _, want := range []string{
		"Historia Clínica Completa",
		"Tomás Fernández",
		"Antecedentes perinatológicos",
		"39 sem",
		"Consultas registradas",
		"Control sano 3 meses",
		"Control sano 12 meses",
		"Curvas de crecimiento",
		"2 mediciones · Último valor:",
	} {
		if !projectionFixturePDFContains(t, out, want) {
			t.Errorf("complete history PDF missing %q", want)
		}
	}
}

func TestCompleteClinicalHistoryPDFEndpointConfigurableAndScoped(t *testing.T) {
	services, pool := integrityFixture(t, -1, -1)
	s := services[0]
	ctx := t.Context()

	pedReq := integrityPatientRequest()
	pedReq["values"].(map[string]any)["gestationalAgeWeeks"] = 38
	pedPatient, err := s.CreatePatient(ctx, api.Identity{UserID: "integrity-owner", Plan: "BASIC"}, pedReq)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := pool.Exec(ctx, `
		INSERT INTO clinical_encounters(consultation_type,encounter_date,form_definition_snapshot,form_values,formula_context,formula_results,updated_at,version,workspace_version,patient_id,specialty_id,primary_diagnosis_description,weight_kg,height_cm)
		SELECT 'FIRST_VISIT','2026-01-10T15:00:00Z','{}','{}','{}','{}',now(),0,0,$1,c.specialty_id,'Control inicial',10.5,79.0
		FROM doctor_specialty_contexts c WHERE c.id=$2`, pedPatient.ID, pedPatient.ContextID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO clinical_encounters(consultation_type,encounter_date,form_definition_snapshot,form_values,formula_context,formula_results,updated_at,version,workspace_version,patient_id,specialty_id,primary_diagnosis_description)
		SELECT 'FOLLOW_UP','2026-05-15T15:00:00Z','{}','{}','{}','{}',now(),0,0,$1,c.specialty_id,'Control mayo'
		FROM doctor_specialty_contexts c WHERE c.id=$2`, pedPatient.ID, pedPatient.ContextID); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	s.Routes(mux)
	s.PrintRoutes(mux)
	handler := api.Gateway("ch-test", api.Dispatch(mux))

	call := func(query string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/doctorchart/patients/%d/clinical-history/complete/pdf?specialtyContextId=%d%s", pedPatient.ID, pedPatient.ContextID, query), nil)
		req.Header.Set("X-Gateway-Secret", "ch-test")
		req.Header.Set("X-User-Id", "integrity-owner")
		req.Header.Set("X-User-Role", "COMPANY")
		req.Header.Set("X-User-Plan", "BASIC")
		req.Header.Set("X-User-Plan-Expires-At", "2099-01-01T00:00:00Z")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// Default (all encounters, no optional sections)
	resAll := call("")
	if resAll.Code != http.StatusOK {
		t.Fatalf("complete PDF failed: %d %s", resAll.Code, resAll.Body.String())
	}
	if !projectionFixturePDFContains(t, resAll.Body.Bytes(), "Control inicial") ||
		!projectionFixturePDFContains(t, resAll.Body.Bytes(), "Control mayo") ||
		projectionFixturePDFContains(t, resAll.Body.Bytes(), "Vacunación registrada") ||
		projectionFixturePDFContains(t, resAll.Body.Bytes(), "Curvas de crecimiento") {
		t.Fatal("unexpected content in default complete PDF")
	}

	// Date range + vaccinations + growth charts enabled
	resFiltered := call("&from=2026-02-01&to=2026-06-01&includeVaccinations=true&includeGrowthCharts=true&includeStudies=true")
	if resFiltered.Code != http.StatusOK {
		t.Fatalf("filtered complete PDF failed: %d %s", resFiltered.Code, resFiltered.Body.String())
	}
	if projectionFixturePDFContains(t, resFiltered.Body.Bytes(), "Control inicial") ||
		!projectionFixturePDFContains(t, resFiltered.Body.Bytes(), "Control mayo") ||
		!projectionFixturePDFContains(t, resFiltered.Body.Bytes(), "Vacunación registrada") ||
		!projectionFixturePDFContains(t, resFiltered.Body.Bytes(), "Curvas de crecimiento") {
		t.Fatal("filtered configurable complete PDF did not honor flags/date range")
	}

	var auditCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM clinical_access_events WHERE patient_id=$1 AND operation='CLINICAL_HISTORY_COMPLETE_PDF' AND outcome='ARTIFACT_READY'`, pedPatient.ID).Scan(&auditCount); err != nil || auditCount != 2 {
		t.Fatalf("expected 2 ARTIFACT_READY audit events, got %d err=%v", auditCount, err)
	}
}
