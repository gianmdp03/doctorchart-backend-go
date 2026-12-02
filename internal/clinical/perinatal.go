package clinical

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/syntah/doctorchart-backend-go/internal/api"
	"github.com/syntah/doctorchart-backend-go/internal/wizard"
)

// PerinatalInfo stores gestational age at birth in patients.personal_history
// outside the customizable wizard so doctors cannot accidentally delete it.
type PerinatalInfo struct {
	GestationalAgeWeeks int `json:"gestationalAgeWeeks"`
	GestationalAgeDays  int `json:"gestationalAgeDays"`
}

func (p PerinatalInfo) TotalDays() int {
	return p.GestationalAgeWeeks*7 + p.GestationalAgeDays
}

func (p PerinatalInfo) IsPreterm() bool {
	return p.TotalDays() < 37*7
}

func readPerinatalInfo(raw json.RawMessage) (*PerinatalInfo, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var personal struct {
		Perinatal *PerinatalInfo `json:"perinatalInfo"`
	}
	if err := json.Unmarshal(raw, &personal); err != nil {
		return nil, err
	}
	if personal.Perinatal == nil || personal.Perinatal.GestationalAgeWeeks < 22 || personal.Perinatal.GestationalAgeWeeks > 44 || personal.Perinatal.GestationalAgeDays < 0 || personal.Perinatal.GestationalAgeDays > 6 {
		return nil, nil
	}
	if personal.Perinatal.TotalDays() > 44*7 {
		return nil, nil
	}
	return personal.Perinatal, nil
}

func optionalPositiveFloat(request map[string]any, key string, maxVal float64, label string) (*float64, bool, error) {
	raw, present := request[key]
	if !present {
		return nil, false, nil
	}
	if raw == nil {
		return nil, true, nil
	}
	num, ok := raw.(json.Number)
	if !ok {
		return nil, true, api.Invalid(label + " debe ser un número válido o null.")
	}
	val, err := num.Float64()
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val <= 0 || val > maxVal {
		return nil, true, api.Invalid(label + " debe ser mayor a cero y estar dentro de un rango clínico válido.")
	}
	return &val, true, nil
}

func applyPerinatalRequest(personal map[string]any, request map[string]any) error {
	if err := api.Only(request, "expectedVersion", "gestationalAgeWeeks", "gestationalAgeDays", "weightKg", "heightCm", "headCircumferenceCm", "reason"); err != nil {
		return err
	}
	if weeksRaw, hasWeeks := request["gestationalAgeWeeks"]; hasWeeks {
		if weeksRaw == nil {
			if daysRaw, hasDays := request["gestationalAgeDays"]; hasDays && daysRaw != nil {
				days, err := api.Integer(daysRaw, "gestationalAgeDays", 0)
				if err != nil || days != 0 {
					return api.Invalid("Indicá las semanas de edad gestacional antes de cargar los días.")
				}
			}
			delete(personal, "perinatalInfo")
		} else {
			weeks, err := api.Integer(weeksRaw, "gestationalAgeWeeks", 22)
			if err != nil || weeks > 44 {
				return api.Invalid("La edad gestacional al nacer debe estar entre 22 y 44 semanas.")
			}
			var days int64
			if daysRaw, hasDays := request["gestationalAgeDays"]; hasDays && daysRaw != nil {
				days, err = api.Integer(daysRaw, "gestationalAgeDays", 0)
				if err != nil || days > 6 {
					return api.Invalid("Los días de edad gestacional deben estar entre 0 y 6.")
				}
			}
			if weeks*7+days > 44*7 {
				return api.Invalid("La edad gestacional al nacer no puede superar las 44 semanas.")
			}
			personal["perinatalInfo"] = map[string]any{
				"gestationalAgeWeeks": weeks,
				"gestationalAgeDays":  days,
			}
		}
	}

	birth := map[string]any{}
	if existing, ok := personal["birthMeasurements"].(map[string]any); ok {
		for k, v := range existing {
			birth[k] = v
		}
	}
	birthChanged := false
	for _, spec := range []struct {
		key, label string
		maxVal     float64
	}{
		{"weightKg", "El peso al nacer", 20},
		{"heightCm", "La longitud al nacer", 100},
		{"headCircumferenceCm", "El perímetro cefálico al nacer", 70},
	} {
		val, present, err := optionalPositiveFloat(request, spec.key, spec.maxVal, spec.label)
		if err != nil {
			return err
		}
		if !present {
			continue
		}
		birthChanged = true
		if val == nil {
			delete(birth, spec.key)
		} else {
			birth[spec.key] = *val
		}
	}
	if birthChanged {
		if len(birth) == 0 {
			delete(personal, "birthMeasurements")
		} else {
			personal["birthMeasurements"] = birth
		}
	}
	return nil
}

// SavePerinatalProfile updates gestational age and birth measurements in personal_history.
func (s *Service) SavePerinatalProfile(ctx context.Context, user string, id int64, request map[string]any) (Patient, error) {
	var result Patient
	expected, err := api.Version(request, false)
	if err != nil {
		return result, err
	}
	reason, err := revisionReason(request["reason"], false)
	if err != nil {
		return result, err
	}
	err = s.transaction(ctx, false, func(tx pgx.Tx) error {
		if err := lockPatient(ctx, tx, user, id); err != nil {
			return err
		}
		p, err := ownedPatient(ctx, tx, user, id)
		if err != nil {
			return err
		}
		if err := s.workspaces.Feature(ctx, tx, user, "GROWTH"); err != nil {
			return err
		}
		if err := s.workspaces.Feature(ctx, tx, user, "EDIT_PATIENT"); err != nil {
			return err
		}
		if p.Version != *expected {
			return api.Failure(409, "VERSION_CONFLICT", "La ficha cambió. Actualizá antes de guardar.")
		}
		personal, err := wizard.Decode(p.Personal)
		if err != nil {
			return err
		}
		if personal == nil {
			personal = map[string]any{}
		}
		if err := applyPerinatalRequest(personal, request); err != nil {
			return err
		}
		if err := bindRevision(ctx, tx, user, reason); err != nil {
			return err
		}
		p.Personal, err = json.Marshal(personal)
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `UPDATE patients SET personal_history=$2,version=version+1,updated_at=greatest(clock_timestamp(),updated_at+interval '1 microsecond') WHERE id=$1 AND version=$3 RETURNING version`, id, p.Personal, *expected).Scan(&p.Version); err != nil {
			return err
		}
		if err := s.detail(ctx, tx, &p); err != nil {
			return err
		}
		result = p
		return nil
	})
	return result, err
}

func (s *Service) perinatalRoutes(mux *http.ServeMux) {
	s.handle(mux, "PUT /api/doctorchart/patients/{id}/perinatal-profile", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || id <= 0 {
			api.WriteError(w, api.Invalid("El paciente no es válido."))
			return
		}
		body, err := api.Decode(w, r)
		if err != nil {
			api.WriteError(w, err)
			return
		}
		result, err := s.SavePerinatalProfile(r.Context(), api.User(r.Context()).UserID, id, body)
		if err != nil {
			api.WriteError(w, err)
			return
		}
		api.WriteJSON(w, 200, result)
	})
}
