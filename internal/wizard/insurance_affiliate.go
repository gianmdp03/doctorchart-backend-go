package wizard

import "slices"

// AffiliateFieldKey is the canonical system field key for the patient's health insurance affiliate number.
const AffiliateFieldKey = "sys_insurance_affiliate"

func defaultAffiliateField() map[string]any {
	return map[string]any{
		"key":         AffiliateFieldKey,
		"label":       "Nº de afiliado",
		"type":        "TEXT",
		"required":    false,
		"system":      true,
		"placeholder": "Ej.: 12345678/00 (opcional)",
	}
}

func isAffiliateProjectionField(key string) bool {
	return slices.Contains(projectionTargets(key), "patient.insurance.affiliate")
}

// HasPatientAffiliateField returns true when patientForm defines an enabled field
// projecting to patient.insurance.affiliate.
func HasPatientAffiliateField(definition map[string]any) bool {
	if definition == nil {
		return false
	}
	form := object(definition["patientForm"])
	for _, rawCategory := range list(form["categories"]) {
		category := object(rawCategory)
		if !flag(category["enabled"]) {
			continue
		}
		for _, rawField := range list(category["fields"]) {
			if isAffiliateProjectionField(text(object(rawField)["key"])) {
				return true
			}
		}
	}
	return false
}

// EnsurePatientAffiliateField guarantees that patientForm with sys_patient_profile
// exposes an optional affiliate number field right after sys_insurance unless a
// field projecting to patient.insurance.affiliate is already present.
func EnsurePatientAffiliateField(form map[string]any) map[string]any {
	if form == nil {
		return form
	}
	categories := list(form["categories"])
	if len(categories) == 0 {
		return form
	}
	profileIdx := -1
	for i, rawCategory := range categories {
		category := object(rawCategory)
		if text(category["key"]) == "sys_patient_profile" {
			profileIdx = i
		}
		for _, rawField := range list(category["fields"]) {
			if isAffiliateProjectionField(text(object(rawField)["key"])) {
				return form
			}
		}
	}
	if profileIdx == -1 {
		return form
	}

	next := make(map[string]any, len(form))
	for k, v := range form {
		next[k] = v
	}
	updatedCategories := make([]any, len(categories))
	for i, rawCategory := range categories {
		if i != profileIdx {
			updatedCategories[i] = rawCategory
			continue
		}
		category := object(rawCategory)
		copiedCategory := make(map[string]any, len(category))
		for k, v := range category {
			copiedCategory[k] = v
		}
		origFields := list(category["fields"])
		newFields := make([]any, 0, len(origFields)+1)
		inserted := false
		for _, rawField := range origFields {
			newFields = append(newFields, rawField)
			if !inserted && text(object(rawField)["key"]) == "sys_insurance" {
				newFields = append(newFields, defaultAffiliateField())
				inserted = true
			}
		}
		if !inserted {
			newFields = append(newFields, defaultAffiliateField())
		}
		copiedCategory["fields"] = newFields
		updatedCategories[i] = copiedCategory
	}
	next["categories"] = updatedCategories
	return next
}
