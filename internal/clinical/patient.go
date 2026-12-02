package clinical

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/syntah/doctorchart-backend-go/db"
	"github.com/syntah/doctorchart-backend-go/internal/api"
	"github.com/syntah/doctorchart-backend-go/internal/billing"
	"github.com/syntah/doctorchart-backend-go/internal/growth"
	"github.com/syntah/doctorchart-backend-go/internal/storage"
	"github.com/syntah/doctorchart-backend-go/internal/wizard"
	"github.com/syntah/doctorchart-backend-go/internal/workspace"
)

type Service struct {
	pool        *pgxpool.Pool
	workspaces  *workspace.Store
	forms       *wizard.Validator
	rules       *billing.Rules
	zone        *time.Location
	growth      *growth.References
	preterm     *growth.PretermReferences
	calculators map[string]calculatorMetadata
	files       *storage.Store
	exports     chan struct{}
	pdfCache    *pdfCache
	pdfLimiter  *pdfLimiter
}

func New(pool *pgxpool.Pool, workspaces *workspace.Store, forms *wizard.Validator, rules *billing.Rules, files *storage.Store) (*Service, error) {
	zone, err := time.LoadLocation("America/Argentina/Buenos_Aires")
	if err != nil {
		return nil, err
	}
	preterm, err := growth.LoadPreterm()
	if err != nil {
		return nil, err
	}
	growth, err := growth.Load()
	if err != nil {
		return nil, err
	}
	calculators := map[string]calculatorMetadata{}
	if err := json.Unmarshal(calculatorJSON, &calculators); err != nil {
		return nil, err
	}
	return &Service{
		pool:        pool,
		workspaces:  workspaces,
		forms:       forms,
		rules:       rules,
		zone:        zone,
		growth:      growth,
		preterm:     preterm,
		calculators: calculators,
		files:       files,
		exports:     make(chan struct{}, 2),
		pdfCache:    newPDFCache(pdfCacheMaxEntries, pdfCacheMaxBytes, pdfCacheTTL),
		pdfLimiter:  newPDFLimiter(pdfRateWindow, pdfRateLimit),
	}, nil
}

type Measurements struct {
	Weight *float64 `json:"weightKg"`
	Height *float64 `json:"heightCm"`
	Head   *float64 `json:"headCircumferenceCm"`
}
type Patient struct {
	ID               int64           `json:"id"`
	ContextID        int64           `json:"specialtyContextId"`
	Version          int64           `json:"version"`
	FullName         string          `json:"fullName"`
	BirthDate        string          `json:"birthDate"`
	NationalID       *string         `json:"nationalId"`
	Gender           *string         `json:"gender"`
	BloodType        *string         `json:"bloodType"`
	Phone            *string         `json:"phone"`
	Email            *string         `json:"email"`
	Address          *string         `json:"address"`
	Insurance        json.RawMessage `json:"insuranceInfo"`
	Allergies        json.RawMessage `json:"allergies"`
	Chronic          json.RawMessage `json:"chronicConditions"`
	Guardian         json.RawMessage `json:"guardianInfo"`
	Personal         json.RawMessage `json:"personalHistory"`
	Family           json.RawMessage `json:"familyHistory"`
	Measurements     *Measurements   `json:"latestMeasurements"`
	Values           json.RawMessage `json:"formValues"`
	Results          json.RawMessage `json:"formulaResults"`
	Snapshot         json.RawMessage `json:"formDefinitionSnapshot"`
	Context          json.RawMessage `json:"formulaContext"`
	WorkspaceVersion int64           `json:"workspaceVersion"`
	owner            string
}

const patientColumns = "id,version,full_name,birth_date::text,national_id,gender,blood_type,phone,email,address,insurance_info,allergies,chronic_conditions,guardian_info,personal_history,family_history,form_values,formula_results,form_definition_snapshot,formula_context,workspace_version,user_id,specialty_context_id"

func scanPatient(row pgx.Row) (Patient, error) {
	var p Patient
	err := row.Scan(&p.ID, &p.Version, &p.FullName, &p.BirthDate, &p.NationalID, &p.Gender, &p.BloodType, &p.Phone, &p.Email, &p.Address, &p.Insurance, &p.Allergies, &p.Chronic, &p.Guardian, &p.Personal, &p.Family, &p.Values, &p.Results, &p.Snapshot, &p.Context, &p.WorkspaceVersion, &p.owner, &p.ContextID)
	if err == nil {
		err = normalizePatientSnapshot(&p)
	}
	if err == nil {
		err = normalizePatientHistory(&p)
	}
	if err == nil {
		err = syncPatientPerinatal(&p)
	}
	if err == nil {
		err = projectPatientIdentity(&p)
	}
	return p, err
}

func normalizePatientSnapshot(p *Patient) error {
	if len(p.Snapshot) == 0 || string(p.Snapshot) == "null" {
		return nil
	}
	form, err := wizard.Decode(p.Snapshot)
	if err != nil || form == nil {
		return err
	}
	hasAffiliate := wizard.HasPatientAffiliateField(map[string]any{"patientForm": form})
	hasPerinatal := wizard.HasPerinatalGrowthFields(form)
	if hasAffiliate && hasPerinatal {
		return nil
	}
	updated := wizard.EnsurePatientAffiliateField(form)
	updated = wizard.EnsurePerinatalGrowthFields(updated)
	encoded, err := json.Marshal(updated)
	if err != nil {
		return err
	}
	p.Snapshot = encoded
	return nil
}

// Keep current clinical fields without materializing absent values as JSON null.
func normalizePatientHistory(p *Patient) error {
	for _, field := range []struct {
		raw  *json.RawMessage
		keys []string
	}{
		{&p.Insurance, []string{"providerName", "planName", "affiliateNumber"}},
		{&p.Guardian, []string{"fatherFullName", "motherFullName", "siblingsCount", "primaryGuardian", "primaryContactPhone", "hasSiblings", "siblingOrder", "livingArrangement"}},
		{&p.Personal, []string{"chronicOrPreviousDiseases", "hospitalizationsOrSurgeries", "allergies", "habitualMedication", "birthMeasurements", "perinatalInfo", "clinicalProfile", "clinicalHistoryDates"}},
		{&p.Family, []string{"paternalDiseases", "maternalDiseases", "siblingDiseases"}},
	} {
		if len(*field.raw) == 0 || string(*field.raw) == "null" {
			continue
		}
		old, err := wizard.Decode(*field.raw)
		if err != nil {
			return err
		}
		value := map[string]any{}
		for _, key := range field.keys {
			if v := old[key]; v != nil {
				value[key] = v
			}
		}
		if field.raw == &p.Personal && value["birthMeasurements"] != nil {
			birth, ok := value["birthMeasurements"].(map[string]any)
			if !ok {
				return fmt.Errorf("invalid birth measurements record")
			}
			measurements := map[string]any{}
			for _, key := range []string{"weightKg", "heightCm", "headCircumferenceCm"} {
				if v := birth[key]; v != nil {
					measurements[key] = v
				}
			}
			value["birthMeasurements"] = measurements
		}
		if field.raw == &p.Personal && value["perinatalInfo"] != nil {
			perinatal, ok := value["perinatalInfo"].(map[string]any)
			if !ok {
				return fmt.Errorf("invalid perinatal info record")
			}
			sanitized := map[string]any{}
			for _, key := range []string{"gestationalAgeWeeks", "gestationalAgeDays"} {
				if v := perinatal[key]; v != nil {
					sanitized[key] = v
				}
			}
			value["perinatalInfo"] = sanitized
		}
		*field.raw, err = json.Marshal(value)
		if err != nil {
			return err
		}
	}
	return nil
}
func ownedPatient(ctx context.Context, tx pgx.Tx, userID string, id int64) (Patient, error) {
	p, err := scanPatient(tx.QueryRow(ctx, "SELECT "+patientColumns+" FROM patients WHERE id=$1 AND annulled_at IS NULL AND user_id=$2 AND ($3::bigint=0 AND (SELECT count(*) FROM doctor_specialty_contexts scope_c JOIN doctor_workspaces scope_w ON scope_w.id=scope_c.workspace_id WHERE scope_w.user_id=$2)=1 OR specialty_context_id=$3)", id, userID, api.SpecialtyContextID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return p, api.Failure(404, "PATIENT_NOT_FOUND", "No se encontró el paciente.")
	}
	if err != nil {
		return p, err
	}
	return p, nil
}

// All encounter writes take the patient lock before touching encounter rows.
// Count/check/write then serializes across pools and backend instances.
func lockPatient(ctx context.Context, tx pgx.Tx, userID string, id int64) error {
	var owner string
	err := tx.QueryRow(ctx, "SELECT user_id FROM patients WHERE id=$1 AND annulled_at IS NULL AND user_id=$2 AND ($3::bigint=0 AND (SELECT count(*) FROM doctor_specialty_contexts scope_c JOIN doctor_workspaces scope_w ON scope_w.id=scope_c.workspace_id WHERE scope_w.user_id=$2)=1 OR specialty_context_id=$3) FOR UPDATE", id, userID, api.SpecialtyContextID(ctx)).Scan(&owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return api.Failure(404, "PATIENT_NOT_FOUND", "No se encontró el paciente.")
	}
	if err != nil {
		return err
	}
	return nil
}
func (s *Service) transaction(ctx context.Context, readOnly bool, fn func(pgx.Tx) error) error {
	options := pgx.TxOptions{}
	if readOnly {
		options.AccessMode = pgx.ReadOnly
	}
	tx, err := s.beginClinicalTx(ctx, options)
	if err != nil {
		return err
	}
	defer func() {
		if err := rollbackClinicalTx(ctx, tx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			slog.Warn("clinical rollback failed")
		}
	}()
	if err := fn(tx); err != nil {
		return clinicalDBError(err)
	}
	return clinicalDBError(tx.Commit(ctx))
}
func clinicalDBError(err error) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" && pg.ConstraintName == "clinical_encounters_one_first_visit" {
		return api.Failure(400, "FIRST_VISIT_ALREADY_EXISTS", "El paciente ya cuenta con una primera consulta registrada.")
	}
	if errors.As(err, &pg) && pg.Code == "23505" && pg.ConstraintName == "patients_active_national_id_idx" {
		return api.Failure(409, "PATIENT_DNI_ALREADY_EXISTS", "Ya tenés un paciente con este DNI en esta especialidad.")
	}
	if errors.Is(err, pgx.ErrNoRows) || errors.As(err, &pg) && (strings.HasPrefix(pg.Code, "23") || pg.Code == "22001") {
		return api.Failure(409, "VERSION_CONFLICT", "La configuración cambió. Actualizá los datos antes de guardar.")
	}
	return err
}
func nullableText(value any) (*string, error) {
	if value == nil {
		return nil, nil
	}
	text, ok := value.(string)
	if !ok {
		return nil, fmt.Errorf("clinical projection is not text")
	}
	return &text, nil
}

func applyPatient(p *Patient, evaluation wizard.Evaluation) error {
	projections := evaluation.Projections
	fullName, err := nullableText(projections["patient.fullName"])
	if err != nil {
		return err
	}
	if fullName == nil {
		return fmt.Errorf("patient full name projection is missing")
	}
	p.FullName = *fullName
	born, err := nullableText(projections["patient.birthDate"])
	if err != nil {
		return err
	}
	if born == nil {
		return fmt.Errorf("patient birth date projection is missing")
	}
	p.BirthDate = *born
	for key, destination := range map[string]**string{"nationalId": &p.NationalID, "gender": &p.Gender, "bloodType": &p.BloodType, "phone": &p.Phone, "email": &p.Email, "address": &p.Address} {
		value, err := nullableText(projections["patient."+key])
		if err != nil {
			return err
		}
		*destination = value
	}
	guardian := map[string]any{}
	for _, key := range []string{"fatherFullName", "motherFullName", "siblingsCount", "primaryGuardian", "primaryContactPhone", "hasSiblings", "siblingOrder", "livingArrangement"} {
		if v := projections["patient.guardianInfo."+key]; v != nil {
			guardian[key] = v
		}
	}
	family := map[string]any{}
	for _, key := range []string{"paternalDiseases", "maternalDiseases", "siblingDiseases"} {
		if v := projections["patient.familyHistory."+key]; v != nil {
			family[key] = v
		}
	}
	provider, plan, affiliate := projections["patient.insurance"], projections["patient.insurance.plan"], projections["patient.insurance.affiliate"]
	if provider != nil || plan != nil || affiliate != nil {
		insurance := map[string]any{}
		for key, value := range map[string]any{"providerName": provider, "planName": plan, "affiliateNumber": affiliate} {
			if value != nil {
				insurance[key] = value
			}
		}
		p.Insurance, err = json.Marshal(insurance)
		if err != nil {
			return err
		}
	} else {
		_, hasProvider := projections["patient.insurance"]
		_, hasPlan := projections["patient.insurance.plan"]
		_, hasAffiliate := projections["patient.insurance.affiliate"]
		if hasProvider || hasPlan || hasAffiliate {
			p.Insurance = nil
		}
	}
	p.Guardian, err = json.Marshal(guardian)
	if err != nil {
		return err
	}
	p.Family, err = json.Marshal(family)
	if err != nil {
		return err
	}
	previous, err := wizard.Decode(p.Values)
	if err != nil {
		return err
	}
	personal, err := wizard.Decode(p.Personal)
	if err != nil {
		return err
	}
	if personal == nil {
		personal = map[string]any{}
	}
	applyProjectedPerinatal(personal, projections)
	dates, err := decodeHistoryDates(p.Personal)
	if err != nil {
		return err
	}
	personal["clinicalHistoryDates"] = patientHistoryDates(previous, evaluation.Values, dates, time.Now().UTC().Format(time.RFC3339Nano))
	p.Personal, err = json.Marshal(personal)
	if err != nil {
		return err
	}
	p.Values, err = json.Marshal(evaluation.Values)
	if err != nil {
		return err
	}
	p.Results, err = json.Marshal(evaluation.Results)
	return err
}
func patientContext(reference string, projections map[string]any) (map[string]any, error) {
	var age any
	if born, ok := projections["patient.birthDate"].(string); ok {
		birth, err := time.Parse("2006-01-02", born)
		if err != nil {
			return nil, err
		}
		today, err := time.Parse("2006-01-02", reference)
		if err != nil {
			return nil, err
		}
		years := today.Year() - birth.Year()
		if today.Month() < birth.Month() || today.Month() == birth.Month() && today.Day() < birth.Day() {
			years--
		}
		age = years
	}
	return map[string]any{"referenceDate": reference, "zone": "America/Argentina/Buenos_Aires", "patient.ageYears": age, "patient.gender": projections["patient.gender"], "patient.latestWeightKg": nil, "patient.latestHeightCm": nil}, nil
}

func (s *Service) detail(ctx context.Context, tx pgx.Tx, p *Patient) error {
	rows, err := tx.Query(ctx, `SELECT weight_kg,height_cm,head_circumference_cm FROM clinical_encounters WHERE annulled_at IS NULL AND patient_id=$1 AND encounter_date<$2 AND (encounter_date AT TIME ZONE $4)::date >= $3::date AND (weight_kg IS NOT NULL OR height_cm IS NOT NULL OR head_circumference_cm IS NOT NULL) ORDER BY encounter_date DESC,id DESC`, p.ID, time.Now().UTC(), p.BirthDate, s.viewZone(ctx).String())
	if err != nil {
		return err
	}
	defer rows.Close()
	var measurements Measurements
	for rows.Next() {
		var row Measurements
		if err := rows.Scan(&row.Weight, &row.Height, &row.Head); err != nil {
			return err
		}
		if measurements.Weight == nil {
			measurements.Weight = row.Weight
		}
		if measurements.Height == nil {
			measurements.Height = row.Height
		}
		if measurements.Head == nil {
			measurements.Head = row.Head
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if measurements.Weight != nil || measurements.Height != nil || measurements.Head != nil {
		p.Measurements = &measurements
	}
	return projectPatientInsurance(p)
}

func projectPatientInsurance(p *Patient) error {
	insurance, err := wizard.Decode(p.Insurance)
	if err != nil {
		return err
	}
	projected, err := storedProjections(p.Snapshot, p.Values)
	if err != nil {
		return err
	}
	if insurance == nil {
		insurance = map[string]any{}
	}
	for target, key := range map[string]string{"patient.insurance": "providerName", "patient.insurance.plan": "planName", "patient.insurance.affiliate": "affiliateNumber"} {
		if value, exists := projected[target]; exists {
			if value == nil {
				delete(insurance, key)
			} else {
				insurance[key] = value
			}
		}
	}
	p.Insurance, err = json.Marshal(insurance)
	if err != nil {
		return err
	}
	return nil
}
func (s *Service) GetPatient(ctx context.Context, userID string, id int64) (Patient, error) {
	var result Patient
	err := s.transaction(ctx, true, func(tx pgx.Tx) error {
		p, err := ownedPatient(ctx, tx, userID, id)
		if err != nil {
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
func (s *Service) CreatePatient(ctx context.Context, identity api.Identity, request map[string]any) (Patient, error) {
	var result Patient
	if err := api.Only(request, "workspaceVersion", "values"); err != nil {
		return result, err
	}
	expected, err := api.Version(map[string]any{"expectedVersion": request["workspaceVersion"]}, false)
	if err != nil {
		return result, err
	}
	values, err := api.Object(request, "values")
	if err != nil {
		return result, err
	}
	if err := s.refreshQuotaRules(ctx, identity); err != nil {
		return result, err
	}
	err = s.transaction(ctx, false, func(tx pgx.Tx) error {
		// UNIQUE(user_id) makes the workspace a stable owner quota lock. Take
		// it before Effective's FOR SHARE, avoiding a competing lock upgrade.
		var workspaceID int64
		if err := tx.QueryRow(ctx, "SELECT id FROM doctor_workspaces WHERE user_id=$1 FOR UPDATE", identity.UserID).Scan(&workspaceID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return api.Failure(409, "ONBOARDING_REQUIRED", "Completá la configuración antes de crear registros.")
			}
			return err
		}
		setup, err := s.workspaces.Effective(ctx, tx, identity.UserID, *expected)
		if err != nil {
			return err
		}
		if err := db.BindClinicalScope(ctx, tx, identity.UserID, setup.ContextID); err != nil {
			return err
		}
		admin := false
		for _, role := range identity.Roles {
			if strings.EqualFold(role, "ROLE_SUPER_ADMIN") {
				admin = true
			}
		}
		if !admin {
			plan := billing.Plan(identity.Plan)
			if plan == "NONE" {
				return api.Failure(403, "FORBIDDEN", "No se pudo completar la solicitud.")
			}
			if plan != "FREE_TRIAL" {
				if !s.rules.Available() {
					return api.Failure(503, "BILLING_UNAVAILABLE", "Los límites no están disponibles. Reintentá más tarde.")
				}
			}
			var count int64
			if err := tx.QueryRow(ctx, "SELECT public.patient_quota_count()").Scan(&count); err != nil {
				return err
			}
			max := s.rules.PatientLimit(plan)
			if max != -1 && count >= int64(max) {
				return api.Failure(403, "FORBIDDEN", "No se pudo completar la solicitud.")
			}
		}
		definition, err := wizard.Decode(setup.Definition)
		if err != nil {
			return err
		}
		form, ok := definition["patientForm"].(map[string]any)
		if !ok {
			return api.Failure(409, "INVALID_WIZARD_DEFINITION", "La configuración no es válida.")
		}
		reference := time.Now().In(s.viewZone(ctx)).Format("2006-01-02")
		context, err := patientContext(reference, map[string]any{})
		if err != nil {
			return err
		}
		context["zone"] = s.viewZone(ctx).String()
		validated, err := s.forms.Evaluate(form, values, context)
		if err != nil {
			return err
		}
		context, err = patientContext(reference, validated.Projections)
		if err != nil {
			return err
		}
		context["zone"] = s.viewZone(ctx).String()
		evaluation, err := s.forms.Evaluate(form, values, context)
		if err != nil {
			return err
		}
		p := Patient{ContextID: setup.ContextID, owner: identity.UserID, WorkspaceVersion: setup.Version, Allergies: json.RawMessage(`[]`), Chronic: json.RawMessage(`[]`)}
		form = wizard.WithClinicalHistory(form)
		p.Snapshot, err = json.Marshal(form)
		if err != nil {
			return err
		}
		p.Context, err = json.Marshal(context)
		if err != nil {
			return err
		}
		if err := applyPatient(&p, evaluation); err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `INSERT INTO patients(user_id,workspace_version,full_name,birth_date,national_id,gender,blood_type,phone,email,address,guardian_info,family_history,insurance_info,form_values,formula_results,form_definition_snapshot,formula_context,allergies,chronic_conditions,personal_history,workspace_id,specialty_context_id,version,updated_at) VALUES($1,$2,$3,$4::date,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,0,clock_timestamp()) RETURNING id,version`, p.owner, p.WorkspaceVersion, p.FullName, p.BirthDate, p.NationalID, p.Gender, p.BloodType, p.Phone, p.Email, p.Address, p.Guardian, p.Family, p.Insurance, p.Values, p.Results, p.Snapshot, p.Context, p.Allergies, p.Chronic, p.Personal, setup.ID, setup.ContextID).Scan(&p.ID, &p.Version)
		if err != nil {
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

// Refresh before acquiring PostgreSQL quota locks or pool connections.
func (s *Service) refreshQuotaRules(ctx context.Context, identity api.Identity) error {
	plan := billing.Plan(identity.Plan)
	admin := false
	for _, role := range identity.Roles {
		if strings.EqualFold(role, "ROLE_SUPER_ADMIN") {
			admin = true
		}
	}
	if admin || plan == "NONE" || plan == "FREE_TRIAL" {
		return nil
	}
	if err := s.rules.EnsureFresh(ctx); err != nil {
		return api.Failure(503, "BILLING_UNAVAILABLE", "Los límites no están disponibles. Reintentá más tarde.")
	}
	return nil
}
func (s *Service) UpdatePatient(ctx context.Context, userID string, id int64, request map[string]any) (Patient, error) {
	var result Patient
	if err := api.Only(request, "expectedVersion", "values", "reason"); err != nil {
		return result, err
	}
	reason, err := revisionReason(request["reason"], false)
	if err != nil {
		return result, err
	}
	expected, err := api.Version(request, false)
	if err != nil {
		return result, err
	}
	values, err := api.Object(request, "values")
	if err != nil {
		return result, err
	}
	err = s.transaction(ctx, false, func(tx pgx.Tx) error {
		p, err := ownedPatient(ctx, tx, userID, id)
		if err != nil {
			return err
		}
		if err := s.workspaces.Feature(ctx, tx, userID, "EDIT_PATIENT"); err != nil {
			return err
		}
		if p.Version != *expected {
			return api.Failure(409, "VERSION_CONFLICT", "El registro cambió. Actualizá los datos antes de guardar.")
		}
		context, err := wizard.Decode(p.Context)
		if err != nil {
			return err
		}
		savedZone := context["zone"]
		previousValues, err := wizard.Decode(p.Values)
		if err != nil {
			return err
		}
		wizard.RetainUnreviewedHistory(previousValues, values)
		reference, ok := context["referenceDate"].(string)
		if !ok {
			return fmt.Errorf("patient saved context has no reference date")
		}
		form, err := wizard.Decode(p.Snapshot)
		if err != nil {
			return err
		}
		validated, err := s.forms.EvaluateUpdate(form, values, context, previousValues)
		if err != nil {
			return err
		}
		context, err = patientContext(reference, validated.Projections)
		if err != nil {
			return err
		}
		context["zone"] = savedZone
		evaluation, err := s.forms.EvaluateUpdate(form, values, context, previousValues)
		if err != nil {
			return err
		}
		p.Context, err = json.Marshal(context)
		if err != nil {
			return err
		}
		if err := applyPatient(&p, evaluation); err != nil {
			return err
		}
		if err := bindRevision(ctx, tx, userID, reason); err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `UPDATE patients SET full_name=$2,birth_date=$3::date,national_id=$4,gender=$5,blood_type=$6,phone=$7,email=$8,address=$9,guardian_info=$10,family_history=$11,insurance_info=$12,form_values=$13,formula_results=$14,formula_context=$15,personal_history=$17,allergies=$18,chronic_conditions=$19,version=version+1,updated_at=greatest(clock_timestamp(),updated_at+interval '1 microsecond') WHERE id=$1 AND version=$16 AND annulled_at IS NULL RETURNING version`, id, p.FullName, p.BirthDate, p.NationalID, p.Gender, p.BloodType, p.Phone, p.Email, p.Address, p.Guardian, p.Family, p.Insurance, p.Values, p.Results, p.Context, *expected, p.Personal, p.Allergies, p.Chronic).Scan(&p.Version)
		if err != nil {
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

func (s *Service) Routes(mux *http.ServeMux) {
	s.handle(mux, "POST /api/doctorchart/patients/check-dni", s.checkPatientDNI)
	s.handle(mux, "POST /api/doctorchart/patients/{patientId}/export", s.exportChart)
	s.handle(mux, "GET /api/doctorchart/workspace/clinical-access", s.readClinicalAccess)
	s.revisionRoutes(mux)
	s.summaryRoutes(mux)
	s.perinatalRoutes(mux)
	s.handle(mux, "POST /api/doctorchart/patients", func(w http.ResponseWriter, r *http.Request) {
		request, err := api.Decode(w, r)
		if err != nil {
			api.WriteError(w, err)
			return
		}
		p, err := s.CreatePatient(r.Context(), api.User(r.Context()), request)
		if err != nil {
			api.WriteError(w, err)
			return
		}
		w.Header().Set("Location", "/api/doctorchart/patients/"+strconv.FormatInt(p.ID, 10))
		api.WriteJSON(w, 201, p)
	})
	s.handle(mux, "GET /api/doctorchart/patients/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			api.WriteError(w, api.Invalid("La solicitud contiene datos inválidos."))
			return
		}
		p, err := s.GetPatient(r.Context(), api.User(r.Context()).UserID, id)
		if err != nil {
			api.WriteError(w, err)
			return
		}
		accessReference(r.Context(), &id, &id, &p.Version)
		api.WriteJSON(w, 200, p)
	})
	s.handle(mux, "PUT /api/doctorchart/patients/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			api.WriteError(w, api.Invalid("La solicitud contiene datos inválidos."))
			return
		}
		request, err := api.Decode(w, r)
		if err != nil {
			api.WriteError(w, err)
			return
		}
		p, err := s.UpdatePatient(r.Context(), api.User(r.Context()).UserID, id, request)
		if err != nil {
			api.WriteError(w, err)
			return
		}
		api.WriteJSON(w, 200, p)
	})
}

func (s *Service) checkPatientDNI(w http.ResponseWriter, r *http.Request) {
	request, err := api.Decode(w, r)
	if err == nil {
		err = api.Only(request, "nationalId")
	}
	if err != nil {
		api.WriteError(w, err)
		return
	}
	dni, _ := request["nationalId"].(string)
	if !wizard.ValidNationalID(dni) {
		api.WriteError(w, api.Invalid("Ingresá un DNI de 6 a 8 dígitos, sin puntos."))
		return
	}
	ctx := r.Context()
	var patientID *int64
	err = s.transaction(ctx, true, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT (
			SELECT id FROM patients
			WHERE user_id=$1 AND specialty_context_id=$2 AND national_id=$3 AND annulled_at IS NULL
		)`, api.User(ctx).UserID, api.SpecialtyContextID(ctx), strings.TrimSpace(dni)).Scan(&patientID)
	})
	if err != nil {
		api.WriteError(w, err)
		return
	}
	api.WriteJSON(w, 200, struct {
		PatientID *int64 `json:"patientId"`
	}{patientID})
}
