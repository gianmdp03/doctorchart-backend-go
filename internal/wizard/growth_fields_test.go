package wizard

import (
	"encoding/json"
	"testing"
)

func TestEnsureEncounterGrowthFieldsAndBlankForm(t *testing.T) {
	validator, err := NewValidator()
	if err != nil {
		t.Fatal(err)
	}

	blankPed := EnsureEncounterDiseaseField(WithClinicalHistory(BuildBlankEncounterForm(true)))
	if err := validator.ValidateEncounterForm(blankPed); err != nil {
		t.Fatalf("blank pediatric form failed validation: %v", err)
	}
	pedFields, _ := formFields(blankPed)
	for _, key := range []string{"weightKg", "heightCm", "headCircumferenceCm"} {
		if _, ok := pedFields[key]; !ok {
			t.Fatalf("expected %s in blank pediatric form", key)
		}
	}

	blankGen := EnsureEncounterDiseaseField(WithClinicalHistory(BuildBlankEncounterForm(false)))
	if err := validator.ValidateEncounterForm(blankGen); err != nil {
		t.Fatalf("blank non-growth form failed validation: %v", err)
	}
	genFields, _ := formFields(blankGen)
	for _, key := range []string{"weightKg", "heightCm", "headCircumferenceCm"} {
		if _, ok := genFields[key]; ok {
			t.Fatalf("did not expect %s in non-growth blank form", key)
		}
	}

	// Cloning an older-children template (weight + height, no head) should NOT add headCircumferenceCm when includeHead=false.
	older, err := Decode(json.RawMessage(`{"categories":[
		{"key":"reason","title":"Motivo","enabled":true,"fields":[{"key":"sys_disease","label":"Enfermedad","type":"TEXT","required":false,"system":true},{"key":"chiefComplaint","label":"Motivo","type":"TEXTAREA","required":true}]},
		{"key":"measurements","title":"Antropometría","enabled":true,"fields":[{"key":"weightKg","label":"Peso","type":"NUMBER","required":true},{"key":"heightCm","label":"Talla","type":"NUMBER","required":true}]}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	ensuredOlder := EnsureEncounterGrowthFields(older, false)
	olderFields, _ := formFields(ensuredOlder)
	if _, ok := olderFields["headCircumferenceCm"]; ok {
		t.Fatal("should not force headCircumferenceCm when cloning template without it")
	}

	// Cloning a template with missing measurements restores weightKg and heightCm.
	noMeasures, err := Decode(json.RawMessage(`{"categories":[
		{"key":"reason","title":"Motivo","enabled":true,"fields":[{"key":"sys_disease","label":"Enfermedad","type":"TEXT","required":false,"system":true},{"key":"chiefComplaint","label":"Motivo","type":"TEXTAREA","required":true}]}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	restored := EnsureEncounterGrowthFields(noMeasures, false)
	restoredFields, _ := formFields(restored)
	if _, ok := restoredFields["weightKg"]; !ok {
		t.Fatal("expected weightKg to be injected")
	}
	if _, ok := restoredFields["heightCm"]; !ok {
		t.Fatal("expected heightCm to be injected")
	}
	if err := validator.ValidateEncounterForm(WithClinicalHistory(restored)); err != nil {
		t.Fatalf("restored form failed validation: %v", err)
	}

	// Existing alias should prevent projection collision.
	aliasForm, err := Decode(json.RawMessage(`{"categories":[
		{"key":"reason","title":"Motivo","enabled":true,"fields":[{"key":"sys_disease","label":"Enfermedad","type":"TEXT","required":false,"system":true},{"key":"chiefComplaint","label":"Motivo","type":"TEXTAREA","required":true}]},
		{"key":"measurements","title":"Mediciones","enabled":true,"fields":[{"key":"Peso_kg_","label":"Peso (kg)","type":"NUMBER","required":false},{"key":"Talla_cm_","label":"Talla (cm)","type":"NUMBER","required":false}]}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	ensuredAlias := EnsureEncounterGrowthFields(aliasForm, false)
	if err := validator.ValidateEncounterForm(WithClinicalHistory(ensuredAlias)); err != nil {
		t.Fatalf("ensured alias form failed validation: %v", err)
	}
}

func TestNormalizedEncounterMeasurementAliases(t *testing.T) {
	form, err := Decode(json.RawMessage(`{"categories":[
		{"key":"measurements","title":"Antropometría","enabled":true,"fields":[
			{"key":"Peso_kg_","label":"Peso (kg)","type":"NUMBER","required":false},
			{"key":"Estatura","label":"Estatura","type":"NUMBER","required":false},
			{"key":"Perimetro_cefalico_cm_","label":"PC","type":"NUMBER","required":false}
		]}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	projected := ClinicalProjections(form, map[string]any{
		"Peso_kg_":               json.Number("42.5"),
		"Estatura":               json.Number("152.0"),
		"Perimetro_cefalico_cm_": json.Number("53.2"),
	})
	if projected["encounter.weightKg"] != 42.5 {
		t.Fatalf("expected weight 42.5, got %v", projected["encounter.weightKg"])
	}
	if projected["encounter.heightCm"] != 152.0 {
		t.Fatalf("expected height 152.0, got %v", projected["encounter.heightCm"])
	}
	if projected["encounter.headCircumferenceCm"] != 53.2 {
		t.Fatalf("expected head 53.2, got %v", projected["encounter.headCircumferenceCm"])
	}
}
