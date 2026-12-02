package wizard

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/syntah/doctorchart-backend-go/internal/api"
)

func TestEnsurePerinatalGrowthFieldsAndProjections(t *testing.T) {
	v, err := NewValidator()
	if err != nil {
		t.Fatal(err)
	}

	legacyPeds := map[string]any{
		"schemaVersion": json.Number("1"),
		"patientForm": map[string]any{
			"categories": []any{
				minimalPatientForm()["categories"].([]any)[0],
				map[string]any{
					"key":     "perinatal_history",
					"title":   "ANTECEDENTES PERINATOLÓGICOS",
					"enabled": true,
					"fields": []any{
						map[string]any{"key": "gestationalAgeWeeks", "label": "Edad gestacional (EG)", "type": "NUMBER", "unit": "sem", "minimum": 0, "required": false},
						map[string]any{"key": "birthWeightGrams", "label": "Peso al nacer", "type": "NUMBER", "unit": "g", "minimum": 0, "required": false},
						map[string]any{"key": "deliveryType", "label": "Tipo de parto", "type": "TEXT", "required": false},
					},
				},
			},
		},
		"encounterForm": map[string]any{"categories": []any{}},
		"modulesConfig": map[string]any{"MEDICATION_CATALOG": true, "AI_ASSISTANT": false, "GROWTH_CHARTS": true},
	}

	raw, err := json.Marshal(legacyPeds)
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
		t.Fatalf("upgraded pediatric wizard invalid: %v", err)
	}

	patientForm := object(upgraded["patientForm"])
	if !HasPerinatalGrowthFields(patientForm) {
		t.Fatal("expected HasPerinatalGrowthFields(patientForm) = true")
	}

	perinatalCat := object(list(patientForm["categories"])[1])
	gotKeys := []string{}
	for _, rf := range list(perinatalCat["fields"]) {
		gotKeys = append(gotKeys, text(object(rf)["key"]))
	}
	wantKeys := []string{"gestationalAgeWeeks", "gestationalAgeDays", "birthWeightGrams", "birthLengthCm", "birthHeadCircumferenceCm", "deliveryType"}
	if len(gotKeys) != len(wantKeys) {
		t.Fatalf("got perinatal keys %v, want %v", gotKeys, wantKeys)
	}
	for i := range wantKeys {
		if gotKeys[i] != wantKeys[i] {
			t.Fatalf("at index %d got %q, want %q (all=%v)", i, gotKeys[i], wantKeys[i], gotKeys)
		}
	}

	eval, err := v.Evaluate(patientForm, map[string]any{
		"sys_firstName":            "Lucio",
		"sys_lastName":             "Pérez",
		"sys_dni":                  "55123456",
		"sys_dob":                  "2026-10-15",
		"sys_sex":                  "MALE",
		"gestationalAgeWeeks":      json.Number("32"),
		"gestationalAgeDays":       json.Number("5"),
		"birthWeightGrams":         json.Number("1550"),
		"birthLengthCm":            json.Number("40.5"),
		"birthHeadCircumferenceCm": json.Number("28"),
	}, map[string]any{"referenceDate": "2026-12-01"})
	if err != nil {
		t.Fatalf("Evaluate valid perinatal values failed: %v", err)
	}
	if eval.Projections["patient.perinatalInfo.gestationalAgeWeeks"] != 32 ||
		eval.Projections["patient.perinatalInfo.gestationalAgeDays"] != 5 ||
		eval.Projections["patient.birthMeasurements.weightKg"] != 1.55 ||
		eval.Projections["patient.birthMeasurements.heightCm"] != 40.5 ||
		eval.Projections["patient.birthMeasurements.headCircumferenceCm"] != 28.0 {
		t.Fatalf("unexpected perinatal projections: %#v", eval.Projections)
	}

	// Out-of-range gestational age weeks and days without weeks must fail.
	var apiErr *api.Error
	if _, err := v.Evaluate(patientForm, map[string]any{
		"sys_firstName":       "Lucio",
		"sys_lastName":        "Pérez",
		"sys_dni":             "55123456",
		"sys_dob":             "2026-10-15",
		"sys_sex":             "MALE",
		"gestationalAgeWeeks": json.Number("20"),
	}, map[string]any{"referenceDate": "2026-12-01"}); !errors.As(err, &apiErr) {
		t.Fatalf("expected validation error for 20 weeks, got %v", err)
	}
	if _, err := v.Evaluate(patientForm, map[string]any{
		"sys_firstName":      "Lucio",
		"sys_lastName":       "Pérez",
		"sys_dni":            "55123456",
		"sys_dob":            "2026-10-15",
		"sys_sex":            "MALE",
		"gestationalAgeDays": json.Number("3"),
	}, map[string]any{"referenceDate": "2026-12-01"}); !errors.As(err, &apiErr) {
		t.Fatalf("expected validation error when days > 0 without weeks, got %v", err)
	}

	// Non-pediatric specialties without perinatal_history remain untouched.
	adultForm := minimalPatientForm()
	if len(list(EnsurePerinatalGrowthFields(adultForm)["categories"])) != 1 {
		t.Fatal("EnsurePerinatalGrowthFields unexpectedly added categories to non-pediatric form")
	}

	// Custom encounter templates with Spanish anthropometric labels project to encounter measurements.
	customEncounter := map[string]any{
		"categories": []any{
			map[string]any{
				"key":     "antropometria",
				"title":   "Antropometría",
				"enabled": true,
				"fields": []any{
					map[string]any{"key": "Peso", "label": "Peso", "type": "NUMBER", "unit": "kg", "required": false},
					map[string]any{"key": "Longitud", "label": "Longitud", "type": "NUMBER", "unit": "cm", "required": false},
					map[string]any{"key": "Perimetro_cefalico", "label": "Perímetro cefálico", "type": "NUMBER", "unit": "cm", "required": false},
				},
			},
		},
	}
	encEval, err := v.Evaluate(customEncounter, map[string]any{
		"Peso":               json.Number("2.15"),
		"Longitud":           json.Number("44.2"),
		"Perimetro_cefalico": json.Number("31.1"),
	}, nil)
	if err != nil {
		t.Fatalf("custom encounter evaluation failed: %v", err)
	}
	if encEval.Projections["encounter.weightKg"] != 2.15 ||
		encEval.Projections["encounter.heightCm"] != 44.2 ||
		encEval.Projections["encounter.headCircumferenceCm"] != 31.1 {
		t.Fatalf("unexpected custom encounter projections: %#v", encEval.Projections)
	}

	// Verify seed.json Pediatrics definitions pass full wizard validation.
	seedBytes, err := os.ReadFile(filepath.Join("..", "bootstrap", "seed.json"))
	if err != nil {
		t.Fatal(err)
	}
	var seed struct {
		Specialties []struct {
			Code      string          `json:"code"`
			Draft     json.RawMessage `json:"draft_definition"`
			Published json.RawMessage `json:"published_definition"`
		} `json:"specialties"`
	}
	if err := json.Unmarshal(seedBytes, &seed); err != nil {
		t.Fatal(err)
	}
	for _, sp := range seed.Specialties {
		for name, defBytes := range map[string]json.RawMessage{"draft": sp.Draft, "published": sp.Published} {
			if len(defBytes) == 0 || string(defBytes) == "null" {
				continue
			}
			def, err := Decode(defBytes)
			if err != nil {
				t.Fatalf("decode seed %s (%s): %v", sp.Code, name, err)
			}
			if err := v.Validate(def); err != nil {
				t.Fatalf("validate seed %s (%s): %v", sp.Code, name, err)
			}
			if sp.Code == "pediatrics" && !HasPerinatalGrowthFields(object(def["patientForm"])) {
				t.Fatalf("seed pediatrics (%s) missing perinatal growth fields", name)
			}
		}
	}
}
