package clinical

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-pdf/fpdf"
	"github.com/jackc/pgx/v5"
	"github.com/syntah/doctorchart-backend-go/internal/api"
	"github.com/syntah/doctorchart-backend-go/internal/growth"
	"github.com/syntah/doctorchart-backend-go/internal/workspace"
)

type clinicalHistoryPDFData struct {
	Patient       Patient
	Encounter     Encounter
	Charts        []growth.PatientChart
	AuthorName    string
	AuthorLicense string
	Logo          *workspace.LogoAsset
	Signature     *workspace.SignatureAsset
	GeneratedAt   time.Time
	Zone          *time.Location
}

func consultationTypeLabel(code string) string {
	switch code {
	case "FIRST_VISIT":
		return "Primera consulta"
	case "FOLLOW_UP":
		return "Control"
	case "ROUTINE_CHECKUP":
		return "Chequeo de rutina"
	case "EMERGENCY":
		return "Urgencia"
	case "INTERCONSULTATION":
		return "Interconsulta"
	default:
		return code
	}
}

func formatLocalDate(iso string) string {
	if len(iso) >= 10 {
		if t, err := time.Parse("2006-01-02", iso[:10]); err == nil {
			return t.Format("02/01/2006")
		}
	}
	return iso
}

func formatCustomValue(raw any, field map[string]any) string {
	if raw == nil {
		return ""
	}
	kind, _ := field["type"].(string)
	switch v := raw.(type) {
	case bool:
		if v {
			return "Sí"
		}
		return "No"
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return ""
		}
		if kind == "DATE" {
			return formatLocalDate(trimmed)
		}
		if kind == "SELECT" {
			if opts, ok := field["options"].([]any); ok {
				for _, rawOpt := range opts {
					if opt, ok := rawOpt.(map[string]any); ok && opt["value"] == trimmed {
						if lbl, ok := opt["label"].(string); ok && strings.TrimSpace(lbl) != "" {
							return strings.TrimSpace(lbl)
						}
					}
				}
			}
		}
		return trimmed
	case json.Number:
		unit, _ := field["unit"].(string)
		if strings.TrimSpace(unit) != "" {
			return v.String() + " " + strings.TrimSpace(unit)
		}
		return v.String()
	case float64:
		unit, _ := field["unit"].(string)
		s := fmt.Sprintf("%g", v)
		if strings.TrimSpace(unit) != "" {
			return s + " " + strings.TrimSpace(unit)
		}
		return s
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return ""
		}
		return string(b)
	}
}

func (s *Service) ClinicalHistoryPDF(ctx context.Context, identity api.Identity, patientID int64, encounterID int64, sigMode string, sigID *int64, growthRef string) ([]byte, string, error) {
	now := time.Now()
	if s.pdfLimiter != nil && !s.pdfLimiter.allow(identity.UserID, now) {
		return nil, "", api.Failure(429, "PDF_RATE_LIMITED", "Se generaron demasiados PDFs en pocos segundos. Esperá unos instantes y reintentá.")
	}
	growthRef = strings.ToUpper(strings.TrimSpace(growthRef))
	switch growthRef {
	case "", "AUTO":
		growthRef = "AUTO"
	case "OMS", "DOWN", "BOTH", "PRETERM":
	default:
		return nil, "", api.Invalid("La referencia de curvas de crecimiento no es válida.")
	}

	data := clinicalHistoryPDFData{
		GeneratedAt: now, Zone: s.viewZone(ctx),
		AuthorName:    strings.TrimSpace(identity.ClinicalName),
		AuthorLicense: strings.TrimSpace(identity.ClinicalLicense),
	}
	err := s.transaction(ctx, true, func(tx pgx.Tx) error {
		patient, err := ownedPatient(ctx, tx, identity.UserID, patientID)
		if err != nil {
			return err
		}
		if err := projectPatientInsurance(&patient); err != nil {
			return err
		}
		data.Patient = patient

		enc, err := scanEncounter(tx.QueryRow(ctx, "SELECT "+encounterColumns+encounterFrom+"WHERE e.id=$1 AND e.patient_id=$2", encounterID, patientID))
		if errors.Is(err, pgx.ErrNoRows) {
			return api.Failure(404, "ENCOUNTER_NOT_FOUND", "No se encontró la consulta.")
		}
		if err != nil {
			return err
		}
		data.Encounter = enc

		if s.workspaces != nil {
			sig, err := s.workspaces.ResolveSignature(ctx, tx, identity.UserID, sigMode, sigID)
			if err != nil {
				return err
			}
			data.Signature = sig
			license, logo, err := s.workspaces.ResolvePrintConfig(ctx, tx, identity.UserID, identity.ClinicalLicense)
			if err != nil {
				return err
			}
			data.AuthorLicense = license
			data.Logo = logo

			if err := s.workspaces.Feature(ctx, tx, identity.UserID, "GROWTH"); err != nil {
				var failure *api.Error
				if errors.As(err, &failure) && failure.Code == "FEATURE_UNAVAILABLE" {
					return nil
				}
				return err
			}
		}
		data.Charts, err = encounterGrowthChartsWithPreterm(s.growth, s.preterm, patient, enc, data.Zone, growthRef)
		return err
	})
	if err != nil {
		return nil, "", err
	}

	pdfBytes, err := renderClinicalHistoryPDF(data)
	if err != nil {
		return nil, "", err
	}
	return pdfBytes, fmt.Sprintf("consulta-%d-%s.pdf", encounterID, patientPDFSlug(data.Patient.FullName, patientID)), nil
}

func renderClinicalHistoryPDF(data clinicalHistoryPDFData) ([]byte, error) {
	const docTitle = "Registro de Consulta Clínica"
	doc, err := newClinicalPDFDoc(docTitle, data.Patient.FullName, data.GeneratedAt, data.Zone)
	if err != nil {
		return nil, err
	}
	doc.renderEditorialHeader(
		docTitle,
		"Fecha de emisión",
		data.GeneratedAt.In(data.Zone).Format("02/01/2006 15:04"),
		data.AuthorName,
		data.AuthorLicense,
		data.Logo,
	)
	doc.renderPatientCard(data.Patient, data.Encounter.instant.In(data.Zone), "Edad en la consulta")
	doc.renderEncounterBlock(data.Encounter, data.Zone, true)

	if len(data.Charts) > 0 {
		doc.room(growthChartHeight + 30)
		doc.sectionHeading("Curvas de crecimiento de la consulta")
		for _, chart := range data.Charts {
			doc.room(growthChartHeight)
			renderVectorGrowthChart(doc.pdf, doc.translate, chart, pdfPageLeft, pdfPageWidth)
		}
	}

	doc.renderSignatureBlock(data.Signature, data.AuthorName, data.AuthorLicense)
	return doc.bytes("No se pudo generar el PDF de la consulta: ")
}

// Draw the patient detail as vectors so it stays sharp on paper.
func drawConsultationPatientBadge(pdf *fpdf.Fpdf, x, y float64, gender string, fill, accent [3]int) {
	pdf.SetFillColor(fill[0], fill[1], fill[2])
	pdf.Circle(x, y, 19, "F")
	pdf.SetFillColor(255, 253, 250)
	pdf.SetDrawColor(accent[0], accent[1], accent[2])
	pdf.SetLineWidth(0.9)

	switch gender {
	case "MALE":
		pdf.Circle(x-8, y-7, 4.3, "FD")
		pdf.Circle(x+8, y-7, 4.3, "FD")
	case "FEMALE":
		pdf.Ellipse(x-4, y-8, 3, 6.7, 16, "FD")
		pdf.Ellipse(x+4, y-8, 3, 6.7, -16, "FD")
	default:
		pdf.Polygon([]fpdf.PointType{
			{X: x, Y: y - 10}, {X: x + 3, Y: y - 3}, {X: x + 10, Y: y},
			{X: x + 3, Y: y + 3}, {X: x, Y: y + 10}, {X: x - 3, Y: y + 3},
			{X: x - 10, Y: y}, {X: x - 3, Y: y - 3},
		}, "FD")
		return
	}
	pdf.Ellipse(x, y+2, 10, 8.3, 0, "FD")
	pdf.SetFillColor(accent[0], accent[1], accent[2])
	pdf.Circle(x-3.7, y+1, 0.8, "F")
	pdf.Circle(x+3.7, y+1, 0.8, "F")
	pdf.CurveBezierCubic(x-2.2, y+4, x-1.2, y+6, x+1.2, y+6, x+2.2, y+4, "D")
}
