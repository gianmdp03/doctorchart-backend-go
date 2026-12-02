package growth

import (
	"crypto/sha256"
	"embed"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"sort"
	"strconv"
	"strings"
)

//go:embed data/intergrowth/*.csv data/intergrowth/manifest.json
var pretermFiles embed.FS

const (
	PretermReferenceName = "INTERGROWTH-21st"
	PretermMinBirthDays  = 168 // 24+0 semanas EG
	PretermSplitDays     = 231 // 33+0 semanas EG
	PretermMaxBirthDays  = 300 // 42+6 semanas EG
	PretermTermDays      = 259 // 37+0 semanas EG
	PretermMinPostDays   = 189 // 27+0 semanas EPM
	PretermMaxPostDays   = 448 // 64+0 semanas EPM
)

var pretermPercentiles = []int{3, 10, 50, 90, 97}
var pretermCentileZ = []float64{
	-1.8807936081512509, // P3
	-1.2815515655446004, // P10
	0,                   // P50
	1.2815515655446004,  // P90
	1.8807936081512509,  // P97
}

type st3Row struct {
	X     int
	Mu    float64
	Sigma float64
	Nu    float64
	Tau   float64
}

// PretermReferences holds verified INTERGROWTH-21st newborn birth size (ST3 + <33w equations)
// and preterm postnatal longitudinal growth (27-64 weeks PMA equations).
type PretermReferences struct {
	st3Tables  map[string][]st3Row
	provenance map[string]json.RawMessage
}

func LoadPreterm() (*PretermReferences, error) {
	return loadPretermReferences(pretermFiles)
}

func loadPretermReferences(source fs.FS) (*PretermReferences, error) {
	r := &PretermReferences{
		st3Tables:  map[string][]st3Row{},
		provenance: map[string]json.RawMessage{},
	}
	manifest, err := fs.ReadFile(source, "data/intergrowth/manifest.json")
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(manifest, &r.provenance); err != nil {
		return nil, err
	}
	for key := range r.provenance {
		payload, err := fs.ReadFile(source, "data/intergrowth/"+key+".csv")
		if err != nil {
			return nil, err
		}
		var meta struct {
			NormalizedSHA256 string `json:"normalizedSha256"`
		}
		if err := json.Unmarshal(r.provenance[key], &meta); err != nil || meta.NormalizedSHA256 == "" {
			return nil, fmt.Errorf("missing provenance hash for %s", key)
		}
		sum := sha256.Sum256(payload)
		if hex.EncodeToString(sum[:]) != meta.NormalizedSHA256 {
			return nil, fmt.Errorf("checksum mismatch for %s", key)
		}
		rows, err := parseST3Table(payload)
		if err != nil {
			return nil, fmt.Errorf("invalid INTERGROWTH table %s: %w", key, err)
		}
		r.st3Tables[key] = rows
	}
	if len(r.st3Tables) != 6 {
		return nil, fmt.Errorf("expected 6 INTERGROWTH ST3 tables, got %d", len(r.st3Tables))
	}
	addEquationProvenance := func(key, paper, url string) {
		raw, _ := json.Marshal(map[string]string{
			"paper":  paper,
			"source": url,
		})
		r.provenance[key] = raw
	}
	const vpnsPaper = "Villar et al. Lancet 2015;386:234-43 (INTERGROWTH-21st Very Preterm Newborn Size)"
	const vpnsURL = "https://www.intergrowth21.org/"
	const pngPaper = "Villar et al. Lancet Glob Health 2015;3:e681-91 (INTERGROWTH-21st Postnatal Growth of Preterm Infants)"
	const pngURL = "https://www.intergrowth21.org/"
	for _, metric := range []string{"weight", "length", "head"} {
		for _, sexKey := range []string{"boys", "girls"} {
			addEquationProvenance("preterm_nbs_lt33_"+metric+"_"+sexKey, vpnsPaper, vpnsURL)
			addEquationProvenance("preterm_png_"+metric+"_"+sexKey, pngPaper, pngURL)
		}
	}
	return r, nil
}

func parseST3Table(payload []byte) ([]st3Row, error) {
	reader := csv.NewReader(strings.NewReader(string(payload)))
	header, err := reader.Read()
	if err != nil {
		return nil, err
	}
	if len(header) != 5 || header[0] != "ga_days" || header[1] != "mu" || header[2] != "sigma" || header[3] != "nu" || header[4] != "tau" {
		return nil, errors.New("unexpected ST3 CSV header")
	}
	var rows []st3Row
	for {
		rec, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		x, err := strconv.Atoi(rec[0])
		if err != nil {
			return nil, err
		}
		mu, err := strconv.ParseFloat(rec[1], 64)
		if err != nil {
			return nil, err
		}
		sigma, err := strconv.ParseFloat(rec[2], 64)
		if err != nil {
			return nil, err
		}
		nu, err := strconv.ParseFloat(rec[3], 64)
		if err != nil {
			return nil, err
		}
		tau, err := strconv.ParseFloat(rec[4], 64)
		if err != nil {
			return nil, err
		}
		if !finite(mu) || !finite(sigma) || !finite(nu) || !finite(tau) || sigma <= 0 || nu <= 0 || tau <= 0 {
			return nil, errors.New("invalid non-positive ST3 parameter")
		}
		rows = append(rows, st3Row{X: x, Mu: mu, Sigma: sigma, Nu: nu, Tau: tau})
	}
	if len(rows) == 0 {
		return nil, errors.New("empty ST3 table")
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].X < rows[j].X })
	return rows, nil
}

// PretermCatalog returns the 18 INTERGROWTH-21st chart definitions (birth size <33w, birth size >=33w, postnatal 27-64w PMA)
// strictly isolated from WHO and Down syndrome definitions.
func PretermCatalog() []Definition {
	result := make([]Definition, 0, 18)
	add := func(id, dataset, indicator, title, sex string, x, y Axis) {
		result = append(result, Definition{
			ID:              id,
			PDFNumber:       len(result) + 1,
			PDFPage:         0,
			Indicator:       indicator,
			Title:           title,
			Sex:             sex,
			AgeMinMonths:    x.Min,
			AgeMaxMonths:    x.Max,
			Reference:       PretermReferenceName,
			Dataset:         dataset,
			MeasurementMode: "RECUMBENT",
			X:               x,
			Y:               y,
			Percentiles:     append([]int(nil), pretermPercentiles...),
			Source:          "https://www.sap.org.ar/uploads/consensos/consensos_recomendaciones-para-la-evaluacion-del-tamano-al-nacer-y-del-crecimiento-posnatal-de-los-recien-nacidos-prematuros-106.pdf",
		})
	}
	gaLt33Axis := Axis{Variable: "GESTATIONAL_AGE", Unit: "semanas", Min: 24, Max: 33, Step: 1, MinorStep: 1}
	gaGe33Axis := Axis{Variable: "GESTATIONAL_AGE", Unit: "semanas", Min: 33, Max: 43, Step: 1, MinorStep: 1}
	pmaAxis := Axis{Variable: "POSTMENSTRUAL_AGE", Unit: "semanas", Min: 27, Max: 64, Step: 3, MinorStep: 1}

	for _, sex := range []string{"MALE", "FEMALE"} {
		sexKey, sexLabel := "girls", "Niñas"
		if sex == "MALE" {
			sexKey, sexLabel = "boys", "Niños"
		}
		// Newborn birth size < 33 weeks (24+0 to 32+6)
		add(
			"preterm_nbs_lt33_weight_"+sexKey,
			"preterm_nbs_lt33_weight_"+sexKey,
			"WEIGHT",
			"Tamaño al nacer (<33 sem) · Peso · "+sexLabel,
			sex,
			gaLt33Axis,
			Axis{Variable: "WEIGHT", Unit: "kg", Min: 0, Max: 3, Step: 0.5, MinorStep: 0.1},
		)
		add(
			"preterm_nbs_lt33_length_"+sexKey,
			"preterm_nbs_lt33_length_"+sexKey,
			"LENGTH",
			"Tamaño al nacer (<33 sem) · Longitud · "+sexLabel,
			sex,
			gaLt33Axis,
			Axis{Variable: "LENGTH", Unit: "cm", Min: 25, Max: 50, Step: 5, MinorStep: 1},
		)
		add(
			"preterm_nbs_lt33_head_"+sexKey,
			"preterm_nbs_lt33_head_"+sexKey,
			"HEAD_CIRCUMFERENCE",
			"Tamaño al nacer (<33 sem) · Perímetro cefálico · "+sexLabel,
			sex,
			gaLt33Axis,
			Axis{Variable: "HEAD_CIRCUMFERENCE", Unit: "cm", Min: 18, Max: 36, Step: 2, MinorStep: 1},
		)

		// Newborn birth size >= 33 weeks (33+0 to 42+6)
		add(
			"preterm_nbs_ge33_weight_"+sexKey,
			"nbs_weight_"+sexKey,
			"WEIGHT",
			"Tamaño al nacer (≥33 sem) · Peso · "+sexLabel,
			sex,
			gaGe33Axis,
			Axis{Variable: "WEIGHT", Unit: "kg", Min: 1, Max: 5, Step: 0.5, MinorStep: 0.1},
		)
		add(
			"preterm_nbs_ge33_length_"+sexKey,
			"nbs_length_"+sexKey,
			"LENGTH",
			"Tamaño al nacer (≥33 sem) · Longitud · "+sexLabel,
			sex,
			gaGe33Axis,
			Axis{Variable: "LENGTH", Unit: "cm", Min: 35, Max: 60, Step: 5, MinorStep: 1},
		)
		add(
			"preterm_nbs_ge33_head_"+sexKey,
			"nbs_head_"+sexKey,
			"HEAD_CIRCUMFERENCE",
			"Tamaño al nacer (≥33 sem) · Perímetro cefálico · "+sexLabel,
			sex,
			gaGe33Axis,
			Axis{Variable: "HEAD_CIRCUMFERENCE", Unit: "cm", Min: 26, Max: 40, Step: 2, MinorStep: 1},
		)

		// Postnatal preterm growth (27 to 64 weeks PMA)
		add(
			"preterm_png_weight_"+sexKey,
			"preterm_png_weight_"+sexKey,
			"WEIGHT",
			"Crecimiento posnatal prematuros · Peso · "+sexLabel,
			sex,
			pmaAxis,
			Axis{Variable: "WEIGHT", Unit: "kg", Min: 0, Max: 11, Step: 1, MinorStep: 0.5},
		)
		add(
			"preterm_png_length_"+sexKey,
			"preterm_png_length_"+sexKey,
			"LENGTH",
			"Crecimiento posnatal prematuros · Longitud · "+sexLabel,
			sex,
			pmaAxis,
			Axis{Variable: "LENGTH", Unit: "cm", Min: 25, Max: 75, Step: 5, MinorStep: 1},
		)
		add(
			"preterm_png_head_"+sexKey,
			"preterm_png_head_"+sexKey,
			"HEAD_CIRCUMFERENCE",
			"Crecimiento posnatal prematuros · Perímetro cefálico · "+sexLabel,
			sex,
			pmaAxis,
			Axis{Variable: "HEAD_CIRCUMFERENCE", Unit: "cm", Min: 20, Max: 50, Step: 5, MinorStep: 1},
		)
	}
	return result
}

func (r *PretermReferences) st3At(dataset string, gaDays int) (st3Row, bool) {
	rows := r.st3Tables[dataset]
	if len(rows) == 0 || gaDays < rows[0].X || gaDays > rows[len(rows)-1].X {
		return st3Row{}, false
	}
	idx := sort.Search(len(rows), func(i int) bool { return rows[i].X >= gaDays })
	if idx < len(rows) && rows[idx].X == gaDays {
		return rows[idx], true
	}
	return st3Row{}, false
}

// ValueAt returns the reference measurement for percentile p (0..1) or z-score at gaOrPmaDays.
func (r *PretermReferences) ValueAt(d Definition, totalDays int, z float64) (float64, bool) {
	p := normCDF(z)
	sexNum := 0.0
	if d.Sex == "MALE" {
		sexNum = 1.0
	}
	switch {
	case strings.HasPrefix(d.ID, "preterm_nbs_lt33_"):
		if totalDays < PretermMinBirthDays || totalDays >= PretermSplitDays {
			return 0, false
		}
		gaWeeks := float64(totalDays) / 7.0
		mu, sigma, logNormal := vpnsParams(d.Indicator, gaWeeks, sexNum)
		if logNormal {
			return math.Exp(mu + z*sigma), true
		}
		return mu + z*sigma, true

	case strings.HasPrefix(d.ID, "preterm_nbs_ge33_"):
		row, ok := r.st3At(d.Dataset, totalDays)
		if !ok {
			return 0, false
		}
		return qST3(p, row.Mu, row.Sigma, row.Nu, row.Tau), true

	case strings.HasPrefix(d.ID, "preterm_png_"):
		if totalDays < PretermMinPostDays || totalDays > PretermMaxPostDays {
			return 0, false
		}
		pmaWeeks := float64(totalDays) / 7.0
		mu, sigma, logNormal := pngParams(d.Indicator, pmaWeeks, sexNum)
		if logNormal {
			return math.Exp(mu + z*sigma), true
		}
		return mu + z*sigma, true
	}
	return 0, false
}

// EvaluateValue computes exact INTERGROWTH-21st Z-score and percentile at totalDays (GA days for NBS, PMA days for PNG).
func (r *PretermReferences) EvaluateValue(d Definition, totalDays int, value float64) *Evaluation {
	if !finite(value) || value <= 0 {
		return nil
	}
	sexNum := 0.0
	if d.Sex == "MALE" {
		sexNum = 1.0
	}
	var p, z float64
	switch {
	case strings.HasPrefix(d.ID, "preterm_nbs_lt33_"):
		if totalDays < PretermMinBirthDays || totalDays >= PretermSplitDays {
			return nil
		}
		gaWeeks := float64(totalDays) / 7.0
		mu, sigma, logNormal := vpnsParams(d.Indicator, gaWeeks, sexNum)
		if logNormal {
			z = (math.Log(value) - mu) / sigma
		} else {
			z = (value - mu) / sigma
		}
		p = normCDF(z)

	case strings.HasPrefix(d.ID, "preterm_nbs_ge33_"):
		row, ok := r.st3At(d.Dataset, totalDays)
		if !ok {
			return nil
		}
		p = pST3(value, row.Mu, row.Sigma, row.Nu, row.Tau)
		z = invNormCDF(p)

	case strings.HasPrefix(d.ID, "preterm_png_"):
		if totalDays < PretermMinPostDays || totalDays > PretermMaxPostDays {
			return nil
		}
		pmaWeeks := float64(totalDays) / 7.0
		mu, sigma, logNormal := pngParams(d.Indicator, pmaWeeks, sexNum)
		if logNormal {
			z = (math.Log(value) - mu) / sigma
		} else {
			z = (value - mu) / sigma
		}
		p = normCDF(z)

	default:
		return nil
	}
	if !finite(z) || !finite(p) {
		return nil
	}
	result := &Evaluation{Z: z}
	if z < -3 {
		result.PercentileLimit = "<0.135"
	} else if z > 3 {
		result.PercentileLimit = ">99.865"
	} else {
		pct := p * 100.0
		result.Percentile = &pct
	}
	return result
}

// Chart builds reference percentile curves [P3, P10, P50, P90, P97] across the chart domain in weeks.
func (r *PretermReferences) Chart(d Definition) ReferenceChart {
	chart := ReferenceChart{
		Definition: d,
		Curves:     []CurvePoint{},
		Provenance: r.provenance[d.Dataset],
	}
	appendDay := func(day int) {
		vals := make([]float64, len(pretermCentileZ))
		for i, z := range pretermCentileZ {
			v, ok := r.ValueAt(d, day, z)
			if !ok {
				return
			}
			vals[i] = v
		}
		chart.Curves = append(chart.Curves, CurvePoint{
			X:      float64(day) / 7.0,
			Values: vals,
		})
	}
	switch {
	case strings.HasPrefix(d.ID, "preterm_nbs_lt33_"):
		for day := PretermMinBirthDays; day < PretermSplitDays; day++ {
			appendDay(day)
		}
	case strings.HasPrefix(d.ID, "preterm_nbs_ge33_"):
		for day := PretermSplitDays; day <= PretermMaxBirthDays; day++ {
			appendDay(day)
		}
	case strings.HasPrefix(d.ID, "preterm_png_"):
		for week := 27; week <= 64; week++ {
			appendDay(week * 7)
		}
	}
	return chart
}

func pretermDefinitionApplicable(d Definition, perinatalTotalDays *int, ageDays int) bool {
	if perinatalTotalDays == nil {
		return false
	}
	gaDays := *perinatalTotalDays
	switch {
	case strings.HasPrefix(d.ID, "preterm_nbs_lt33_"):
		return gaDays >= PretermMinBirthDays && gaDays < PretermSplitDays
	case strings.HasPrefix(d.ID, "preterm_nbs_ge33_"):
		return gaDays >= PretermSplitDays && gaDays <= PretermMaxBirthDays
	case strings.HasPrefix(d.ID, "preterm_png_"):
		if gaDays >= PretermTermDays || ageDays < 0 {
			return false
		}
		pmaDays := gaDays + ageDays
		return pmaDays >= PretermMinPostDays && pmaDays <= PretermMaxPostDays
	default:
		return false
	}
}

func (r *PretermReferences) observationPoint(d Definition, gaDays int, o Observation) *Point {
	totalDays := gaDays
	if strings.HasPrefix(d.ID, "preterm_png_") {
		if o.Source == "BIRTH" || o.AgeDays <= 0 {
			return nil
		}
		totalDays = gaDays + o.AgeDays
		if totalDays < PretermMinPostDays || totalDays > PretermMaxPostDays {
			return nil
		}
	} else {
		if o.Source != "BIRTH" {
			return nil
		}
	}
	var value float64
	switch d.Indicator {
	case "WEIGHT":
		if !positive(o.Weight) {
			return nil
		}
		value = *o.Weight
	case "LENGTH":
		if !positive(o.Height) {
			return nil
		}
		value = *o.Height
	case "HEAD_CIRCUMFERENCE":
		if !positive(o.Head) {
			return nil
		}
		value = *o.Head
	default:
		return nil
	}
	ev := r.EvaluateValue(d, totalDays, value)
	if ev == nil {
		return nil
	}
	return &Point{
		Observation: o,
		X:           float64(totalDays) / 7.0,
		Value:       value,
		Evaluation:  ev,
	}
}

// PatientPretermCharts builds INTERGROWTH-21st charts for the given sex, gestational age at birth (in total days, nil if undocumented),
// current chronological age in days, and chronologically ordered observations.
func (r *PretermReferences) PatientPretermCharts(sex string, perinatalTotalDays *int, ageDays int, observations []Observation) []PatientChart {
	charts := []PatientChart{}
	isPreterm := perinatalTotalDays != nil && *perinatalTotalDays < PretermTermDays
	for _, d := range PretermCatalog() {
		if d.Sex != sex {
			continue
		}
		chart := PatientChart{
			ReferenceChart: r.Chart(d),
			Applicable:     pretermDefinitionApplicable(d, perinatalTotalDays, ageDays),
			Points:         []Point{},
		}
		if perinatalTotalDays == nil {
			charts = append(charts, chart)
			continue
		}
		gaDays := *perinatalTotalDays
		isPNG := strings.HasPrefix(d.ID, "preterm_png_")
		if isPNG && !isPreterm {
			charts = append(charts, chart)
			continue
		}
		if !isPNG && !chart.Applicable {
			charts = append(charts, chart)
			continue
		}
		for _, o := range observations {
			if isPNG {
				if o.Source == "BIRTH" || o.AgeDays <= 0 {
					continue
				}
				pmaDays := gaDays + o.AgeDays
				if pmaDays < PretermMinPostDays || pmaDays > PretermMaxPostDays {
					continue
				}
			} else if o.Source != "BIRTH" {
				continue
			}
			if pt := r.observationPoint(d, gaDays, o); pt != nil {
				chart.Points = append(chart.Points, *pt)
			} else {
				chart.Omitted++
			}
		}
		charts = append(charts, chart)
	}
	return charts
}

// Very Preterm Newborn Size (<33 weeks GA) parameters from Villar et al. Lancet 2015 / gigs::ig_vpns.
func vpnsParams(indicator string, gaWeeks, sexNum float64) (mu, sigma float64, logNormal bool) {
	switch indicator {
	case "WEIGHT":
		mu = -7.00303 + 1.325911*math.Sqrt(gaWeeks) + 0.0571937*sexNum
		sigma = math.Sqrt(0.0373218)
		return mu, sigma, true
	case "LENGTH":
		mu = 1.307633 + 1.270022*gaWeeks + 0.4263885*sexNum
		sigma = math.Sqrt(6.757543)
		return mu, sigma, false
	case "HEAD_CIRCUMFERENCE":
		mu = 0.7866522 + 0.887638*gaWeeks + 0.2513385*sexNum
		sigma = math.Sqrt(2.433481)
		return mu, sigma, false
	}
	return 0, 1, false
}

// Preterm Postnatal Growth (27-64 weeks PMA) parameters from Villar et al. Lancet Glob Health 2015 / gigs::ig_png.
func pngParams(indicator string, x, sexNum float64) (mu, sigma float64, logNormal bool) {
	x2 := x * x
	switch indicator {
	case "WEIGHT":
		mu = 2.591277 - 0.01155*math.Sqrt(x) - 2201.705/x2 + 0.0911639*sexNum
		sigma = 0.1470258 + 505.92394/x2 - (140.0576/x2)*math.Log(x)
		return mu, sigma, true
	case "LENGTH":
		mu = 4.136244 - 547.0018/x2 + 0.0026066*x + 0.0314961*sexNum
		sigma = 0.050489 + 310.44761/x2 - (90.0742/x2)*math.Log(x)
		return mu, sigma, true
	case "HEAD_CIRCUMFERENCE":
		mu = 55.53617 - 852.0059/x + 0.7957903*sexNum
		sigma = 3.0582292 + 3910.05/x2 - 180.5625/x
		return mu, sigma, false
	}
	return 0, 1, false
}

func normCDF(z float64) float64 {
	return 0.5 * math.Erfc(-z/math.Sqrt2)
}

// invNormCDF implements Wichura AS241 (full IEEE-754 double precision).
func invNormCDF(p float64) float64 {
	if p <= 0 {
		return math.Inf(-1)
	}
	if p >= 1 {
		return math.Inf(1)
	}
	q := p - 0.5
	if math.Abs(q) <= 0.425 {
		r := 0.180625 - q*q
		num := (((((((2.5090809287301226727e3*r+3.3430575583588128105e4)*r+6.7265770927008700853e4)*r+4.5921953931549871457e4)*r+1.3731693765509461125e4)*r+1.9715909503065514427e3)*r+1.3314166789178437745e2)*r + 3.3871328727963666080e0) * q
		den := (((((((5.2264952788528541610e3*r+2.8729085735721942674e4)*r+3.9307895800092710610e4)*r+2.1213794301586595867e4)*r+5.3941960214247511077e3)*r+6.8718700749205790830e2)*r+4.2313330701600911252e1)*r + 1.0)
		return num / den
	}
	var r float64
	if q < 0 {
		r = p
	} else {
		r = 1 - p
	}
	r = math.Sqrt(-math.Log(r))
	var val float64
	if r <= 5.0 {
		r -= 1.6
		num := (((((((7.74545014278341407640e-4*r+2.27238449892691845833e-2)*r+2.41780725177450611770e-1)*r+1.27045825245236838258e0)*r+3.64784832476320460504e0)*r+5.76949722146069140550e0)*r+4.63033784615654529590e0)*r + 1.42343711074968357734e0)
		den := (((((((1.05075007164441684324e-9*r+5.47593808499534494600e-4)*r+1.51986665636164571966e-2)*r+1.48103976427480074590e-1)*r+6.89767334985100004550e-1)*r+1.67638483018380384940e0)*r+2.05319162663775882187e0)*r + 1.0)
		val = num / den
	} else {
		r -= 5.0
		num := (((((((2.01033439929228813265e-7*r+2.71155556874348757815e-5)*r+1.24266094738807843860e-3)*r+2.65321895265761230930e-2)*r+2.96560571828504891230e-1)*r+1.78482653991729133580e0)*r+5.46378491116411436990e0)*r + 6.65790464350110377720e0)
		den := (((((((2.04426310338993978564e-15*r+1.42151175831644588870e-7)*r+1.84631831751005468180e-5)*r+7.86869131145613259100e-4)*r+1.48753612908506148525e-2)*r+1.36929880922735805310e-1)*r+5.99832206555887937690e-1)*r + 1.0)
		val = num / den
	}
	if q < 0 {
		return -val
	}
	return val
}

func pST3(y, mu, sigma, nu, tau float64) float64 {
	if y < mu {
		return (2.0 / (1.0 + nu*nu)) * studentTCDF(nu*(y-mu)/sigma, tau)
	}
	return (1.0 + 2.0*nu*nu*(studentTCDF((y-mu)/(sigma*nu), tau)-0.5)) / (1.0 + nu*nu)
}

func qST3(p, mu, sigma, nu, tau float64) float64 {
	c := 1.0 / (1.0 + nu*nu)
	if p < c {
		q := studentTQuantile(p*(1.0+nu*nu)/2.0, tau)
		return mu + (sigma/nu)*q
	}
	q := studentTQuantile((p*(1.0+nu*nu)-1.0)/(2.0*nu*nu)+0.5, tau)
	return mu + (sigma*nu)*q
}

func studentTCDF(t, df float64) float64 {
	if t == 0 {
		return 0.5
	}
	x := df / (df + t*t)
	ib := regIncBeta(df/2.0, 0.5, x)
	if t > 0 {
		return 1.0 - 0.5*ib
	}
	return 0.5 * ib
}

func studentTQuantile(p, df float64) float64 {
	if p <= 0 {
		return math.Inf(-1)
	}
	if p >= 1 {
		return math.Inf(1)
	}
	if p == 0.5 {
		return 0
	}
	sign := 1.0
	target := p
	if p < 0.5 {
		sign = -1.0
		target = 1.0 - p
	}
	lo := 0.0
	hi := 1.0
	for studentTCDF(hi, df) < target {
		hi *= 2.0
		if hi > 1e9 {
			break
		}
	}
	for i := 0; i < 80; i++ {
		mid := 0.5 * (lo + hi)
		if studentTCDF(mid, df) < target {
			lo = mid
		} else {
			hi = mid
		}
		if hi-lo <= 1e-13*(1+mid) {
			break
		}
	}
	return sign * 0.5 * (lo + hi)
}

func regIncBeta(a, b, x float64) float64 {
	if x <= 0 {
		return 0
	}
	if x >= 1 {
		return 1
	}
	la, _ := math.Lgamma(a)
	lb, _ := math.Lgamma(b)
	lab, _ := math.Lgamma(a + b)
	bt := math.Exp(lab - la - lb + a*math.Log(x) + b*math.Log(1.0-x))
	if x < (a+1.0)/(a+b+2.0) {
		return bt * betaCF(a, b, x) / a
	}
	return 1.0 - bt*betaCF(b, a, 1.0-x)/b
}

func betaCF(a, b, x float64) float64 {
	const maxIter = 200
	const eps = 3e-14
	const fpMin = 1e-300
	qab := a + b
	qap := a + 1.0
	qam := a - 1.0
	c := 1.0
	d := 1.0 - qab*x/qap
	if math.Abs(d) < fpMin {
		d = fpMin
	}
	d = 1.0 / d
	h := d
	for m := 1; m <= maxIter; m++ {
		m2 := float64(2 * m)
		aa := float64(m) * (b - float64(m)) * x / ((qam + m2) * (a + m2))
		d = 1.0 + aa*d
		if math.Abs(d) < fpMin {
			d = fpMin
		}
		c = 1.0 + aa/c
		if math.Abs(c) < fpMin {
			c = fpMin
		}
		d = 1.0 / d
		h *= d * c
		aa = -(a + float64(m)) * (qab + float64(m)) * x / ((a + m2) * (qap + m2))
		d = 1.0 + aa*d
		if math.Abs(d) < fpMin {
			d = fpMin
		}
		c = 1.0 + aa/c
		if math.Abs(c) < fpMin {
			c = fpMin
		}
		d = 1.0 / d
		del := d * c
		h *= del
		if math.Abs(del-1.0) < eps {
			break
		}
	}
	return h
}
