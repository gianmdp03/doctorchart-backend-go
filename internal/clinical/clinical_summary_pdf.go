package clinical

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/syntah/doctorchart-backend-go/internal/api"
	"github.com/syntah/doctorchart-backend-go/internal/workspace"
)

type clinicalSummaryPDFData struct {
	Patient        Patient
	Summary        ClinicalSummaryDocument
	IsPediatrics   bool
	PerinatalItems []pdfField
	AuthorName     string
	AuthorLicense  string
	Logo           *workspace.LogoAsset
	Signature      *workspace.SignatureAsset
	GeneratedAt    time.Time
	Zone           *time.Location
}

func (s *Service) ClinicalSummaryPDF(ctx context.Context, identity api.Identity, patientID, summaryID int64, sigMode string, sigID *int64) ([]byte, string, int64, error) {
	now := time.Now()
	if s.pdfLimiter != nil && !s.pdfLimiter.allow(identity.UserID, now) {
		return nil, "", 0, api.Failure(429, "PDF_RATE_LIMITED", "Se generaron demasiados PDFs en pocos segundos. Esperá unos instantes y reintentá.")
	}
	data := clinicalSummaryPDFData{
		GeneratedAt:   now,
		Zone:          s.viewZone(ctx),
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

		summary, err := ownedClinicalSummary(ctx, tx, identity.UserID, patientID, summaryID)
		if err != nil {
			return err
		}
		pediatrics, err := isPediatricsContext(ctx, tx, patient.ContextID)
		if err != nil {
			return err
		}
		data.IsPediatrics = pediatrics
		if !pediatrics {
			summary.IncludePerinatal = false
		} else if summary.IncludePerinatal {
			data.PerinatalItems = collectPerinatalFields(patient)
		}
		data.Summary = summary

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
		}
		return nil
	})
	if err != nil {
		return nil, "", 0, err
	}

	pdfBytes, err := renderClinicalSummaryPDF(data)
	if err != nil {
		return nil, "", 0, err
	}
	filename := fmt.Sprintf("resumen-hc-%d-%s.pdf", summaryID, patientPDFSlug(data.Patient.FullName, patientID))
	return pdfBytes, filename, data.Summary.Version, nil
}

func renderClinicalSummaryPDF(data clinicalSummaryPDFData) ([]byte, error) {
	docTitle := strings.TrimSpace(data.Summary.DocumentTitle)
	if docTitle == "" {
		docTitle = defaultSummaryDocTitle
	}
	doc, err := newClinicalPDFDoc(docTitle, data.Patient.FullName, data.GeneratedAt, data.Zone)
	if err != nil {
		return nil, err
	}

	localNow := data.GeneratedAt.In(data.Zone)
	dateLabel := "Fecha de emisión"
	dateValue := localNow.Format("02/01/2006")
	if loc := strings.TrimSpace(data.Summary.Location); loc != "" {
		dateLabel = "Lugar y fecha"
		dateValue = loc + ", " + dateValue
	}

	doc.renderEditorialHeader(
		docTitle,
		dateLabel,
		dateValue,
		data.AuthorName,
		data.AuthorLicense,
		data.Logo,
	)

	doc.renderPatientCard(data.Patient, localNow, "Edad")

	if data.IsPediatrics && data.Summary.IncludePerinatal && len(data.PerinatalItems) > 0 {
		doc.sectionHeading("Antecedentes perinatológicos")
		doc.notes(data.PerinatalItems...)
	}

	if diag := strings.TrimSpace(data.Summary.DiagnosisText); diag != "" {
		doc.sectionHeading("Diagnóstico")
		doc.renderFormattedNarrative(diag)
		doc.pdf.Ln(4)
	}
	if illness := strings.TrimSpace(data.Summary.PresentIllnessText); illness != "" {
		doc.sectionHeading("Antecedentes y enfermedad actual")
		doc.renderFormattedNarrative(illness)
		doc.pdf.Ln(4)
	}
	if treatment := strings.TrimSpace(data.Summary.TreatmentText); treatment != "" {
		doc.sectionHeading("Tratamiento")
		doc.renderFormattedNarrative(treatment)
		doc.pdf.Ln(4)
	}

	doc.renderSignatureBlock(data.Signature, data.AuthorName, data.AuthorLicense)
	return doc.bytes("No se pudo generar el PDF del resumen de historia clínica: ")
}
