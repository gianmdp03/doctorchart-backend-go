package wizard

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/syntah/doctorchart-backend-go/internal/api"
	"github.com/syntah/doctorchart-backend-go/internal/telephone"
)

type Evaluation struct {
	Projections map[string]any
	Results     map[string]FormulaResult
	Values      map[string]any
}
type formField struct {
	data    map[string]any
	enabled bool
}

var emailInput = regexp.MustCompile(`^[^\s@]+@[^\s@]+\.[^\s@]+$`)
var dniInput = regexp.MustCompile(`^[0-9]{6,8}$`)

func ValidNationalID(value string) bool {
	return dniInput.MatchString(strings.TrimSpace(value))
}

func telephoneField(key string) bool {
	switch key {
	case "sys_phone", "phone", "patient.phone", "primaryContactPhone", "patient.guardianInfo.primaryContactPhone":
		return true
	}
	return false
}

func personalTextError(key, value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	switch key {
	case "sys_email", "email", "patient.email":
		if !emailInput.MatchString(value) {
			return "INVALID_EMAIL"
		}
	case "sys_dni", "nationalId", "patient.nationalId":
		if !ValidNationalID(value) {
			return "INVALID_DNI"
		}
	}
	return ""
}

func valuePath(key string) string {
	return "/values/" + strings.ReplaceAll(strings.ReplaceAll(key, "~", "~0"), "/", "~1")
}
func date(value any) (time.Time, bool) {
	text, ok := value.(string)
	if !ok || len(text) != 10 {
		return time.Time{}, false
	}
	d, err := time.Parse("2006-01-02", text)
	return d, err == nil && d.Year() >= 1
}

func formFields(form map[string]any) (map[string]formField, []string) {
	fields := map[string]formField{}
	order := []string{}
	for _, category := range list(form["categories"]) {
		category := object(category)
		for _, raw := range list(category["fields"]) {
			data := object(raw)
			key := text(data["key"])
			fields[key] = formField{data, flag(category["enabled"])}
			order = append(order, key)
		}
	}
	return fields, order
}

func fieldVisibility(fields map[string]formField, values map[string]any) func(string) bool {
	memo := map[string]bool{}
	visiting := map[string]bool{}
	var visible func(string) bool
	visible = func(key string) bool {
		if cached, ok := memo[key]; ok {
			return cached
		}
		field, ok := fields[key]
		if !ok || !field.enabled || visiting[key] {
			return false
		}
		visiting[key] = true
		shown := true
		if condition, ok := field.data["visibleWhen"].(map[string]any); ok {
			controller := text(condition["fieldKey"])
			value, boolean := values[controller].(bool)
			shown = boolean && value == condition["equals"] && fields[controller].data["type"] == "BOOLEAN" && visible(controller)
		}
		delete(visiting, key)
		memo[key] = shown
		return shown
	}
	return visible
}

// VisibleValues projects stored answers using the record's own form snapshot.
func VisibleValues(form, values map[string]any) map[string]any {
	fields, _ := formFields(form)
	visible := fieldVisibility(fields, values)
	result := make(map[string]any)
	for key, value := range values {
		if visible(key) && fields[key].data["type"] != "FORMULA" {
			result[key] = value
		}
	}
	return result
}

func (v *Validator) Evaluate(form, values, context map[string]any) (Evaluation, error) {
	return v.evaluate(form, values, context, nil)
}

// EvaluateUpdate preserves previously stored answers that the editor cannot see.
func (v *Validator) EvaluateUpdate(form, values, context, previous map[string]any) (Evaluation, error) {
	return v.evaluate(form, values, context, previous)
}

func (v *Validator) evaluate(form, values, context, previous map[string]any) (Evaluation, error) {
	form = WithClinicalHistory(form)
	result := Evaluation{Projections: map[string]any{}, Results: map[string]FormulaResult{}, Values: map[string]any{}}
	wrapped := map[string]any{"schemaVersion": json.Number("1"), "patientForm": form, "encounterForm": map[string]any{"categories": []any{}}, "modulesConfig": map[string]any{"MEDICATION_CATALOG": false, "AI_ASSISTANT": false, "GROWTH_CHARTS": false}}
	// Saved encounter forms do not contain the system profile. Validate them against a minimal core.
	profile := false
	for _, category := range list(form["categories"]) {
		if object(category)["key"] == "sys_patient_profile" {
			profile = true
		}
	}
	if !profile {
		wrapped["encounterForm"] = form
		wrapped["patientForm"] = minimalPatientForm()
	}
	// Historical snapshots can contain semantic aliases rejected for new definitions.
	if err := v.ValidateStored(wrapped); err != nil {
		return result, err
	}
	fields, order := formFields(form)
	for key, value := range previous {
		if _, known := fields[key]; !known {
			result.Values[key] = value
		}
	}
	visible := fieldVisibility(fields, values)
	violations := clinicalHistoryErrors(values, visible)
	// The clinical history validator already requires each applicable detail.
	// A configured required flag must not require text after a negative answer.
	statusControlled := make(map[string]bool, len(ClinicalHistoryGroups()))
	for _, group := range ClinicalHistoryGroups() {
		statusControlled[group.Details] = visible(group.Status)
	}
	issue := func(key, code string) {
		violations = append(violations, api.FieldError{Path: valuePath(key), Code: code})
	}
	if values == nil {
		return result, &api.Error{Status: 400, Code: "INVALID_FORM_VALUES", Message: "Las respuestas del formulario no son válidas.", Errors: []api.FieldError{{Path: "/values", Code: "INVALID_TYPE"}}}
	}
	for _, key := range slices.Sorted(maps.Keys(values)) {
		field, ok := fields[key]
		if !ok {
			issue(key, "UNKNOWN_FIELD")
		} else if field.data["type"] == "FORMULA" {
			issue(key, "FORMULA_INPUT_FORBIDDEN")
		}
	}
	reference, _ := date(context["referenceDate"])
	for _, key := range order {
		field := fields[key].data
		kind := text(field["type"])
		if kind == "FORMULA" {
			continue
		}
		if !visible(key) {
			if saved, exists := previous[key]; exists {
				result.Values[key] = saved
			}
			continue
		}
		value := values[key]
		required := flag(field["required"]) && !statusControlled[key]
		result.Values[key] = value
		if value == nil {
			if required {
				issue(key, "REQUIRED")
			}
			continue
		}
		valid := false
		switch kind {
		case "TEXT", "TEXTAREA":
			_, valid = value.(string)
		case "BOOLEAN":
			_, valid = value.(bool)
		case "NUMBER":
			_, valid = number(value)
		case "DATE":
			_, valid = date(value)
		case "SELECT":
			if selected, ok := value.(string); ok {
				for _, option := range list(field["options"]) {
					if object(option)["value"] == selected {
						valid = true
					}
				}
			}
		}
		if !valid {
			issue(key, "INVALID_TYPE")
			continue
		}
		if required {
			if value, ok := value.(string); ok && strings.TrimSpace(value) == "" {
				issue(key, "REQUIRED")
			}
		}
		if value, ok := value.(string); ok && (kind == "TEXT" || kind == "TEXTAREA") {
			if key == "sys_disease" {
				trimmed := api.JavaTrim(value)
				if trimmed == "" {
					result.Values[key] = nil
				} else if api.JavaLength(trimmed) > 240 {
					issue(key, "OUT_OF_RANGE")
				} else {
					result.Values[key] = trimmed
				}
			} else if telephoneField(key) {
				// Full-form edits echo stored fields. Validate only new phone values.
				if saved, exists := previous[key].(string); exists && saved == value {
					continue
				}
				normalized, valid := telephone.Normalize(value)
				if !valid {
					issue(key, "INVALID_PHONE")
				} else {
					result.Values[key] = normalized
				}
			} else if code := personalTextError(key, value); code != "" {
				issue(key, code)
			}
		}
		if n, ok := number(value); ok {
			min, minOK := number(field["minimum"])
			max, maxOK := number(field["maximum"])
			if minOK && n < min || maxOK && n > max {
				issue(key, "OUT_OF_RANGE")
			}
			if encounterMeasurementField(key) && n <= 0 {
				issue(key, "POSITIVE_REQUIRED")
			}
			unchangedPrevious := false
			if prevN, prevOK := number(previous[key]); prevOK && prevN == n {
				unchangedPrevious = true
			}
			if !unchangedPrevious {
				if perinatalWeeksField(key) {
					if n != math.RoundToEven(n) {
						issue(key, "INVALID_INTEGER")
					} else if n < 22 || n > 44 {
						issue(key, "OUT_OF_RANGE")
					}
				} else if perinatalDaysField(key) {
					if n != math.RoundToEven(n) {
						issue(key, "INVALID_INTEGER")
					} else if n < 0 || n > 6 {
						issue(key, "OUT_OF_RANGE")
					} else if n > 0 {
						weeksKey := findProjectedFieldKey(fields, visible, "patient.perinatalInfo.gestationalAgeWeeks")
						if weeksKey != "" && values[weeksKey] == nil {
							issue(weeksKey, "REQUIRED")
						} else if w, wOK := number(values[weeksKey]); wOK && w == 44 {
							issue(key, "OUT_OF_RANGE")
						}
					}
				} else if birthMax := birthMeasurementMax(key); birthMax > 0 {
					if n <= 0 {
						issue(key, "POSITIVE_REQUIRED")
					} else if n > birthMax {
						issue(key, "OUT_OF_RANGE")
					}
				}
			}
			minimum := -1.0
			if slices.Contains([]string{"siblingsCount", "count", "patient.guardianInfo.siblingsCount"}, key) {
				minimum = 0
			}
			if slices.Contains([]string{"siblingOrder", "order", "patient.guardianInfo.siblingOrder"}, key) {
				minimum = 1
			}
			if minimum >= 0 && (n < minimum || n > math.MaxInt32 || n != math.RoundToEven(n)) {
				issue(key, "INVALID_INTEGER")
			}
		}
		if slices.Contains([]string{"sys_dob", "birthDate", "birth", "born", "patient.birthDate"}, key) {
			if reference.IsZero() {
				return result, fmt.Errorf("saved referenceDate is required")
			}
			born, ok := date(value)
			if !ok {
				return result, fmt.Errorf("birth date projection is not a date")
			}
			if born.After(reference) {
				issue(key, "FUTURE_BIRTH_DATE")
			}
		}
	}
	if len(violations) > 0 {
		return result, &api.Error{Status: 400, Code: "INVALID_FORM_VALUES", Message: "Las respuestas del formulario no son válidas.", Errors: violations}
	}
	for _, key := range order {
		field := fields[key].data
		shown := visible(key)
		if field["type"] == "FORMULA" {
			if !shown {
				result.Results[key] = unavailable("NOT_APPLICABLE")
				continue
			}
			formula := object(field["formula"])
			inputs := map[string]any{}
			hidden := false
			for name, raw := range object(formula["inputs"]) {
				operand := object(raw)
				if source, ok := operand["fieldKey"].(string); ok {
					if visible(source) {
						inputs[name] = result.Values[source]
					} else {
						hidden = true
					}
				} else if source, ok := operand["context"].(string); ok {
					inputs[name] = context[source]
				} else {
					inputs[name] = operand["constant"]
				}
			}
			if hidden {
				result.Results[key] = unavailable("NOT_APPLICABLE")
			} else {
				result.Results[key] = Calculate(text(formula["kind"]), text(formula["operation"]), inputs)
			}
		}
	}
	result.Projections = ClinicalProjections(form, result.Values)
	return result, nil
}

var encounterMeasurementTargets = map[string]string{
	"weightkg": "encounter.weightKg", "weight": "encounter.weightKg", "peso": "encounter.weightKg", "pesokg": "encounter.weightKg", "peso_kg": "encounter.weightKg", "peso_actual": "encounter.weightKg", "peso_corporal": "encounter.weightKg",
	"heightcm": "encounter.heightCm", "height": "encounter.heightCm", "talla": "encounter.heightCm", "tallacm": "encounter.heightCm", "talla_cm": "encounter.heightCm", "longitud": "encounter.heightCm", "longitudcm": "encounter.heightCm", "longitud_cm": "encounter.heightCm", "longitud_talla": "encounter.heightCm", "longitud_talla_cm": "encounter.heightCm", "talla_longitud": "encounter.heightCm", "talla_longitud_cm": "encounter.heightCm", "estatura": "encounter.heightCm", "estaturacm": "encounter.heightCm", "estatura_cm": "encounter.heightCm", "altura": "encounter.heightCm", "alturacm": "encounter.heightCm", "altura_cm": "encounter.heightCm",
	"headcircumferencecm": "encounter.headCircumferenceCm", "headcircumference": "encounter.headCircumferenceCm", "perimetro_cefalico": "encounter.headCircumferenceCm", "perimetro_cefalico_cm": "encounter.headCircumferenceCm", "perimetrocefalico": "encounter.headCircumferenceCm", "perimetrocefalicocm": "encounter.headCircumferenceCm", "perimetro_craneal": "encounter.headCircumferenceCm", "pc": "encounter.headCircumferenceCm", "pc_cm": "encounter.headCircumferenceCm",
}

func normalizeMeasurementKey(key string) string {
	trimmed := strings.ToLower(strings.TrimSpace(key))
	for strings.Contains(trimmed, "__") {
		trimmed = strings.ReplaceAll(trimmed, "__", "_")
	}
	return strings.Trim(trimmed, "_")
}

func encounterMeasurementTarget(key string) string {
	switch key {
	case "encounter.weightKg", "weightKg":
		return "encounter.weightKg"
	case "encounter.heightCm", "heightCm":
		return "encounter.heightCm"
	case "encounter.headCircumferenceCm", "headCircumferenceCm":
		return "encounter.headCircumferenceCm"
	}
	return encounterMeasurementTargets[normalizeMeasurementKey(key)]
}

func projectValue(key string, value any, projections map[string]any) {
	if strings.HasPrefix(key, "patient.") || strings.HasPrefix(key, "encounter.") {
		if strings.HasPrefix(key, "patient.familyHistory.") {
			value = historyLines(value)
		}
		projections[key] = value
		return
	}
	target := ""
	switch key {
	case "sys_firstName", "firstName":
		target = "patient.firstName"
	case "sys_lastName", "lastName":
		target = "patient.lastName"
	case "sys_dni", "nationalId":
		target = "patient.nationalId"
	case "sys_dob", "birthDate", "born":
		target = "patient.birthDate"
	case "sys_sex", "gender", "sex":
		target = "patient.gender"
	case "sys_phone", "phone":
		target = "patient.phone"
	case "sys_email", "email":
		target = "patient.email"
	case "sys_insurance", "insurance", "obraSocial", "obra_social", "cobertura":
		target = "patient.insurance"
	case "sys_insurance_plan", "insurancePlan", "planName", "plan":
		target = "patient.insurance.plan"
	case "sys_insurance_affiliate", "sys_affiliate", "affiliateNumber", "insuranceMemberNumber", "nroAfiliado", "numeroAfiliado", "afiliado":
		target = "patient.insurance.affiliate"
	case "insuranceInfo":
		data := object(value)
		for field, target := range map[string]string{"providerName": "patient.insurance", "planName": "patient.insurance.plan", "affiliateNumber": "patient.insurance.affiliate"} {
			if data[field] != nil {
				projections[target] = data[field]
			}
		}
		return
	case "identity", "fullName":
		target = "patient.fullName"
	case "address", "bloodType":
		target = "patient." + key
	case "primaryGuardian", "motherFullName", "fatherFullName", "primaryContactPhone", "hasSiblings", "livingArrangement":
		target = "patient.guardianInfo." + key
	case "siblingsCount", "count":
		target = "patient.guardianInfo.siblingsCount"
	case "siblingOrder", "order":
		target = "patient.guardianInfo.siblingOrder"
	case "paternalDiseases", "father":
		target = "patient.familyHistory.paternalDiseases"
		value = historyLines(value)
	case "maternalDiseases", "siblingDiseases":
		target = "patient.familyHistory." + key
		value = historyLines(value)
	case "chiefComplaint", "complaint":
		target = "encounter.chiefComplaint"
	case "sys_disease", "disease":
		target = "encounter.disease"
	case "presentIllness", "historyOfPresentIllness":
		target = "encounter.historyOfPresentIllness"
	case "physicalExam", "physicalExamination":
		target = "encounter.physicalExamination"
	case "diagnosis", "primaryDiagnosisDescription":
		target = "encounter.primaryDiagnosisDescription"
	case "treatment", "treatmentPlan":
		target = "encounter.treatmentPlan"
	case "followUp":
		target = "encounter.followUpInstructions"
	case "followUpInstructions", "followUpDate":
		target = "encounter." + key
	case "gestationalAgeWeeks":
		target = "patient.perinatalInfo.gestationalAgeWeeks"
	case "gestationalAgeDays":
		target = "patient.perinatalInfo.gestationalAgeDays"
	case "birthWeightGrams":
		target = "patient.birthMeasurements.weightKg"
		if n, ok := number(value); ok {
			value = math.Round(n*100) / 100000.0
		}
	case "birthWeightKg":
		target = "patient.birthMeasurements.weightKg"
	case "birthLengthCm", "birthHeightCm":
		target = "patient.birthMeasurements.heightCm"
	case "birthHeadCircumferenceCm":
		target = "patient.birthMeasurements.headCircumferenceCm"
	default:
		target = encounterMeasurementTarget(key)
	}
	if target != "" {
		projections[target] = value
	}
}

func encounterMeasurementField(key string) bool {
	if encounterMeasurementTarget(key) != "" {
		return true
	}
	return key == "measure"
}

func perinatalWeeksField(key string) bool {
	return key == "gestationalAgeWeeks" || key == "patient.perinatalInfo.gestationalAgeWeeks"
}

func perinatalDaysField(key string) bool {
	return key == "gestationalAgeDays" || key == "patient.perinatalInfo.gestationalAgeDays"
}

func birthMeasurementMax(key string) float64 {
	switch key {
	case "birthWeightGrams":
		return 20000
	case "birthWeightKg", "patient.birthMeasurements.weightKg":
		return 20
	case "birthLengthCm", "birthHeightCm", "patient.birthMeasurements.heightCm":
		return 100
	case "birthHeadCircumferenceCm", "patient.birthMeasurements.headCircumferenceCm":
		return 70
	}
	return 0
}

func findProjectedFieldKey(fields map[string]formField, visible func(string) bool, target string) string {
	for key := range fields {
		if visible(key) && slices.Contains(projectionTargets(key), target) {
			return key
		}
	}
	return ""
}
func historyLines(value any) any {
	if text, ok := value.(string); ok {
		result := []string{}
		for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
			line = strings.TrimSpace(line)
			if line != "" {
				result = append(result, line)
			}
		}
		return result
	}
	return value
}
func minimalPatientForm() map[string]any {
	fields := []any{}
	for _, key := range append(append([]string{}, mandatory...), AffiliateFieldKey) {
		kind := "TEXT"
		if key == "sys_dob" {
			kind = "DATE"
		}
		if key == "sys_sex" {
			kind = "SELECT"
		}
		field := map[string]any{"key": key, "label": key, "type": kind, "required": slices.Contains(mandatory[:5], key), "system": true}
		if kind == "SELECT" {
			options := []any{}
			for _, value := range []string{"MALE", "FEMALE", "OTHER", "UNKNOWN"} {
				options = append(options, map[string]any{"value": value, "label": value})
			}
			field["options"] = options
		}
		fields = append(fields, field)
	}
	return map[string]any{"categories": []any{map[string]any{"key": "sys_patient_profile", "title": "Datos Personales", "enabled": true, "system": true, "fields": fields}}}
}
