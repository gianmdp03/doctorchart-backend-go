package clinical

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-pdf/fpdf"
	"github.com/syntah/doctorchart-backend-go/internal/api"
	"github.com/syntah/doctorchart-backend-go/internal/growth"
	"github.com/syntah/doctorchart-backend-go/internal/wizard"
	"github.com/syntah/doctorchart-backend-go/internal/workspace"
	"golang.org/x/image/font/sfnt"
)

const (
	pdfPageLeft   = 42.0
	pdfPageRight  = 553.0
	pdfPageWidth  = 511.0
	pdfPageBottom = 788.0
)

var (
	pdfInk    = [3]int{28, 43, 42}
	pdfMuted  = [3]int{74, 93, 91}
	pdfAccent = [3]int{22, 91, 82}
	pdfBorder = [3]int{213, 222, 217}
	pdfSoftBg = [3]int{246, 249, 248}
	pdfWhite  = [3]int{255, 255, 255}
)

type pdfField struct {
	label, value string
}

type clinicalPDFDoc struct {
	pdf       *fpdf.Fpdf
	translate func(string) string
}

var (
	clinicalFontOnce    sync.Once
	clinicalRegularTTF  []byte
	clinicalBoldTTF     []byte
	clinicalGlyphFont   *sfnt.Font
	clinicalFontLoadErr error
)

func loadClinicalFonts(pdf *fpdf.Fpdf) (*sfnt.Font, error) {
	clinicalFontOnce.Do(func() {
		clinicalRegularTTF, clinicalFontLoadErr = clinicalFonts.ReadFile("fonts/DejaVuSansCondensed.ttf")
		if clinicalFontLoadErr != nil {
			return
		}
		clinicalBoldTTF, clinicalFontLoadErr = clinicalFonts.ReadFile("fonts/DejaVuSansCondensed-Bold.ttf")
		if clinicalFontLoadErr != nil {
			return
		}
		clinicalGlyphFont, clinicalFontLoadErr = sfnt.Parse(clinicalRegularTTF)
	})
	if clinicalFontLoadErr != nil {
		return nil, clinicalFontLoadErr
	}
	pdf.AddUTF8FontFromBytes("Clinical", "", clinicalRegularTTF)
	pdf.AddUTF8FontFromBytes("Clinical", "B", clinicalBoldTTF)
	return clinicalGlyphFont, nil
}

func fitBox(w, h int, maxW, maxH float64) (float64, float64) {
	fw, fh := float64(w), float64(h)
	if fw <= 0 {
		fw = maxW
	}
	if fh <= 0 {
		fh = maxH
	}
	scale := min(maxW/fw, maxH/fh)
	return fw * scale, fh * scale
}

func drawPDFPNG(pdf *fpdf.Fpdf, prefix, sha string, png []byte, x, y, w, h float64) {
	name := prefix + sha
	if len(name) > 20 {
		name = name[:20]
	}
	opts := fpdf.ImageOptions{ImageType: "PNG", ReadDpi: false}
	pdf.RegisterImageOptionsReader(name, opts, bytes.NewReader(png))
	pdf.ImageOptions(name, x, y, w, h, false, opts, 0, "")
}

func (s *Service) checkPDFRateLimit(userID string, now time.Time) error {
	if s.pdfLimiter != nil && !s.pdfLimiter.allow(userID, now) {
		return api.Failure(429, "PDF_RATE_LIMITED", "Se generaron demasiados PDFs en pocos segundos. Esperá unos instantes y reintentá.")
	}
	return nil
}

func parseGrowthReference(raw string) (string, error) {
	ref := strings.ToUpper(strings.TrimSpace(raw))
	switch ref {
	case "", "AUTO":
		return "AUTO", nil
	case "OMS", "DOWN", "BOTH", "PRETERM":
		return ref, nil
	default:
		return "", api.Invalid("La referencia de curvas de crecimiento no es válida.")
	}
}

func readBirthMeasurements(raw json.RawMessage) (*Measurements, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var personal struct {
		Birth *Measurements `json:"birthMeasurements"`
	}
	if err := json.Unmarshal(raw, &personal); err != nil {
		return nil, err
	}
	return personal.Birth, nil
}

func (d *clinicalPDFDoc) renderGrowthChartsSection(title string, charts []growth.PatientChart) {
	if len(charts) == 0 {
		return
	}
	d.room(growthChartHeight + 30)
	d.sectionHeading(title)
	for _, chart := range charts {
		d.room(growthChartHeight)
		renderVectorGrowthChart(d.pdf, d.translate, chart, pdfPageLeft, pdfPageWidth)
	}
}

func newClinicalPDFDoc(docTitle, patientName string, generatedAt time.Time, zone *time.Location) (*clinicalPDFDoc, error) {
	pdf := fpdf.NewCustom(&fpdf.InitType{OrientationStr: "P", UnitStr: "pt", Size: fpdf.SizeType{Wd: 595, Ht: 842}})
	pdf.AliasNbPages("{nb}")
	pdf.SetMargins(pdfPageLeft, 36, pdfPageLeft)
	pdf.SetCellMargin(0)
	pdf.SetAutoPageBreak(true, 44)

	glyphFont, err := loadClinicalFonts(pdf)
	if err != nil {
		return nil, err
	}

	var glyphBuffer sfnt.Buffer
	translate := func(value string) string {
		var clean strings.Builder
		for _, r := range value {
			if r == '\n' || r == '\r' || r == '\t' {
				clean.WriteRune(r)
				continue
			}
			glyph, err := glyphFont.GlyphIndex(&glyphBuffer, r)
			if err != nil || glyph == 0 || r > 0xffff {
				clean.WriteRune(' ')
				continue
			}
			clean.WriteRune(r)
		}
		return clean.String()
	}

	doc := &clinicalPDFDoc{pdf: pdf, translate: translate}
	pdf.SetTitle(docTitle+" · "+patientName+" | DoctorChart", true)

	pdf.SetHeaderFunc(func() {
		if pdf.PageNo() > 1 {
			pdf.SetY(28)
			doc.text(pdfPageLeft, pdfPageWidth-172, 12, docTitle+" · "+patientName, "B", 8.5, pdfAccent, "L")
			titleBottom := pdf.GetY()
			pdf.SetY(28)
			doc.text(pdfPageRight-160, 160, 12, generatedAt.In(zone).Format("02/01/2006 15:04"), "", 8, pdfMuted, "R")
			headerBottom := max(titleBottom, pdf.GetY())
			doc.rule(pdfPageLeft, pdfPageRight, headerBottom+4)
			pdf.SetY(headerBottom + 13)
		}
	})
	pdf.SetFooterFunc(func() {
		pdf.SetY(-28)
		doc.rule(pdfPageLeft, pdfPageRight, pdf.GetY()-4)
		doc.text(pdfPageLeft, 260, 12, "DoctorChart · Documento clínico confidencial", "", 7.5, pdfMuted, "L")
		pdf.SetY(-28)
		doc.text(pdfPageRight-150, 150, 12, fmt.Sprintf("Página %d de {nb}", pdf.PageNo()), "", 7.5, pdfMuted, "R")
	})

	pdf.AddPage()
	return doc, nil
}

func (d *clinicalPDFDoc) font(style string, size float64, color [3]int) {
	d.pdf.SetFont("Clinical", style, size)
	d.pdf.SetTextColor(color[0], color[1], color[2])
}

func (d *clinicalPDFDoc) text(x, w, leading float64, value, style string, size float64, color [3]int, align string) {
	d.font(style, size, color)
	d.pdf.SetX(x)
	d.pdf.MultiCell(w, leading, d.translate(value), "", align, false)
}

func (d *clinicalPDFDoc) rule(x1, x2, y float64) {
	d.pdf.SetDrawColor(pdfBorder[0], pdfBorder[1], pdfBorder[2])
	d.pdf.SetLineWidth(0.6)
	d.pdf.Line(x1, y, x2, y)
}

func (d *clinicalPDFDoc) room(h float64) {
	if d.pdf.GetY()+h > pdfPageBottom {
		d.pdf.AddPage()
	}
}

func (d *clinicalPDFDoc) sectionHeading(title string) {
	d.room(34)
	d.pdf.Ln(6)
	d.pdf.SetFillColor(pdfAccent[0], pdfAccent[1], pdfAccent[2])
	d.pdf.Rect(pdfPageLeft, d.pdf.GetY()+2, 3, 12, "F")
	d.text(pdfPageLeft+9, pdfPageWidth-9, 16, title, "B", 11, pdfInk, "L")
	d.rule(pdfPageLeft, pdfPageRight, d.pdf.GetY()+2)
	d.pdf.SetY(d.pdf.GetY() + 8)
}

func (d *clinicalPDFDoc) row(fill [3]int, prominent bool, fields ...pdfField) {
	var visible []pdfField
	for _, item := range fields {
		if item.value = strings.TrimSpace(item.value); item.value != "" {
			visible = append(visible, item)
		}
	}
	if len(visible) == 0 {
		return
	}
	const pad, labelLine, gap = 11.0, 11.0, 2.0
	col := pdfPageWidth / float64(len(visible))
	valueStyle, valueSize, valueLine := "", 10.0, 13.0
	if prominent {
		valueStyle, valueSize, valueLine = "B", 13.0, 17.0
	}
	labelHeight, valueHeight := labelLine, valueLine
	for _, item := range visible {
		d.font("B", 8, pdfMuted)
		labelHeight = max(labelHeight, labelLine*float64(len(d.pdf.SplitText(d.translate(item.label), col-2*pad))))
		d.font(valueStyle, valueSize, pdfInk)
		valueHeight = max(valueHeight, valueLine*float64(len(d.pdf.SplitText(d.translate(item.value), col-2*pad))))
	}
	height := 2*pad + labelHeight + gap + valueHeight
	d.room(height)
	top := d.pdf.GetY()
	d.pdf.SetFillColor(fill[0], fill[1], fill[2])
	d.pdf.SetDrawColor(pdfBorder[0], pdfBorder[1], pdfBorder[2])
	d.pdf.SetLineWidth(0.55)
	d.pdf.RoundedRect(pdfPageLeft, top, pdfPageWidth, height, 6, "1234", "FD")
	for i, item := range visible {
		column := pdfPageLeft + float64(i)*col
		if i > 0 {
			d.pdf.Line(column, top+pad, column, top+height-pad)
		}
		d.pdf.SetY(top + pad)
		d.text(column+pad, col-2*pad, labelLine, item.label, "B", 8, pdfMuted, "L")
		d.pdf.SetY(top + pad + labelHeight + gap)
		d.text(column+pad, col-2*pad, valueLine, item.value, valueStyle, valueSize, pdfInk, "L")
	}
	d.pdf.SetY(top + height + 6)
}

func (d *clinicalPDFDoc) notes(fields ...pdfField) {
	var visible []pdfField
	for _, item := range fields {
		if item.value = strings.TrimSpace(item.value); item.value != "" {
			visible = append(visible, item)
		}
	}
	lineCount := func(value string, w float64) int {
		d.font("", 10, pdfInk)
		return len(d.pdf.SplitText(d.translate(value), w))
	}
	for len(visible) > 0 {
		item := visible[0]
		visible = visible[1:]
		if len(visible) > 0 && lineCount(item.value, pdfPageWidth/2-22) <= 3 && lineCount(visible[0].value, pdfPageWidth/2-22) <= 3 {
			d.row(pdfWhite, false, item, visible[0])
			visible = visible[1:]
		} else if lineCount(item.value, pdfPageWidth-22) <= 7 {
			d.row(pdfWhite, false, item)
		} else {
			// Let long notes flow across pages without a fixed-height box.
			d.font("B", 8, pdfMuted)
			labelHeight := 11 * float64(len(d.pdf.SplitText(d.translate(item.label), pdfPageWidth-22)))
			d.room(labelHeight + 26)
			d.text(pdfPageLeft+11, pdfPageWidth-22, 11, item.label, "B", 8, pdfMuted, "L")
			d.text(pdfPageLeft+11, pdfPageWidth-22, 13, item.value, "", 10, pdfInk, "L")
			d.pdf.Ln(8)
		}
	}
}

func (d *clinicalPDFDoc) renderEditorialHeader(docTitle, dateLabel, dateValue, authorName, authorLicense string, logo *workspace.LogoAsset) {
	d.pdf.SetFillColor(pdfAccent[0], pdfAccent[1], pdfAccent[2])
	d.pdf.Rect(pdfPageLeft, 34, 24, 3, "F")
	d.pdf.SetY(42)
	d.text(pdfPageLeft, 340.0, 13, "DoctorChart", "B", 10, pdfAccent, "L")
	d.text(pdfPageLeft, 340.0, 24, docTitle, "B", 20, pdfInk, "L")
	headerBottom := d.pdf.GetY()

	d.pdf.SetY(44)
	d.text(pdfPageRight-160, 160, 11, dateLabel, "B", 8, pdfMuted, "R")
	d.text(pdfPageRight-160, 160, 14, dateValue, "B", 9.5, pdfInk, "R")
	d.pdf.SetY(max(headerBottom, d.pdf.GetY()) + 10)
	d.rule(pdfPageLeft, pdfPageRight, d.pdf.GetY())
	d.pdf.Ln(10)

	hasLogo := logo != nil && len(logo.PNG) > 0
	if authorName != "" || authorLicense != "" || hasLogo {
		authorStartY := d.pdf.GetY()
		authorW := pdfPageWidth
		logoBottom := authorStartY
		if hasLogo {
			drawW, drawH := fitBox(logo.Width, logo.Height, 56.0, 56.0)
			drawPDFPNG(d.pdf, "hc-logo-", logo.SHA256, logo.PNG, pdfPageRight-drawW, authorStartY, drawW, drawH)
			logoBottom = authorStartY + drawH
			authorW = pdfPageWidth - drawW - 16
		}
		if authorName != "" || authorLicense != "" {
			d.text(pdfPageLeft, authorW, 11, "Profesional tratante", "B", 8, pdfMuted, "L")
			if authorName != "" {
				d.text(pdfPageLeft, authorW, 16, authorName, "B", 12, pdfInk, "L")
			}
			if authorLicense != "" {
				d.text(pdfPageLeft, authorW, 13, "Matrícula profesional: "+authorLicense, "", 9, pdfMuted, "L")
			}
		}
		d.pdf.SetY(max(d.pdf.GetY(), logoBottom))
		d.pdf.Ln(8)
	}
}

func pdfStringPtr(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}

func (d *clinicalPDFDoc) renderPatientCard(p Patient, ageReference time.Time, ageLabel string) {
	birthStr := formatLocalDate(p.BirthDate)
	ageStr := ""
	if birth, err := time.Parse("2006-01-02", p.BirthDate); err == nil {
		day := time.Date(ageReference.Year(), ageReference.Month(), ageReference.Day(), 0, 0, 0, 0, time.UTC)
		if age := printAge(birth, day); age != nil {
			ageStr = *age
		}
	}
	dniStr := pdfStringPtr(p.NationalID)
	if dniStr == "" {
		dniStr = "No informado"
	}
	gender := strings.ToUpper(pdfStringPtr(p.Gender))
	genderLabel := "No especificado"
	patientFill, badgeFill := pdfSoftBg, [3]int{222, 237, 230}
	switch gender {
	case "MALE":
		genderLabel, patientFill, badgeFill = "Varón", [3]int{239, 248, 250}, [3]int{211, 233, 241}
	case "FEMALE":
		genderLabel, patientFill, badgeFill = "Mujer", [3]int{253, 245, 248}, [3]int{247, 225, 236}
	case "OTHER":
		genderLabel = "Otro"
	}

	coverage := "Particular / Sin cobertura registrada"
	if ins, err := wizard.Decode(p.Insurance); err == nil && ins != nil {
		prov, _ := ins["providerName"].(string)
		plan, _ := ins["planName"].(string)
		aff, _ := ins["affiliateNumber"].(string)
		prov = strings.TrimSpace(prov)
		plan = strings.TrimSpace(plan)
		aff = strings.TrimSpace(aff)
		var parts []string
		if prov != "" {
			parts = append(parts, prov)
		} else if plan != "" || aff != "" {
			parts = append(parts, "Particular")
		}
		if plan != "" {
			parts = append(parts, "Plan "+plan)
		}
		if aff != "" {
			parts = append(parts, "N° de afiliado "+aff)
		}
		if len(parts) > 0 {
			coverage = strings.Join(parts, " · ")
		}
	}

	const nameX, nameWidth, coverageX, coverageWidth = pdfPageLeft + 59, 244.0, pdfPageLeft + 325, 174.0
	d.font("B", 16, pdfInk)
	nameHeight := 19 * float64(len(d.pdf.SplitText(d.translate(p.FullName), nameWidth)))
	d.font("", 9.5, pdfInk)
	coverageHeight := 11 + 13*float64(len(d.pdf.SplitText(d.translate(coverage), coverageWidth)))
	cardHeight := max(56, max(nameHeight, coverageHeight)+22)
	d.room(30 + cardHeight)
	d.sectionHeading("Datos del paciente")
	top := d.pdf.GetY()
	d.pdf.SetFillColor(patientFill[0], patientFill[1], patientFill[2])
	d.pdf.SetDrawColor(pdfBorder[0], pdfBorder[1], pdfBorder[2])
	d.pdf.SetLineWidth(0.55)
	d.pdf.RoundedRect(pdfPageLeft, top, pdfPageWidth, cardHeight, 7, "1234", "FD")
	drawConsultationPatientBadge(d.pdf, pdfPageLeft+30, top+cardHeight/2, gender, badgeFill, pdfAccent)
	d.pdf.SetY(top + (cardHeight-nameHeight)/2)
	d.text(nameX, nameWidth, 19, p.FullName, "B", 16, pdfInk, "L")
	d.pdf.SetY(top + (cardHeight-coverageHeight)/2)
	d.text(coverageX, coverageWidth, 11, "Obra social / Cobertura", "B", 8, pdfMuted, "L")
	d.text(coverageX, coverageWidth, 13, coverage, "", 9.5, pdfInk, "L")
	d.pdf.SetY(top + cardHeight + 5)
	d.row(pdfWhite, false,
		pdfField{"Documento", dniStr},
		pdfField{"Fecha de nacimiento", birthStr},
		pdfField{ageLabel, ageStr},
		pdfField{"Sexo registrado", genderLabel},
	)
}

func (d *clinicalPDFDoc) renderEncounterBlock(enc Encounter, zone *time.Location, showHeading bool) {
	encounterLocal := enc.instant.In(zone)
	if showHeading {
		d.room(80)
		d.sectionHeading("Datos de la consulta")
	} else {
		d.room(66)
		d.pdf.Ln(4)
		d.text(pdfPageLeft, pdfPageWidth, 14, fmt.Sprintf("Consulta · %s · %s", encounterLocal.Format("02/01/2006 15:04"), consultationTypeLabel(enc.Type)), "B", 10.5, pdfAccent, "L")
		d.rule(pdfPageLeft, pdfPageRight, d.pdf.GetY()+2)
		d.pdf.Ln(6)
	}
	d.row(pdfSoftBg, false,
		pdfField{"Fecha de atención", encounterLocal.Format("02/01/2006 15:04")},
		pdfField{"Tipo de atención", consultationTypeLabel(enc.Type)},
		pdfField{"Especialidad", enc.Specialty.Name},
		pdfField{"Ficha", pdfStringPtr(enc.TemplateName)},
	)
	d.notes(
		pdfField{"Motivo de consulta", pdfStringPtr(enc.Complaint)},
		pdfField{"Enfermedad", pdfStringPtr(enc.Disease)},
		pdfField{"Enfermedad actual / Evolución", pdfStringPtr(enc.History)},
		pdfField{"Examen físico", pdfStringPtr(enc.Physical)},
	)

	var measurements []pdfField
	if enc.Measurements.Weight != nil {
		measurements = append(measurements, pdfField{"Peso", fmt.Sprintf("%.2f kg", *enc.Measurements.Weight)})
	}
	if enc.Measurements.Height != nil {
		measurements = append(measurements, pdfField{"Longitud / talla", fmt.Sprintf("%.1f cm", *enc.Measurements.Height)})
	}
	if enc.Measurements.Head != nil {
		measurements = append(measurements, pdfField{"Perímetro cefálico", fmt.Sprintf("%.1f cm", *enc.Measurements.Head)})
	}
	if len(measurements) > 0 {
		d.room(68)
		d.text(pdfPageLeft, pdfPageWidth, 15, "Mediciones", "B", 10, pdfAccent, "L")
		d.pdf.Ln(3)
		d.row(pdfSoftBg, true, measurements...)
	}

	diagnosis := pdfStringPtr(enc.Diagnosis)
	if code := pdfStringPtr(enc.DiagnosisCode); code != "" && diagnosis != "" {
		diagnosis = "[" + code + "] " + diagnosis
	}
	d.notes(
		pdfField{"Diagnóstico", diagnosis},
		pdfField{"Tratamiento / Plan", pdfStringPtr(enc.Treatment)},
		pdfField{"Seguimiento", pdfStringPtr(enc.FollowUp)},
		pdfField{"Próximo control", formatLocalDate(pdfStringPtr(enc.FollowUpDate))},
	)

	var customFields []pdfField
	if eForm, err := wizard.Decode(enc.Snapshot); err == nil {
		if eVals, err := wizard.Decode(enc.Values); err == nil {
			visible := wizard.VisibleValues(eForm, eVals)
			projectedKeys := map[string]bool{
				"sys_disease": true, "disease": true, "enc_chief_complaint": true,
				"chiefComplaint": true, "complaint": true, "historyOfPresentIllness": true,
				"presentIllness": true, "physicalExamination": true, "physicalExam": true,
				"primaryDiagnosisDescription": true, "diagnosis": true, "treatmentPlan": true,
				"treatment": true, "followUpInstructions": true, "followUp": true, "followUpDate": true,
				"weightKg": true, "weight": true, "heightCm": true, "height": true,
				"headCircumferenceCm": true, "headCircumference": true,
			}
			if cats, ok := eForm["categories"].([]any); ok {
				for _, rawCat := range cats {
					cat, _ := rawCat.(map[string]any)
					if cat["key"] == "sys_clinical_history" {
						continue
					}
					if fields, ok := cat["fields"].([]any); ok {
						for _, rawF := range fields {
							f, _ := rawF.(map[string]any)
							k, _ := f["key"].(string)
							lbl, _ := f["label"].(string)
							if projectedKeys[k] || strings.HasPrefix(k, "encounter.") {
								continue
							}
							if formatted := formatCustomValue(visible[k], f); formatted != "" {
								customFields = append(customFields, pdfField{lbl, formatted})
							}
						}
					}
				}
			}
		}
	}

	var fResults map[string]wizard.FormulaResult
	if len(enc.Results) > 0 && string(enc.Results) != "null" && json.Unmarshal(enc.Results, &fResults) == nil && len(fResults) > 0 {
		keys := make([]string, 0, len(fResults))
		for k, r := range fResults {
			if r.Status == "READY" && r.Value != nil {
				keys = append(keys, k)
			}
		}
		slices.Sort(keys)
		if len(keys) > 0 {
			var calcParts []string
			for _, k := range keys {
				r := fResults[k]
				calcParts = append(calcParts, fmt.Sprintf("%s: %g", k, *r.Value))
			}
			customFields = append(customFields, pdfField{"Cálculos clínicos", strings.Join(calcParts, "  ·  ")})
		}
	}
	d.notes(customFields...)
	d.pdf.Ln(4)
}

func (d *clinicalPDFDoc) renderFormattedNarrative(body string) {
	lines := strings.Split(strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\r", "\n"), "\n")
	for _, rawLine := range lines {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" {
			d.pdf.Ln(5)
			continue
		}
		if strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* ") || strings.HasPrefix(trimmed, "• ") {
			itemText := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(trimmed, "- "), "* "), "• "))
			d.room(16)
			y := d.pdf.GetY()
			d.font("B", 10, pdfAccent)
			d.pdf.SetXY(pdfPageLeft+8, y)
			d.pdf.CellFormat(10, 14, "•", "", 0, "L", false, 0, "")
			d.pdf.SetY(y)
			d.text(pdfPageLeft+20, pdfPageWidth-24, 14, itemText, "", 10, pdfInk, "L")
			d.pdf.Ln(2)
			continue
		}
		d.room(16)
		d.text(pdfPageLeft+4, pdfPageWidth-8, 14, trimmed, "", 10, pdfInk, "L")
		d.pdf.Ln(2)
	}
}

func (d *clinicalPDFDoc) renderSignatureBlock(sig *workspace.SignatureAsset, authorName, authorLicense string) {
	if sig != nil {
		stamp := strings.TrimSpace(sig.StampText)
		drawW, drawH := fitBox(sig.Width, sig.Height, 156.0, 54.0)
		d.room(drawH + 64)
		d.pdf.Ln(16)
		sigY := d.pdf.GetY()
		sigX := (pdfPageRight - 182) + (182-drawW)/2
		drawPDFPNG(d.pdf, "hc-sig-", sig.SHA256, sig.ImagePNG, sigX, sigY, drawW, drawH)
		lineY := sigY + drawH + 4
		d.rule(pdfPageRight-182, pdfPageRight, lineY)
		d.pdf.SetY(lineY + 5)
		d.text(pdfPageRight-182, 182, 14, "Firma y sello del profesional", "B", 9, pdfInk, "C")
		if stamp != "" {
			d.text(pdfPageRight-182, 182, 13, stamp, "", 8.5, pdfInk, "C")
		}
		if authorLicense != "" && (stamp == "" || !strings.Contains(stamp, authorLicense)) {
			d.text(pdfPageRight-182, 182, 13, "Matrícula profesional: "+authorLicense, "", 8.5, pdfMuted, "C")
		}
		return
	}
	d.room(90)
	d.pdf.Ln(32)
	d.rule(pdfPageRight-182, pdfPageRight, d.pdf.GetY())
	d.pdf.Ln(5)
	d.text(pdfPageRight-182, 182, 14, "Firma y sello del profesional", "B", 9, pdfInk, "C")
	if authorName != "" {
		d.text(pdfPageRight-182, 182, 13, authorName, "B", 8.5, pdfInk, "C")
	}
	if authorLicense != "" {
		d.text(pdfPageRight-182, 182, 13, "Matrícula profesional: "+authorLicense, "", 8.5, pdfMuted, "C")
	}
}

func (d *clinicalPDFDoc) bytes(errMessage string) ([]byte, error) {
	var buf bytes.Buffer
	if err := d.pdf.Output(&buf); err != nil {
		return nil, api.Failure(500, "PDF_GENERATION_FAILED", strings.TrimSuffix(strings.TrimSpace(errMessage), ":"))
	}
	return buf.Bytes(), nil
}

func patientPDFSlug(fullName string, patientID int64) string {
	slug := strings.ToLower(strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			return r
		}
		if r == ' ' || r == '-' {
			return '-'
		}
		return -1
	}, fullName))
	if slug == "" {
		return fmt.Sprintf("paciente-%d", patientID)
	}
	return slug
}
