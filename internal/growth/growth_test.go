package growth

import (
	"encoding/json"
	"math"
	"os"
	"testing"
	"time"
)

func references(t *testing.T) *References {
	t.Helper()
	r, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestCatalogTwentyTwoChartsWHOAndSAP(t *testing.T) {
	r := references(t)
	catalog := Catalog()
	wantIDs := []string{"wfa06_girls", "wfa06_boys", "lfa06_girls", "lfa06_boys", "hfa06_girls", "hfa06_boys", "hcfa06_boys", "hcfa06_girls", "wfa07_girls", "wfa07_boys", "hfa07_girls", "hfa07_boys", "wfl06_girls", "wfl06_boys", "wfh06_girls", "wfh06_boys", "bfa06_girls", "bfa06_boys", "bfa07_girls", "bfa07_boys", "wfa_sap_girls", "wfa_sap_boys"}
	wantPages := []int{1, 2, 2, 3, 3, 4, 4, 5, 5, 6, 6, 7, 7, 8, 8, 9, 9, 10, 10, 11, 37, 61}
	wantNumbers := []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 7, 31}
	if len(catalog) != 22 {
		t.Fatalf("catalog count %d", len(catalog))
	}
	seen := map[string]bool{}
	for i, d := range catalog {
		if d.ID != wantIDs[i] || d.PDFPage != wantPages[i] || d.PDFNumber != wantNumbers[i] || seen[d.ID] {
			t.Fatalf("chart %d: %+v", i+1, d)
		}
		seen[d.ID] = true
		if d.Reference == "SAP 2013" {
			if len(d.Percentiles) != 5 || d.Percentiles[0] != 3 || d.Percentiles[1] != 10 || d.Percentiles[2] != 50 || d.Percentiles[3] != 90 || d.Percentiles[4] != 97 {
				t.Fatal(d.ID)
			}
		} else if len(d.Percentiles) != 5 || d.Percentiles[0] != 3 || d.Percentiles[1] != 15 || d.Percentiles[2] != 50 || d.Percentiles[3] != 85 || d.Percentiles[4] != 97 {
			t.Fatal(d.ID)
		}
		if d.X.Variable == "LENGTH" || d.X.Variable == "HEIGHT" {
			if d.X.Unit != "cm" || d.Y.Unit != "kg" {
				t.Fatal(d.ID)
			}
		} else if d.X.Variable != "AGE" || d.X.Unit != "meses" {
			t.Fatal(d.ID)
		}
		chart := r.Chart(d)
		if len(chart.Curves) == 0 || !json.Valid(chart.Provenance) {
			t.Fatal(d.ID)
		}
		for _, p := range chart.Curves {
			for j, v := range p.Values {
				if !finite(v) || v <= 0 || (j > 0 && v <= p.Values[j-1]) {
					t.Fatalf("%s: %v", d.ID, p)
				}
			}
		}
	}
	if catalog[16].AgeMaxMonths != 24 || catalog[17].AgeMaxMonths != 60 {
		t.Fatal("lost the PDF's girls/boys BMI discrepancy")
	}
}

func TestSAPOfficialPublishedCentiles(t *testing.T) {
	r := references(t)
	payload, err := os.ReadFile("data/sap/official-centiles.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Dataset             string    `json:"dataset"`
		X                   float64   `json:"x"`
		Percentiles         []float64 `json:"percentiles"`
		AllSevenPercentiles []float64 `json:"allSevenPercentiles"`
	}
	if err := json.Unmarshal(payload, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) != 48 {
		t.Fatalf("expected 48 published SAP knots, got %d", len(cases))
	}
	zs7 := []float64{-1.8807936081512509, -1.2815515655446004, -0.6744897501960817, 0, 0.6744897501960817, 1.2815515655446004, 1.8807936081512509}
	for _, c := range cases {
		p, ok := r.At(c.Dataset, c.X)
		if !ok {
			t.Fatal(c.Dataset, c.X)
		}
		// L in Arch Argent Pediatr 2009;107:126-133 is published to 2 decimal places.
		for i, z := range zs7 {
			if delta := math.Abs(p.Value(z) - c.AllSevenPercentiles[i]); delta > 0.017 {
				t.Errorf("%s x=%v idx=%d got %.4f SAP %.3f delta %.5f", c.Dataset, c.X, i, p.Value(z), c.AllSevenPercentiles[i], delta)
			}
		}
	}
}

func TestOfficialIndependentCentileWorkbooks(t *testing.T) {
	r := references(t)
	payload, err := os.ReadFile("data/official-centiles.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Dataset     string    `json:"dataset"`
		X           float64   `json:"x"`
		Percentiles []float64 `json:"percentiles"`
	}
	if err := json.Unmarshal(payload, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) < 90 {
		t.Fatal("insufficient independent WHO examples")
	}
	for _, c := range cases {
		p, ok := r.At(c.Dataset, c.X)
		if !ok {
			t.Fatal(c.Dataset, c.X)
		}
		for i, z := range centileZ {
			// Official expanded values are rounded to 0.001 units. Allow one
			// rounding unit plus floating-point/intermediate published precision.
			if delta := math.Abs(p.Value(z) - c.Percentiles[i]); delta > .0011 {
				t.Errorf("%s x=%v P%d got %.8f WHO %.3f delta %.8f", c.Dataset, c.X, []int{3, 15, 50, 85, 97}[i], p.Value(z), c.Percentiles[i], delta)
			}
			value := p.Value(z)
			e := p.Evaluate(value, true)
			if e == nil || e.Percentile == nil || math.Abs(*e.Percentile-float64([]int{3, 15, 50, 85, 97}[i])) > 1e-10 {
				t.Fatal("centile inversion", e)
			}
		}
	}
}

func TestAgeSexSelectionAndTransitions(t *testing.T) {
	for _, sex := range []string{"MALE", "FEMALE"} {
		for _, months := range []int{1, 6, 12, 23, 24, 25, 48, 60, 72, 120, 132, 180, 228, 240} {
			days := int(math.Floor(float64(months) * DaysPerMonth))
			selected := map[string]Definition{}
			for _, d := range Catalog() {
				if d.Applicable(sex, days) {
					if _, ok := selected[d.Indicator]; ok {
						t.Fatal("overlap", sex, months, d.Indicator)
					}
					selected[d.Indicator] = d
					if d.Sex != sex {
						t.Fatal("wrong sex")
					}
				}
			}
			want := 5
			if months >= 24 && months <= 60 && sex == "FEMALE" {
				want = 4
			}
			if months >= 72 && months <= 228 {
				want = 3
			}
			if months > 228 {
				want = 0
			}
			// 24 WHO months = 730.5 days. Exact integer day 730 is still length.
			if months == 24 {
				want = 5
			}
			if len(selected) != want {
				t.Errorf("%s %d months: %d want %d", sex, months, len(selected), want)
			}
		}
	}
	for _, test := range []struct {
		days           int
		indicator, ref string
	}{
		{730, "LENGTH", "WHO 2006"}, {731, "HEIGHT", "WHO 2006"}, {1856, "WEIGHT", "WHO 2006"}, {1857, "WEIGHT", "WHO 2007"}, {3652, "WEIGHT", "WHO 2007"}, {3653, "WEIGHT", "SAP 2013"}, {6939, "WEIGHT", "SAP 2013"},
	} {
		found := false
		for _, d := range Catalog() {
			if d.Applicable("MALE", test.days) && d.Indicator == test.indicator {
				found = true
				if d.Reference != test.ref {
					t.Fatal(test)
				}
			}
		}
		if !found {
			t.Fatal(test)
		}
	}
	for _, days := range []int{-1, 6940} {
		for _, d := range Catalog() {
			if d.Indicator == "WEIGHT" && d.Applicable("MALE", days) {
				t.Fatal("extrapolated age", days)
			}
		}
	}
	for _, d := range Catalog() {
		if d.Applicable("UNKNOWN", 10) || d.Applicable("", 10) {
			t.Fatal("sex assumed")
		}
	}
}

func TestLMSInterpolationExtremesAndDomain(t *testing.T) {
	r := references(t)
	a, _ := r.At("bfa07_girls", 61)
	b, _ := r.At("bfa07_girls", 62)
	p, ok := r.At("bfa07_girls", 61.5)
	if !ok || p.M != (a.M+b.M)/2 {
		t.Fatal("monthly interpolation", p)
	}
	for _, x := range []float64{60, 228.1, math.NaN(), math.Inf(1)} {
		if _, ok := r.At("bfa07_girls", x); ok {
			t.Fatal("extrapolation", x)
		}
	}
	for _, key := range []string{"wfa06_girls", "bfa07_boys", "wfl06_girls", "wfh06_boys"} {
		p := r.tables[key][0]
		for _, sign := range []float64{-1, 1} {
			v3, v2 := p.Value(sign*3), p.Value(sign*2)
			v4 := v3 + (v3 - v2)
			e := p.Evaluate(v4, true)
			if math.Abs(e.Z-sign*4) > 1e-10 || e.Percentile != nil || e.PercentileLimit == "" {
				t.Fatalf("restricted LMS %s: %+v", key, e)
			}
		}
	}
	if (LMS{L: 0, M: 10, S: .1}).Evaluate(10, false).Z != 0 {
		t.Fatal("L=0")
	}
}

func TestSameObservationPositionAndHistoricalAge(t *testing.T) {
	r := references(t)
	w, h := 10., 75.
	id := int64(7)
	o := Observation{Date: "2025-01-01", AgeDays: 365, Weight: &w, Height: &h, Mode: "STANDING", EncounterID: &id}
	d := Catalog()[12]
	p := r.Point(d, o)
	if p == nil || p.X != 75.7 || p.Value != 10 || p.AdjustmentCm != .7 || p.AgeDays != 365 || p.Date != o.Date {
		t.Fatal(p)
	}
	o.Mode = "UNKNOWN"
	p = r.Point(d, o)
	bmi := r.Point(Catalog()[16], o)
	if p == nil || p.X != h || p.Mode != "RECUMBENT" || p.AdjustmentCm != 0 || bmi == nil || bmi.Value != w/math.Pow(h/100, 2) || bmi.Evaluation == nil {
		t.Fatal("standard infant measurements were omitted or converted", p, bmi)
	}
	o.Mode = "RECUMBENT"
	o.Weight = nil
	if r.Point(d, o) != nil || r.Point(Catalog()[16], o) != nil {
		t.Fatal("missing weight invented")
	}
	charts := r.PatientCharts("FEMALE", 365, []Observation{{Date: "2025-01-01", AgeDays: 365, Weight: &w}, {Date: "2025-02-01", AgeDays: 396, Height: &h, Mode: "RECUMBENT"}})
	for _, c := range charts {
		if c.Definition.Indicator == "BMI" && len(c.Points) != 0 {
			t.Fatal("mixed consultations")
		}
	}
}

func TestDefaultMeasurementModeAndBMIAtAgeBoundaries(t *testing.T) {
	r := references(t)
	w, h := 12., 85.
	for _, days := range []int{0, 730, 731, 1856, 1857, 2000} {
		want := "STANDING"
		if days <= 730 {
			want = "RECUMBENT"
		}
		for _, mode := range []string{"", "UNKNOWN"} {
			o := Observation{AgeDays: days, Weight: &w, Height: &h, Mode: mode}
			found := false
			for _, d := range Catalog() {
				if d.Sex != "MALE" || d.Indicator != "BMI" || !d.Applicable("MALE", days) {
					continue
				}
				found = true
				p := r.Point(d, o)
				if p == nil || p.Mode != want || p.AdjustmentCm != 0 || p.Value != w/math.Pow(h/100, 2) || p.Evaluation == nil {
					t.Fatalf("day %d mode %q: %+v", days, mode, p)
				}
			}
			// The official school-age table starts at month 61; do not fill its gap.
			if days != 1857 && !found {
				t.Fatalf("missing BMI reference for day %d", days)
			}
		}
	}
	if ResolveMeasurementMode("STANDING", 100) != "STANDING" || ResolveMeasurementMode("RECUMBENT", 1000) != "RECUMBENT" || ResolveMeasurementMode("", -1) != "UNKNOWN" {
		t.Fatal("documented positions or invalid ages changed")
	}
}

func TestHistoricalBMIWithoutPositionPrompts(t *testing.T) {
	r := references(t)
	birth := time.Date(2023, 11, 1, 0, 0, 0, 0, time.UTC)
	observations := make([]Observation, 36)
	for month := range observations {
		day := birth.AddDate(0, month, 0)
		w, h := 3.5+float64(month)*.3, 50.+float64(month)*1.3
		observations[month] = Observation{Source: "ENCOUNTER", Date: day.Format("2006-01-02"), AgeDays: int(day.Sub(birth).Hours() / 24), Weight: &w, Height: &h}
	}
	for _, sex := range []string{"MALE", "FEMALE"} {
		want := 36
		if sex == "FEMALE" {
			want = 24 // This PDF's female BMI chart ends at two years.
		}
		found := false
		for _, chart := range r.PatientCharts(sex, 1070, observations) {
			if chart.Definition.Dataset != "bfa06_boys" && chart.Definition.Dataset != "bfa06_girls" {
				continue
			}
			found = true
			if len(chart.Points) != want || chart.Omitted != 0 {
				t.Fatalf("%s: %d points, %d omitted", sex, len(chart.Points), chart.Omitted)
			}
			for i, point := range chart.Points {
				o := observations[i]
				if point.Value != *o.Weight/math.Pow(*o.Height/100, 2) || point.Date != o.Date || point.Evaluation == nil || point.AdjustmentCm != 0 {
					t.Fatalf("%s observation %d: %+v", sex, i, point)
				}
			}
		}
		if !found {
			t.Fatal("missing historical BMI reference", sex)
		}
	}
}

func TestInvalidConvertedHeightNeverProducesBMI(t *testing.T) {
	r := references(t)
	w, h := 12., .5
	o := Observation{AgeDays: 731, Weight: &w, Height: &h, Mode: "RECUMBENT"}
	if r.Point(Catalog()[17], o) != nil {
		t.Fatal("negative converted height produced a BMI")
	}
	p := r.Point(Catalog()[5], o)
	if p == nil || p.Value != h || p.Evaluation != nil || p.Note == "" {
		t.Fatal("invalid height was evaluated or original measurement lost", p)
	}
	o.AgeDays = 2000
	h = 100
	if r.Point(Catalog()[19], o) != nil {
		t.Fatal("recumbent school-age height was silently converted")
	}
}

func TestAdolescentHeightCanBeEvaluatedAfterCorrectingPosition(t *testing.T) {
	r := references(t)
	height := 110.0
	definition := Catalog()[10]
	observation := Observation{AgeDays: 4912, Height: &height, Mode: "RECUMBENT"}
	recorded := r.Point(definition, observation)
	if recorded == nil || recorded.Evaluation != nil || recorded.Value != height {
		t.Fatalf("unsupported posture should preserve height without evaluating: %+v", recorded)
	}
	observation.Mode = "STANDING"
	corrected := r.Point(definition, observation)
	if corrected == nil || corrected.Evaluation == nil || corrected.Value != height || corrected.AdjustmentCm != 0 {
		t.Fatalf("standing posture should evaluate the original height: %+v", corrected)
	}
}

func TestSAPAdolescentWeightTrajectoryAndYoungerIsolation(t *testing.T) {
	r := references(t)
	w0, w5, w13 := 3.2, 18.5, 45.2
	obs := []Observation{
		{Source: "BIRTH", Date: "2013-01-01", AgeDays: 0, Weight: &w0},
		{Source: "ENCOUNTER", Date: "2018-01-01", AgeDays: 1826, Weight: &w5},
		{Source: "ENCOUNTER", Date: "2026-01-01", AgeDays: 4748, Weight: &w13},
	}
	// Adolescent (>10y) gets SAP 2013 applicable and plots entire 0-19y trajectory.
	teenCharts := r.PatientCharts("FEMALE", 4748, obs)
	var sapTeen *PatientChart
	for i := range teenCharts {
		if teenCharts[i].Definition.ID == "wfa_sap_girls" {
			sapTeen = &teenCharts[i]
		}
		if teenCharts[i].Definition.ID == "wfa06_girls" || teenCharts[i].Definition.ID == "wfa07_girls" {
			if teenCharts[i].Applicable {
				t.Fatalf("WHO weight should not be applicable past 10y: %s", teenCharts[i].Definition.ID)
			}
		}
	}
	if sapTeen == nil || !sapTeen.Applicable || len(sapTeen.Points) != 3 {
		t.Fatalf("expected SAP 0-19y weight chart with 3 longitudinal points, got %+v", sapTeen)
	}
	for _, pt := range sapTeen.Points {
		if pt.Evaluation == nil || pt.Evaluation.Percentile == nil {
			t.Fatalf("expected SAP LMS evaluation for point %+v", pt)
		}
	}
	// Younger child (<=10y) keeps SAP inactive and unpopulated so WHO 2006/2007 stays isolated.
	childCharts := r.PatientCharts("FEMALE", 1826, obs[:2])
	for _, ch := range childCharts {
		if ch.Definition.Reference == "SAP 2013" && (ch.Applicable || len(ch.Points) != 0) {
			t.Fatalf("expected SAP chart inactive for 5y child, got applicable=%v points=%d", ch.Applicable, len(ch.Points))
		}
	}
}
