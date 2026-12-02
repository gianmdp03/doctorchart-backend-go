package wizard

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/syntah/doctorchart-backend-go/internal/api"
)

func TestEnsurePatientAffiliateFieldAndWithSystemHistory(t *testing.T) {
	v, err := NewValidator()
	if err != nil {
		t.Fatal(err)
	}

	legacyDef := map[string]any{
		"schemaVersion": json.Number("1"),
		"patientForm": map[string]any{
			"categories": []any{
				map[string]any{
					"key": "sys_patient_profile", "title": "Datos Personales", "enabled": true, "system": true,
					"fields": []any{
						map[string]any{"key": "sys_firstName", "label": "Nombre", "type": "TEXT", "required": true, "system": true},
						map[string]any{"key": "sys_lastName", "label": "Apellido", "type": "TEXT", "required": true, "system": true},
						map[string]any{"key": "sys_dni", "label": "DNI", "type": "TEXT", "required": true, "system": true},
						map[string]any{"key": "sys_dob", "label": "Fecha de nacimiento", "type": "DATE", "required": true, "system": true},
						map[string]any{"key": "sys_sex", "label": "Sexo", "type": "SELECT", "required": true, "system": true, "options": []any{map[string]any{"value": "FEMALE", "label": "Femenino"}}},
						map[string]any{"key": "sys_phone", "label": "Teléfono", "type": "TEXT", "required": false, "system": true},
						map[string]any{"key": "sys_email", "label": "Email", "type": "TEXT", "required": false, "system": true},
						map[string]any{"key": "sys_insurance", "label": "Obra social / Cobertura", "type": "TEXT", "required": false, "system": true},
						map[string]any{"key": "address", "label": "Dirección", "type": "TEXT", "required": false},
					},
				},
			},
		},
		"encounterForm": map[string]any{"categories": []any{}},
		"modulesConfig": map[string]any{"MEDICATION_CATALOG": false, "AI_ASSISTANT": false, "GROWTH_CHARTS": false},
	}

	raw, err := json.Marshal(legacyDef)
	if err != nil {
		t.Fatal(err)
	}
	upgradedRaw, err := WithSystemHistory(raw)
	if err != nil {
		t.Fatal(err)
	}
	upgraded, err := Decode(upgradedRaw)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Validate(upgraded); err != nil {
		t.Fatalf("upgraded definition invalid: %v", err)
	}
	if !HasPatientAffiliateField(upgraded) {
		t.Fatal("expected sys_insurance_affiliate to be injected")
	}

	fields := list(object(list(object(upgraded["patientForm"])["categories"])[0])["fields"])
	if len(fields) != 10 {
		t.Fatalf("expected 10 fields after injection, got %d", len(fields))
	}
	if text(object(fields[7])["key"]) != "sys_insurance" || text(object(fields[8])["key"]) != AffiliateFieldKey {
		t.Fatalf("expected affiliate field immediately after sys_insurance, got %v -> %v", object(fields[7])["key"], object(fields[8])["key"])
	}

	// Removing sys_insurance_affiliate in a transition must fail.
	if err := v.Transition(upgraded, legacyDef); err == nil {
		t.Fatal("expected transition removing sys_insurance_affiliate to fail")
	}

	// Existing Pediatrics form using insuranceMemberNumber must not be duplicated and must project properly.
	pedsForm := map[string]any{
		"categories": []any{
			map[string]any{
				"key": "sys_patient_profile", "title": "Datos Personales", "enabled": true, "system": true,
				"fields": []any{
					map[string]any{"key": "sys_firstName", "label": "Nombre", "type": "TEXT", "required": true, "system": true},
					map[string]any{"key": "sys_lastName", "label": "Apellido", "type": "TEXT", "required": true, "system": true},
					map[string]any{"key": "sys_dni", "label": "DNI", "type": "TEXT", "required": true, "system": true},
					map[string]any{"key": "sys_dob", "label": "Fecha de nacimiento", "type": "DATE", "required": true, "system": true},
					map[string]any{"key": "sys_sex", "label": "Sexo", "type": "SELECT", "required": true, "system": true, "options": []any{map[string]any{"value": "FEMALE", "label": "Femenino"}}},
					map[string]any{"key": "sys_phone", "label": "Teléfono", "type": "TEXT", "required": false, "system": true},
					map[string]any{"key": "sys_email", "label": "Email", "type": "TEXT", "required": false, "system": true},
					map[string]any{"key": "sys_insurance", "label": "Obra social / Cobertura", "type": "TEXT", "required": false, "system": true},
					map[string]any{"key": "insuranceMemberNumber", "label": "Nº de afiliado", "type": "TEXT", "required": false},
				},
			},
		},
	}
	pedsAfter := EnsurePatientAffiliateField(pedsForm)
	pedsFields := list(object(list(pedsAfter["categories"])[0])["fields"])
	if len(pedsFields) != 9 {
		t.Fatalf("expected existing insuranceMemberNumber to be preserved without duplication, got %d fields", len(pedsFields))
	}

	evalPeds, err := v.Evaluate(pedsAfter, map[string]any{
		"sys_firstName": "Franchesca", "sys_lastName": "Larraz", "sys_dni": "71235239",
		"sys_dob": "2026-10-29", "sys_sex": "FEMALE", "sys_insurance": "IOMA",
		"insuranceMemberNumber": " 0012345/00 ",
	}, map[string]any{"referenceDate": "2026-12-02"})
	if err != nil {
		t.Fatalf("peds evaluation failed: %v", err)
	}
	if evalPeds.Projections["patient.insurance"] != "IOMA" || evalPeds.Projections["patient.insurance.affiliate"] != "0012345/00" {
		t.Fatalf("unexpected peds projections: %#v", evalPeds.Projections)
	}

	evalSys, err := v.Evaluate(object(upgraded["patientForm"]), map[string]any{
		"sys_firstName": "Franchesca", "sys_lastName": "Larraz", "sys_dni": "71235239",
		"sys_dob": "2026-10-29", "sys_sex": "FEMALE", "sys_insurance": "IOMA",
		AffiliateFieldKey: "99887766",
	}, map[string]any{"referenceDate": "2026-12-02"})
	if err != nil {
		t.Fatalf("sys evaluation failed: %v", err)
	}
	if evalSys.Projections["patient.insurance"] != "IOMA" || evalSys.Projections["patient.insurance.affiliate"] != "99887766" {
		t.Fatalf("unexpected sys projections: %#v", evalSys.Projections)
	}

	// Non-system sys_insurance_affiliate must be rejected.
	bad := fixtureDefinition(t)
	fieldByKey(bad, "patientForm", AffiliateFieldKey)["system"] = false
	var failure *api.Error
	if err := v.Validate(bad); !errors.As(err, &failure) {
		t.Fatalf("expected non-system affiliate field to fail validation, got %v", err)
	}
}
