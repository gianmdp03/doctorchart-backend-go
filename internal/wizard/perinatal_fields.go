package wizard

import "slices"

const PerinatalCategoryKey = "perinatal_history"

func defaultPerinatalGrowthFields() []struct {
	target string
	after  string
	field  map[string]any
} {
	return []struct {
		target string
		after  string
		field  map[string]any
	}{
		{
			target: "patient.perinatalInfo.gestationalAgeWeeks",
			after:  "",
			field: map[string]any{
				"key":         "gestationalAgeWeeks",
				"label":       "Edad gestacional (EG)",
				"type":        "NUMBER",
				"unit":        "sem",
				"minimum":     22,
				"maximum":     44,
				"required":    false,
				"placeholder": "22 a 44",
			},
		},
		{
			target: "patient.perinatalInfo.gestationalAgeDays",
			after:  "patient.perinatalInfo.gestationalAgeWeeks",
			field: map[string]any{
				"key":         "gestationalAgeDays",
				"label":       "Edad gestacional (días adicionales)",
				"type":        "NUMBER",
				"unit":        "días",
				"minimum":     0,
				"maximum":     6,
				"required":    false,
				"placeholder": "0 a 6 (ej.: 5 para 32+5)",
			},
		},
		{
			target: "patient.birthMeasurements.weightKg",
			after:  "patient.perinatalInfo.gestationalAgeDays",
			field: map[string]any{
				"key":         "birthWeightGrams",
				"label":       "Peso al nacer",
				"type":        "NUMBER",
				"unit":        "g",
				"minimum":     0,
				"maximum":     10000,
				"required":    false,
				"placeholder": "Ej.: 1550",
			},
		},
		{
			target: "patient.birthMeasurements.heightCm",
			after:  "patient.birthMeasurements.weightKg",
			field: map[string]any{
				"key":         "birthLengthCm",
				"label":       "Longitud / talla al nacer",
				"type":        "NUMBER",
				"unit":        "cm",
				"minimum":     10,
				"maximum":     80,
				"required":    false,
				"placeholder": "Ej.: 40.5",
			},
		},
		{
			target: "patient.birthMeasurements.headCircumferenceCm",
			after:  "patient.birthMeasurements.heightCm",
			field: map[string]any{
				"key":         "birthHeadCircumferenceCm",
				"label":       "Perímetro cefálico al nacer",
				"type":        "NUMBER",
				"unit":        "cm",
				"minimum":     10,
				"maximum":     60,
				"required":    false,
				"placeholder": "Ej.: 28.0",
			},
		},
	}
}

func fieldProjectsTo(rawField any, target string) bool {
	return slices.Contains(projectionTargets(text(object(rawField)["key"])), target)
}

// HasPerinatalGrowthFields returns true when patientForm either has no perinatal_history
// category or already exposes all 5 perinatal anthropometry projection targets.
func HasPerinatalGrowthFields(form map[string]any) bool {
	if form == nil {
		return true
	}
	hasPerinatalCategory := false
	presentTargets := map[string]bool{}
	for _, rawCategory := range list(form["categories"]) {
		category := object(rawCategory)
		if text(category["key"]) == PerinatalCategoryKey {
			hasPerinatalCategory = true
		}
		for _, rawField := range list(category["fields"]) {
			for _, t := range projectionTargets(text(object(rawField)["key"])) {
				presentTargets[t] = true
			}
		}
	}
	if !hasPerinatalCategory {
		return true
	}
	for _, spec := range defaultPerinatalGrowthFields() {
		if !presentTargets[spec.target] {
			return false
		}
	}
	return true
}

// EnsurePerinatalGrowthFields ensures that any patientForm containing perinatal_history
// includes the complete gestational-age (weeks + days) and birth-size (weight, length,
// head circumference) fields required by INTERGROWTH-21st charts, without overwriting
// existing fields or creating perinatal_history in specialties that do not use it.
func EnsurePerinatalGrowthFields(form map[string]any) map[string]any {
	if form == nil || HasPerinatalGrowthFields(form) {
		return form
	}
	categories := list(form["categories"])
	perinatalIdx := -1
	presentTargets := map[string]bool{}
	existingKeys := map[string]bool{}
	for i, rawCategory := range categories {
		category := object(rawCategory)
		if text(category["key"]) == PerinatalCategoryKey {
			perinatalIdx = i
		}
		for _, rawField := range list(category["fields"]) {
			key := text(object(rawField)["key"])
			existingKeys[key] = true
			for _, t := range projectionTargets(key) {
				presentTargets[t] = true
			}
		}
	}
	if perinatalIdx == -1 {
		return form
	}

	category := object(categories[perinatalIdx])
	fields := append([]any{}, list(category["fields"])...)
	changed := false
	for _, spec := range defaultPerinatalGrowthFields() {
		if presentTargets[spec.target] || existingKeys[text(spec.field["key"])] {
			continue
		}
		insertIdx := -1
		if spec.after != "" {
			for idx, rawField := range fields {
				if fieldProjectsTo(rawField, spec.after) {
					insertIdx = idx + 1
				}
			}
		}
		if insertIdx < 0 {
			insertIdx = 0
		}
		fields = slices.Insert(fields, insertIdx, any(spec.field))
		presentTargets[spec.target] = true
		existingKeys[text(spec.field["key"])] = true
		changed = true
	}
	if !changed {
		return form
	}

	next := make(map[string]any, len(form))
	for k, v := range form {
		next[k] = v
	}
	updatedCategories := make([]any, len(categories))
	for i, rawCategory := range categories {
		if i != perinatalIdx {
			updatedCategories[i] = rawCategory
			continue
		}
		copiedCategory := make(map[string]any, len(category))
		for k, v := range category {
			copiedCategory[k] = v
		}
		copiedCategory["fields"] = fields
		updatedCategories[i] = copiedCategory
	}
	next["categories"] = updatedCategories
	return next
}
