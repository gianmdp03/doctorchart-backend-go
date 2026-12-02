package clinical

import (
	"encoding/json"
	"testing"
)

func TestSyncPatientPerinatalAliasSemantics(t *testing.T) {
	snapshotBoth := json.RawMessage(`{
		"categories": [{
			"key": "perinatal_history",
			"enabled": true,
			"fields": [
				{"key": "gestationalAgeWeeks", "type": "NUMBER"},
				{"key": "gestationalAgeDays", "type": "NUMBER"},
				{"key": "birthWeightGrams", "type": "NUMBER"},
				{"key": "birthWeightKg", "type": "NUMBER"},
				{"key": "birthLengthCm", "type": "NUMBER"},
				{"key": "birthHeightCm", "type": "NUMBER"},
				{"key": "birthHeadCircumferenceCm", "type": "NUMBER"}
			]
		}]
	}`)
	personalData := json.RawMessage(`{
		"perinatalInfo": {"gestationalAgeWeeks": 36, "gestationalAgeDays": 4},
		"birthMeasurements": {"weightKg": 2.45, "heightCm": 46.5, "headCircumferenceCm": 32.5}
	}`)

	decodeValues := func(t *testing.T, p Patient) map[string]any {
		t.Helper()
		var values map[string]any
		if err := json.Unmarshal(p.Values, &values); err != nil {
			t.Fatalf("unmarshal values: %v", err)
		}
		return values
	}

	t.Run("simultaneous weight and length aliases both nil populate only primary alias", func(t *testing.T) {
		p := Patient{Snapshot: snapshotBoth, Values: json.RawMessage(`{}`), Personal: personalData}
		if err := syncPatientPerinatal(&p); err != nil {
			t.Fatal(err)
		}
		vals := decodeValues(t, p)
		if vals["birthWeightGrams"] != float64(2450) {
			t.Fatalf("expected birthWeightGrams=2450, got %v", vals["birthWeightGrams"])
		}
		if _, exists := vals["birthWeightKg"]; exists {
			t.Fatalf("expected birthWeightKg to remain unset when birthWeightGrams was nil, got %v", vals["birthWeightKg"])
		}
		if vals["birthLengthCm"] != 46.5 {
			t.Fatalf("expected birthLengthCm=46.5, got %v", vals["birthLengthCm"])
		}
		if _, exists := vals["birthHeightCm"]; exists {
			t.Fatalf("expected birthHeightCm to remain unset when birthLengthCm was nil, got %v", vals["birthHeightCm"])
		}
		if vals["birthHeadCircumferenceCm"] != 32.5 {
			t.Fatalf("expected birthHeadCircumferenceCm=32.5, got %v", vals["birthHeadCircumferenceCm"])
		}
	})

	t.Run("primary alias set and secondary alias nil populates secondary alias", func(t *testing.T) {
		p := Patient{
			Snapshot: snapshotBoth,
			Values:   json.RawMessage(`{"birthWeightGrams": 2500, "birthLengthCm": 47}`),
			Personal: personalData,
		}
		if err := syncPatientPerinatal(&p); err != nil {
			t.Fatal(err)
		}
		vals := decodeValues(t, p)
		if vals["birthWeightGrams"] != float64(2500) {
			t.Fatalf("expected existing birthWeightGrams preserved, got %v", vals["birthWeightGrams"])
		}
		if vals["birthWeightKg"] != 2.45 {
			t.Fatalf("expected birthWeightKg=2.45 when birthWeightGrams already set, got %v", vals["birthWeightKg"])
		}
		if vals["birthLengthCm"] != float64(47) {
			t.Fatalf("expected existing birthLengthCm preserved, got %v", vals["birthLengthCm"])
		}
		if vals["birthHeightCm"] != 46.5 {
			t.Fatalf("expected birthHeightCm=46.5 when birthLengthCm already set, got %v", vals["birthHeightCm"])
		}
	})

	t.Run("primary alias nil and secondary alias set populates only primary alias", func(t *testing.T) {
		p := Patient{
			Snapshot: snapshotBoth,
			Values:   json.RawMessage(`{"birthWeightKg": 2.6, "birthHeightCm": 48}`),
			Personal: personalData,
		}
		if err := syncPatientPerinatal(&p); err != nil {
			t.Fatal(err)
		}
		vals := decodeValues(t, p)
		if vals["birthWeightGrams"] != float64(2450) || vals["birthWeightKg"] != 2.6 {
			t.Fatalf("unexpected weight values: %+v", vals)
		}
		if vals["birthLengthCm"] != 46.5 || vals["birthHeightCm"] != float64(48) {
			t.Fatalf("unexpected length values: %+v", vals)
		}
	})

	t.Run("both aliases already set leaves both untouched", func(t *testing.T) {
		p := Patient{
			Snapshot: snapshotBoth,
			Values:   json.RawMessage(`{"birthWeightGrams": 2500, "birthWeightKg": 2.5, "birthLengthCm": 47, "birthHeightCm": 47.5}`),
			Personal: personalData,
		}
		if err := syncPatientPerinatal(&p); err != nil {
			t.Fatal(err)
		}
		vals := decodeValues(t, p)
		if vals["birthWeightGrams"] != float64(2500) || vals["birthWeightKg"] != 2.5 {
			t.Fatalf("weight values were overwritten: %+v", vals)
		}
		if vals["birthLengthCm"] != float64(47) || vals["birthHeightCm"] != 47.5 {
			t.Fatalf("length values were overwritten: %+v", vals)
		}
	})

	t.Run("single alias forms populate that alias", func(t *testing.T) {
		snapshotSingle := json.RawMessage(`{
			"categories": [{
				"key": "perinatal_history",
				"enabled": true,
				"fields": [
					{"key": "birthWeightKg", "type": "NUMBER"},
					{"key": "birthHeightCm", "type": "NUMBER"}
				]
			}]
		}`)
		p := Patient{Snapshot: snapshotSingle, Values: json.RawMessage(`{}`), Personal: personalData}
		if err := syncPatientPerinatal(&p); err != nil {
			t.Fatal(err)
		}
		vals := decodeValues(t, p)
		if vals["birthWeightKg"] != 2.45 {
			t.Fatalf("expected birthWeightKg=2.45, got %v", vals["birthWeightKg"])
		}
		if vals["birthHeightCm"] != 46.5 {
			t.Fatalf("expected birthHeightCm=46.5, got %v", vals["birthHeightCm"])
		}
	})

	t.Run("mirrorPerinatalIntoFormValues retains overwrite and nil-clearing semantics", func(t *testing.T) {
		p := Patient{
			Snapshot: snapshotBoth,
			Values:   json.RawMessage(`{"birthWeightGrams": 9999, "birthWeightKg": 9.9, "birthLengthCm": 99, "birthHeightCm": 88}`),
		}
		if err := mirrorPerinatalIntoFormValues(&p, map[string]any{
			"birthMeasurements": map[string]any{"weightKg": 3.1, "heightCm": 50.0},
		}); err != nil {
			t.Fatal(err)
		}
		vals := decodeValues(t, p)
		if vals["birthWeightGrams"] != float64(3100) || vals["birthWeightKg"] != 9.9 {
			t.Fatalf("mirror weight mismatch: %+v", vals)
		}
		if vals["birthLengthCm"] != float64(50) || vals["birthHeightCm"] != float64(50) {
			t.Fatalf("mirror height mismatch: %+v", vals)
		}
		if v, exists := vals["birthHeadCircumferenceCm"]; !exists || v != nil {
			t.Fatalf("expected birthHeadCircumferenceCm cleared to nil, got exists=%v val=%v", exists, v)
		}
	})
}
