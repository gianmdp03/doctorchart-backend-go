package clinical

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	pdfapi "github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/syntah/doctorchart-backend-go/internal/api"
)

func TestClinicalSummariesLifecycleIsolationAndPediatricsGating(t *testing.T) {
	services, pool := integrityFixture(t, -1, -1)
	s := services[0]
	ctx := t.Context()

	// Create a pediatrics patient with insurance and perinatal data.
	pedReq := integrityPatientRequest()
	pedReq["values"].(map[string]any)["sys_insurance"] = "IOMA"
	pedReq["values"].(map[string]any)["insuranceMemberNumber"] = "954967090500"
	pedReq["values"].(map[string]any)["gestationalAgeWeeks"] = json.Number("36")
	pedReq["values"].(map[string]any)["birthWeightGrams"] = json.Number("2450")
	pedPatient, err := s.CreatePatient(ctx, api.Identity{UserID: "integrity-owner", Plan: "BASIC"}, pedReq)
	if err != nil {
		t.Fatal(err)
	}

	// Add a general_medicine context for the same owner to verify pediatric-only gating.
	var genContextID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO doctor_specialty_contexts(workspace_id,created_at,current_step_key,definition,onboarding_completed,updated_at,version,specialty_id)
		SELECT w.id,now(),'COMPLETE',d.published_definition,true,now(),0,s.id
		FROM doctor_workspaces w CROSS JOIN specialties s JOIN wizard_defaults d ON d.specialty_id=s.id
		WHERE w.user_id='integrity-owner' AND s.code='general_medicine'
		RETURNING id`).Scan(&genContextID); err != nil {
		t.Fatal(err)
	}
	genScopeCtx := api.WithSpecialtyContext(ctx, genContextID)
	genReq := integrityPatientRequest()
	genReq["values"].(map[string]any)["sys_dni"] = "33221100"
	genReq["values"].(map[string]any)["sys_firstName"] = "Adulto"
	genReq["values"].(map[string]any)["sys_insurance"] = "OSDE"
	genPatient, err := s.CreatePatient(genScopeCtx, api.Identity{UserID: "integrity-owner", Plan: "BASIC"}, genReq)
	if err != nil {
		t.Fatal(err)
	}

	var otherContext int64
	if err := pool.QueryRow(ctx, `SELECT c.id FROM doctor_specialty_contexts c JOIN doctor_workspaces w ON w.id=c.workspace_id WHERE w.user_id='integrity-other'`).Scan(&otherContext); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	s.Routes(mux)
	s.ClinicalSummaryRoutes(mux)
	s.PrintRoutes(mux)
	handler := api.Gateway("cs-test", api.Dispatch(mux))

	do := func(method, path, actor, role string, scope int64, body any) *httptest.ResponseRecorder {
		t.Helper()
		var reader *bytes.Reader
		if body != nil {
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			reader = bytes.NewReader(raw)
		} else {
			reader = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, fmt.Sprintf("/api/doctorchart%s?specialtyContextId=%d", path, scope), reader)
		req.Header.Set("X-Gateway-Secret", "cs-test")
		req.Header.Set("X-User-Id", actor)
		req.Header.Set("X-User-Role", role)
		req.Header.Set("X-User-Plan", "BASIC")
		req.Header.Set("X-User-Plan-Expires-At", "2099-01-01T00:00:00Z")
		req.Header.Set("X-User-Name", "Dra. Smith")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	basePed := fmt.Sprintf("/patients/%d/clinical-summaries", pedPatient.ID)
	baseGen := fmt.Sprintf("/patients/%d/clinical-summaries", genPatient.ID)

	// 1. Empty initial list
	res := do(http.MethodGet, basePed, "integrity-owner", "COMPANY", pedPatient.ContextID, nil)
	if res.Code != http.StatusOK || strings.TrimSpace(res.Body.String()) != "[]" {
		t.Fatalf("expected empty list, got %d: %s", res.Code, res.Body.String())
	}

	// 2. Reject administrative staff
	for _, role := range []string{"SECRETARY", "ADMIN_STAFF"} {
		if got := do(http.MethodGet, basePed, "integrity-owner", role, pedPatient.ContextID, nil); got.Code != http.StatusForbidden {
			t.Fatalf("role %s should be forbidden, got %d", role, got.Code)
		}
	}

	// 3. Reject empty content or missing label
	for _, invalid := range []map[string]any{
		{"label": "   ", "diagnosisText": "Algo"},
		{"label": "Resumen", "diagnosisText": " ", "presentIllnessText": "", "treatmentText": "  "},
		{"label": "Resumen", "diagnosisText": "Ok", "extraField": "no"},
	} {
		if got := do(http.MethodPost, basePed, "integrity-owner", "COMPANY", pedPatient.ContextID, invalid); got.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %v, got %d (%s)", invalid, got.Code, got.Body.String())
		}
	}

	// 4. Create summary in Pediatrics with includePerinatal=true
	createRes := do(http.MethodPost, basePed, "integrity-owner", "COMPANY", pedPatient.ContextID, map[string]any{
		"label":              "IOMA - Internación domiciliaria",
		"documentTitle":      "Resumen de Historia Clínica",
		"location":           "Olavarría",
		"includePerinatal":   true,
		"diagnosisText":      "- Cuadriparesia espástica\n- Traqueostomizado",
		"presentIllnessText": "Paciente en seguimiento multidisciplinario.",
		"treatmentText":      "- Baclofeno 15 mg cada 8 hs\n- Omeprazol 40 mg/día",
	})
	if createRes.Code != http.StatusCreated {
		t.Fatalf("create failed: %d %s", createRes.Code, createRes.Body.String())
	}
	var created ClinicalSummaryDocument
	if err := json.Unmarshal(createRes.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if !created.IncludePerinatal || created.Location != "Olavarría" || created.Version != 0 {
		t.Fatalf("unexpected created summary: %+v", created)
	}

	// 5. Render PDF in Pediatrics -> verify patient, insurance, perinatal, location & sections
	pdfRes := do(http.MethodGet, fmt.Sprintf("%s/%d/pdf", basePed, created.ID), "integrity-owner", "COMPANY", pedPatient.ContextID, nil)
	if pdfRes.Code != http.StatusOK {
		t.Fatalf("summary PDF failed: %d %s", pdfRes.Code, pdfRes.Body.String())
	}
	pdfBytes := pdfRes.Body.Bytes()
	pdfDoc, err := pdfapi.ReadContext(context.Background(), bytes.NewReader(pdfBytes), model.NewDefaultConfiguration())
	if err != nil || pdfDoc.EnsurePageCount() != nil || pdfDoc.PageCount < 1 {
		t.Fatalf("invalid generated PDF: %v", err)
	}
	for _, want := range []string{
		"Resumen de Historia Clínica",
		"Olavarría",
		"IOMA",
		"954967090500",
		"Antecedentes perinatológicos",
		"36 sem",
		"2450 g",
		"Diagnóstico",
		"Cuadriparesia espástica",
		"Antecedentes y enfermedad actual",
		"Paciente en seguimiento multidisciplinario",
		"Tratamiento",
		"Baclofeno 15 mg cada 8 hs",
	} {
		if !projectionFixturePDFContains(t, pdfBytes, want) {
			t.Errorf("summary PDF missing %q", want)
		}
	}

	// 6. Update summary + verify optimistic lock + revision log
	updRes := do(http.MethodPut, fmt.Sprintf("%s/%d", basePed, created.ID), "integrity-owner", "COMPANY", pedPatient.ContextID, map[string]any{
		"expectedVersion":    created.Version,
		"label":              created.Label,
		"documentTitle":      created.DocumentTitle,
		"location":           created.Location,
		"includePerinatal":   true,
		"diagnosisText":      created.DiagnosisText,
		"presentIllnessText": created.PresentIllnessText,
		"treatmentText":      "- Baclofeno 15 mg cada 8 hs\n- Omeprazol 20 mg/día",
		"reason":             "Ajuste de dosis",
	})
	if updRes.Code != http.StatusOK {
		t.Fatalf("update failed: %d %s", updRes.Code, updRes.Body.String())
	}
	var updated ClinicalSummaryDocument
	if err := json.Unmarshal(updRes.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if updated.Version != 1 {
		t.Fatalf("expected version 1, got %d", updated.Version)
	}
	// Stale version conflict
	staleRes := do(http.MethodPut, fmt.Sprintf("%s/%d", basePed, created.ID), "integrity-owner", "COMPANY", pedPatient.ContextID, map[string]any{
		"expectedVersion":    0,
		"label":              created.Label,
		"documentTitle":      created.DocumentTitle,
		"location":           created.Location,
		"includePerinatal":   true,
		"diagnosisText":      created.DiagnosisText,
		"presentIllnessText": created.PresentIllnessText,
		"treatmentText":      "Otro",
	})
	if staleRes.Code != http.StatusConflict {
		t.Fatalf("expected 409 conflict, got %d", staleRes.Code)
	}

	// 7. In General Medicine, includePerinatal is forced to false and never appears in PDF
	genCreate := do(http.MethodPost, baseGen, "integrity-owner", "COMPANY", genContextID, map[string]any{
		"label":              "Control clínico",
		"includePerinatal":   true,
		"diagnosisText":      "Hipertensión arterial",
		"presentIllnessText": "En control ambulatorio.",
		"treatmentText":      "Enalapril 10 mg",
	})
	if genCreate.Code != http.StatusCreated {
		t.Fatalf("gen create failed: %d %s", genCreate.Code, genCreate.Body.String())
	}
	var genDoc ClinicalSummaryDocument
	if err := json.Unmarshal(genCreate.Body.Bytes(), &genDoc); err != nil {
		t.Fatal(err)
	}
	if genDoc.IncludePerinatal {
		t.Fatal("expected includePerinatal to be forced false outside pediatrics")
	}
	genPDF := do(http.MethodGet, fmt.Sprintf("%s/%d/pdf", baseGen, genDoc.ID), "integrity-owner", "COMPANY", genContextID, nil)
	if genPDF.Code != http.StatusOK {
		t.Fatalf("gen PDF failed: %d", genPDF.Code)
	}
	if projectionFixturePDFContains(t, genPDF.Body.Bytes(), "Antecedentes perinatológicos") {
		t.Fatal("non-pediatrics summary PDF included perinatal section")
	}

	// 8. Cross-owner isolation
	if got := do(http.MethodGet, basePed, "integrity-other", "COMPANY", otherContext, nil); got.Code != http.StatusNotFound {
		t.Fatalf("cross-owner read should be 404, got %d", got.Code)
	}

	// 9. Annulment
	delRes := do(http.MethodDelete, fmt.Sprintf("%s/%d", basePed, created.ID), "integrity-owner", "COMPANY", pedPatient.ContextID, map[string]any{
		"expectedVersion": updated.Version,
		"reason":          "Reemplazado por nuevo informe",
	})
	if delRes.Code != http.StatusNoContent {
		t.Fatalf("annul failed: %d %s", delRes.Code, delRes.Body.String())
	}
	afterDel := do(http.MethodGet, basePed, "integrity-owner", "COMPANY", pedPatient.ContextID, nil)
	if strings.TrimSpace(afterDel.Body.String()) != "[]" {
		t.Fatalf("expected empty list after annulment, got %s", afterDel.Body.String())
	}

	var revCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM clinical_revisions WHERE entity='CLINICAL_SUMMARY' AND entity_id=$1`, created.ID).Scan(&revCount); err != nil || revCount != 2 {
		t.Fatalf("expected 2 revisions (CORRECT + ANNUL), got %d err=%v", revCount, err)
	}
	var auditPDF int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM clinical_access_events WHERE patient_id=$1 AND operation='CLINICAL_SUMMARY_PDF' AND outcome='ARTIFACT_READY'`, pedPatient.ID).Scan(&auditPDF); err != nil || auditPDF != 1 {
		t.Fatalf("expected ARTIFACT_READY audit for summary PDF, got %d err=%v", auditPDF, err)
	}
}
