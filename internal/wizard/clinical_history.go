package wizard

import (
	"encoding/json"
	"maps"
	"strings"

	"github.com/syntah/doctorchart-backend-go/internal/api"
)

// WithClinicalHistory makes the former system history block specialty-owned.
// It never adds missing categories or fields: a deliberate removal stays removed.
// Stored snapshots and values are left intact.
func WithClinicalHistory(form map[string]any) map[string]any {
	next := maps.Clone(form)
	if next == nil {
		next = map[string]any{}
	}
	categories := append([]any{}, list(form["categories"])...)
	for i, raw := range categories {
		category := object(raw)
		if category["key"] != "sys_clinical_history" {
			continue
		}
		copyCategory := maps.Clone(category)
		delete(copyCategory, "system")
		fields := make([]any, 0, len(list(category["fields"])))
		for _, rawField := range list(category["fields"]) {
			copyField := maps.Clone(object(rawField))
			delete(copyField, "system")
			fields = append(fields, copyField)
		}
		copyCategory["fields"] = fields
		categories[i] = copyCategory
	}
	next["categories"] = categories
	return next
}

func WithSystemHistory(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return raw, nil
	}
	definition, err := Decode(raw)
	if err != nil {
		return nil, err
	}
	for _, section := range []string{"patientForm", "encounterForm"} {
		if form, ok := definition[section].(map[string]any); ok {
			updated := WithClinicalHistory(form)
			if section == "patientForm" {
				updated = EnsurePatientAffiliateField(updated)
				updated = EnsurePerinatalGrowthFields(updated)
			}
			if section == "encounterForm" {
				updated = EnsureEncounterDiseaseField(updated)
			}
			definition[section] = updated
		}
	}
	return json.Marshal(definition)
}

func ClinicalHistoryGroups() [3]struct{ Status, Details, Kind string } {
	return [3]struct{ Status, Details, Kind string }{
		{"sys_allergyStatus", "sys_allergies", "ALLERGY"},
		{"sys_conditionStatus", "sys_conditions", "PROBLEM"},
		{"sys_medicationStatus", "sys_medications", "MEDICATION"},
	}
}

// Replacement updates from older clients must not silently erase a group they
// did not send. Explicit UNKNOWN/NONE/PRESENT choices remain deliberate edits.
func RetainUnreviewedHistory(previous, next map[string]any) {
	for _, g := range ClinicalHistoryGroups() {
		_, status := next[g.Status]
		_, details := next[g.Details]
		if !status && !details {
			if value, ok := previous[g.Status]; ok {
				next[g.Status] = value
			}
			if value, ok := previous[g.Details]; ok {
				next[g.Details] = value
			}
		}
	}
	if _, ok := next["sys_historySource"]; !ok {
		if source, ok := previous["sys_historySource"]; ok {
			next["sys_historySource"] = source
		}
	}
}

func clinicalHistoryErrors(values map[string]any, visible func(string) bool) []api.FieldError {
	issues := []api.FieldError{}
	for _, group := range ClinicalHistoryGroups() {
		if !visible(group.Status) || !visible(group.Details) {
			continue
		}
		status, _ := values[group.Status].(string)
		details, _ := values[group.Details].(string)
		code := ""
		if status == "PRESENT" && strings.TrimSpace(details) == "" {
			code = "REQUIRED"
		}
		if status != "PRESENT" && strings.TrimSpace(details) != "" {
			code = "CLINICAL_STATUS_REQUIRED"
		}
		if api.JavaLength(details) > 4000 {
			code = "TEXT_TOO_LONG"
		}
		if code != "" {
			issues = append(issues, api.FieldError{Path: valuePath(group.Details), Code: code})
		}
	}
	return issues
}
