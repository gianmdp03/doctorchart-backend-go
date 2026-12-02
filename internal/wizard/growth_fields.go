package wizard

import (
	"encoding/json"
	"maps"
	"strings"
)

type growthFieldSpec struct {
	target string
	field  map[string]any
}

func defaultEncounterGrowthSpecs(includeHead bool) []growthFieldSpec {
	specs := []growthFieldSpec{
		{
			target: "encounter.weightKg",
			field: map[string]any{
				"key":      "weightKg",
				"label":    "Peso",
				"type":     "NUMBER",
				"unit":     "kg",
				"minimum":  json.Number("0"),
				"required": false,
			},
		},
		{
			target: "encounter.heightCm",
			field: map[string]any{
				"key":      "heightCm",
				"label":    "Longitud / talla",
				"type":     "NUMBER",
				"unit":     "cm",
				"minimum":  json.Number("0"),
				"required": false,
			},
		},
	}
	if includeHead {
		specs = append(specs, growthFieldSpec{
			target: "encounter.headCircumferenceCm",
			field: map[string]any{
				"key":      "headCircumferenceCm",
				"label":    "Perímetro cefálico",
				"type":     "NUMBER",
				"unit":     "cm",
				"minimum":  json.Number("0"),
				"required": false,
			},
		})
	}
	return specs
}

// EnsureEncounterGrowthFields guarantees that a new encounter template in a
// growth-chart-enabled specialty includes canonical numeric weight and height
// fields (and optionally head circumference) unless fields projecting to those
// targets are already present.
func EnsureEncounterGrowthFields(form map[string]any, includeHead bool) map[string]any {
	if form == nil {
		return form
	}
	presentTargets := map[string]bool{}
	categories := list(form["categories"])
	for _, rawCategory := range categories {
		category := object(rawCategory)
		for _, rawField := range list(category["fields"]) {
			for _, target := range projectionTargets(text(object(rawField)["key"])) {
				presentTargets[target] = true
			}
		}
	}

	var missing []any
	for _, spec := range defaultEncounterGrowthSpecs(includeHead) {
		if !presentTargets[spec.target] {
			missing = append(missing, maps.Clone(spec.field))
		}
	}
	if len(missing) == 0 {
		return form
	}

	next := maps.Clone(form)
	targetIdx := -1
	for i, rawCategory := range categories {
		key := strings.ToLower(text(object(rawCategory)["key"]))
		if key == "measurements" || strings.Contains(key, "measure") || strings.Contains(key, "antropo") {
			targetIdx = i
			break
		}
	}

	if targetIdx >= 0 {
		updated := make([]any, len(categories))
		for i, rawCategory := range categories {
			if i != targetIdx {
				updated[i] = rawCategory
				continue
			}
			copied := maps.Clone(object(rawCategory))
			copied["enabled"] = true
			fields := append([]any{}, list(copied["fields"])...)
			fields = append(fields, missing...)
			copied["fields"] = fields
			updated[i] = copied
		}
		next["categories"] = updated
		return next
	}

	measurementsCat := map[string]any{
		"key":     "measurements",
		"title":   "Antropometría",
		"enabled": true,
		"fields":  missing,
	}
	insertAt := 0
	if len(categories) > 0 {
		insertAt = 1
	}
	updated := make([]any, 0, len(categories)+1)
	updated = append(updated, categories[:insertAt]...)
	updated = append(updated, measurementsCat)
	updated = append(updated, categories[insertAt:]...)
	next["categories"] = updated
	return next
}

// BuildBlankEncounterForm returns a minimal encounter template structure.
// When includeGrowth is true, it includes canonical weight, height, and head
// circumference numeric fields by default.
func BuildBlankEncounterForm(includeGrowth bool) map[string]any {
	categories := []any{
		map[string]any{
			"key":     "reason",
			"title":   "Motivo de consulta",
			"enabled": true,
			"fields": []any{
				map[string]any{
					"key":         "sys_disease",
					"label":       "Enfermedad",
					"type":        "TEXT",
					"required":    false,
					"system":      true,
					"placeholder": "Ej.: Control de salud (opcional)",
				},
				map[string]any{
					"key":      "chiefComplaint",
					"label":    "Motivo de consulta",
					"type":     "TEXTAREA",
					"required": true,
				},
				map[string]any{
					"key":      "presentIllness",
					"label":    "Evolución",
					"type":     "TEXTAREA",
					"required": false,
				},
			},
		},
	}
	if includeGrowth {
		var fields []any
		for _, spec := range defaultEncounterGrowthSpecs(true) {
			fields = append(fields, maps.Clone(spec.field))
		}
		categories = append(categories, map[string]any{
			"key":     "measurements",
			"title":   "Antropometría",
			"enabled": true,
			"fields":  fields,
		})
	}
	categories = append(categories,
		map[string]any{
			"key":     "assessment",
			"title":   "Evaluación",
			"enabled": true,
			"fields": []any{
				map[string]any{
					"key":      "diagnosis",
					"label":    "Evaluación / diagnóstico",
					"type":     "TEXTAREA",
					"required": false,
				},
			},
		},
		map[string]any{
			"key":     "plan",
			"title":   "Plan e indicaciones",
			"enabled": true,
			"fields": []any{
				map[string]any{
					"key":      "treatment",
					"label":    "Plan terapéutico",
					"type":     "TEXTAREA",
					"required": false,
				},
				map[string]any{
					"key":      "followUpInstructions",
					"label":    "Indicaciones de seguimiento",
					"type":     "TEXTAREA",
					"required": false,
				},
			},
		},
	)
	return map[string]any{"categories": categories}
}
