package wizard

import (
	"maps"
	"slices"
)

const heightMeasurementModeKey = "heightMeasurementMode"

// DefaultHeightMeasurementMode records the age-appropriate measurement workflow
// for new encounters when no explicit position was provided.
func (e Evaluation) DefaultHeightMeasurementMode(ageDays int) {
	if e.Projections["encounter.heightCm"] != nil && e.Values[heightMeasurementModeKey] == nil {
		if ageDays >= 0 && ageDays <= 730 {
			e.Values[heightMeasurementModeKey] = "RECUMBENT"
		} else {
			e.Values[heightMeasurementModeKey] = "STANDING"
		}
	}
}

// DefaultStandingHeight records the measurement workflow for new encounters.
// Explicit positions from existing API clients take precedence.
func (e Evaluation) DefaultStandingHeight() {
	e.DefaultHeightMeasurementMode(731)
}

// NewEncounterForm prepares measurement metadata and makes legacy appointment
// dates optional. Existing encounters keep their saved definitions.
func NewEncounterForm(form map[string]any) map[string]any {
	next := maps.Clone(form)
	categories := append([]any{}, list(form["categories"])...)
	target, height := -1, -1
	for i, raw := range categories {
		category := maps.Clone(object(raw))
		if category == nil {
			continue
		}
		fields := append([]any{}, list(category["fields"])...)
		fields = slices.DeleteFunc(fields, func(raw any) bool {
			return text(object(raw)["key"]) == heightMeasurementModeKey
		})
		for j, rawField := range fields {
			field := object(rawField)
			switch text(field["key"]) {
			case "followUpDate", "encounter.followUpDate":
				optional := maps.Clone(field)
				optional["required"] = false
				fields[j] = optional
			}
		}
		if target < 0 || !flag(object(categories[target])["enabled"]) && flag(category["enabled"]) {
			for j, rawField := range fields {
				field := object(rawField)
				key := text(field["key"])
				if field["type"] == "NUMBER" && encounterMeasurementTarget(key) == "encounter.heightCm" {
					target, height = i, j
					break
				}
			}
		}
		category["fields"] = fields
		categories[i] = category
	}
	if target >= 0 {
		category := object(categories[target])
		fields := list(category["fields"])
		mode := map[string]any{
			"key": heightMeasurementModeKey, "label": "Cómo se midió la talla",
			"type": "SELECT", "required": false,
			"options": []any{
				map[string]any{"value": "RECUMBENT", "label": "Acostado (longitud)"},
				map[string]any{"value": "STANDING", "label": "De pie (estatura)"},
			},
		}
		if condition, ok := object(fields[height])["visibleWhen"]; ok {
			mode["visibleWhen"] = condition
		}
		category["fields"] = slices.Insert(fields, height+1, any(mode))
	}
	next["categories"] = categories
	return next
}
