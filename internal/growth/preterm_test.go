package growth

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"
)

type officialCentileTable struct {
	Rows []struct {
		X   int     `json:"x"`
		P3  float64 `json:"p3"`
		P10 float64 `json:"p10"`
		P50 float64 `json:"p50"`
		P90 float64 `json:"p90"`
		P97 float64 `json:"p97"`
	} `json:"rows"`
}

func TestPretermLoadCatalogAndCharts(t *testing.T) {
	refs, err := LoadPreterm()
	if err != nil {
		t.Fatalf("LoadPreterm() error = %v", err)
	}
	cat := PretermCatalog()
	if len(cat) != 18 {
		t.Fatalf("expected 18 preterm catalog entries, got %d", len(cat))
	}
	for _, d := range cat {
		chart := refs.Chart(d)
		if len(chart.Curves) == 0 {
			t.Fatalf("chart %s has no curve points", d.ID)
		}
		if len(chart.Provenance) == 0 {
			t.Fatalf("chart %s missing provenance", d.ID)
		}
		for _, pt := range chart.Curves {
			if len(pt.Values) != 5 {
				t.Fatalf("chart %s expected 5 centiles, got %d", d.ID, len(pt.Values))
			}
			if pt.X < d.X.Min || pt.X > d.X.Max {
				t.Fatalf("chart %s curve point x=%.4f outside axis bounds [%.1f, %.1f]", d.ID, pt.X, d.X.Min, d.X.Max)
			}
			for i, v := range pt.Values {
				if v < d.Y.Min || v > d.Y.Max {
					t.Fatalf("chart %s curve point x=%.4f p%d=%.4f outside y bounds [%.1f, %.1f]",
						d.ID, pt.X, pretermPercentiles[i], v, d.Y.Min, d.Y.Max)
				}
				if i > 0 && v <= pt.Values[i-1] {
					t.Fatalf("chart %s non-monotone centiles at x=%.3f: %v", d.ID, pt.X, pt.Values)
				}
			}
		}
	}
}

func TestPretermMatchesOfficialCentilesAndInverse(t *testing.T) {
	refs, err := LoadPreterm()
	if err != nil {
		t.Fatalf("LoadPreterm() error = %v", err)
	}
	payload, err := os.ReadFile(filepath.Join("data", "intergrowth", "official-centiles.json"))
	if err != nil {
		t.Fatalf("read official-centiles.json: %v", err)
	}
	var tables map[string]officialCentileTable
	if err := json.Unmarshal(payload, &tables); err != nil {
		t.Fatalf("unmarshal official-centiles.json: %v", err)
	}

	defs := map[string]Definition{}
	for _, d := range PretermCatalog() {
		defs[d.ID] = d
	}

	assertCentileClose := func(d Definition, totalDays int, idx int, expected, tol float64, label string) {
		t.Helper()
		got, ok := refs.ValueAt(d, totalDays, pretermCentileZ[idx])
		if !ok {
			t.Fatalf("%s (%s day=%d): ValueAt returned ok=false", label, d.ID, totalDays)
		}
		if math.Abs(got-expected) > tol {
			t.Fatalf("%s (%s day=%d p%d): got %.6f, official %.6f (diff %.6f > tol %.6f)",
				label, d.ID, totalDays, pretermPercentiles[idx], got, expected, math.Abs(got-expected), tol)
		}
		ev := refs.EvaluateValue(d, totalDays, got)
		if ev == nil || math.Abs(ev.Z-pretermCentileZ[idx]) > 1e-6 {
			t.Fatalf("%s (%s day=%d): inverse EvaluateValue Z mismatch: got %+v expected %.6f",
				label, d.ID, totalDays, ev, pretermCentileZ[idx])
		}
		if ev.Percentile == nil || math.Abs(*ev.Percentile-float64(pretermPercentiles[idx])) > 1e-4 {
			t.Fatalf("%s (%s day=%d): inverse Percentile mismatch: got %v expected %d",
				label, d.ID, totalDays, ev.Percentile, pretermPercentiles[idx])
		}
	}

	for _, metric := range []string{"weight", "length", "head"} {
		for _, sexKey := range []string{"boys", "girls"} {
			nbsKey := "nbs_" + metric + "_" + sexKey
			nbsTable, ok := tables[nbsKey]
			if !ok || len(nbsTable.Rows) != 133 {
				t.Fatalf("unexpected official table %s (rows=%d)", nbsKey, len(nbsTable.Rows))
			}
			lt33Def := defs["preterm_nbs_lt33_"+metric+"_"+sexKey]
			ge33Def := defs["preterm_nbs_ge33_"+metric+"_"+sexKey]
			tol := 0.015 // lengths/heads published at 0.1 cm or 0.01 kg, lengths in VPNS 0.05..0.15
			if metric != "weight" {
				tol = 0.06
			}
			for _, row := range nbsTable.Rows {
				d := lt33Def
				if row.X >= PretermSplitDays {
					d = ge33Def
				}
				official := []float64{row.P3, row.P10, row.P50, row.P90, row.P97}
				for i, exp := range official {
					assertCentileClose(d, row.X, i, exp, tol, nbsKey)
				}
			}

			pngKey := "png_" + metric + "_" + sexKey
			pngTable, ok := tables[pngKey]
			if !ok || len(pngTable.Rows) != 38 {
				t.Fatalf("unexpected official table %s (rows=%d)", pngKey, len(pngTable.Rows))
			}
			pngDef := defs["preterm_png_"+metric+"_"+sexKey]
			for _, row := range pngTable.Rows {
				official := []float64{row.P3, row.P10, row.P50, row.P90, row.P97}
				for i, exp := range official {
					assertCentileClose(pngDef, row.X*7, i, exp, tol, pngKey)
				}
			}
		}
	}
}

func TestPretermPatientChartsDomainsAndSeparation(t *testing.T) {
	refs, err := LoadPreterm()
	if err != nil {
		t.Fatalf("LoadPreterm() error = %v", err)
	}
	f := func(v float64) *float64 { return &v }

	// Case 1: Very preterm boy born at 29+3 GA (206 days), now 14 days old (PMA = 220 days = 31w3d).
	gaPreterm := 206
	obs := []Observation{
		{Source: "BIRTH", Date: "2026-01-01", AgeDays: 0, Weight: f(1.22), Height: f(38.0), Head: f(26.5)},
		{Source: "ENCOUNTER", Date: "2026-01-15", AgeDays: 14, Weight: f(1.45), Height: f(39.8), Head: f(27.9)},
	}
	charts := refs.PatientPretermCharts("MALE", &gaPreterm, 14, obs)
	if len(charts) != 9 {
		t.Fatalf("expected 9 male preterm charts, got %d", len(charts))
	}
	byID := map[string]PatientChart{}
	for _, c := range charts {
		byID[c.Definition.ID] = c
	}
	lt33W := byID["preterm_nbs_lt33_weight_boys"]
	if !lt33W.Applicable || len(lt33W.Points) != 1 || lt33W.Points[0].Source != "BIRTH" {
		t.Fatalf("expected 1 BIRTH point on <33w weight chart, got applicable=%v pts=%+v", lt33W.Applicable, lt33W.Points)
	}
	ge33W := byID["preterm_nbs_ge33_weight_boys"]
	if ge33W.Applicable || len(ge33W.Points) != 0 {
		t.Fatalf("expected >=33w chart inapplicable and empty for 29+3w baby, got applicable=%v pts=%d", ge33W.Applicable, len(ge33W.Points))
	}
	pngW := byID["preterm_png_weight_boys"]
	if !pngW.Applicable || len(pngW.Points) != 1 || pngW.Points[0].Source != "ENCOUNTER" {
		t.Fatalf("expected 1 ENCOUNTER point on postnatal weight chart (never BIRTH), got applicable=%v pts=%+v", pngW.Applicable, pngW.Points)
	}

	// Case 2: Term baby born at 38+0 GA (266 days), now 30 days old -> birth chart >=33w applies, postnatal preterm DOES NOT apply.
	gaTerm := 266
	termCharts := refs.PatientPretermCharts("FEMALE", &gaTerm, 30, obs)
	for _, c := range termCharts {
		switch {
		case c.Definition.ID == "preterm_nbs_ge33_weight_girls":
			if !c.Applicable || len(c.Points) != 1 {
				t.Fatalf("expected >=33w female birth chart applicable with 1 point, got %v / %d", c.Applicable, len(c.Points))
			}
		case c.Definition.ID[:11] == "preterm_png":
			if c.Applicable || len(c.Points) != 0 {
				t.Fatalf("expected term newborn to have no applicable postnatal preterm chart (%s)", c.Definition.ID)
			}
		}
	}

	// Case 3: Undocumented GA (nil) -> no chart applicable and no points plotted.
	nilCharts := refs.PatientPretermCharts("MALE", nil, 30, obs)
	for _, c := range nilCharts {
		if c.Applicable || len(c.Points) != 0 {
			t.Fatalf("expected chart %s inapplicable when GA is nil", c.Definition.ID)
		}
	}
}

func TestPretermPostnatalUnderTwoYearsAndEncounterFollowUp(t *testing.T) {
	mapFS := fstest.MapFS{}
	entries, err := fs.ReadDir(pretermFiles, "data/intergrowth")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		p := "data/intergrowth/" + entry.Name()
		b, err := fs.ReadFile(pretermFiles, p)
		if err != nil {
			t.Fatal(err)
		}
		mapFS[p] = &fstest.MapFile{Data: bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))}
	}
	refs, err := loadPretermReferences(mapFS)
	if err != nil {
		t.Fatalf("loadPretermReferences: %v", err)
	}
	f := func(v float64) *float64 { return &v }

	// Extreme preterm (25+0 sem = 175d) at 3 days old (PMA 25+3) and at 14 months (425d <= 730d) stays applicable;
	// after 2 years (800d > 730d) becomes historical-only.
	ga25 := 175
	earlyCharts := refs.PatientPretermCharts("FEMALE", &ga25, 3, nil)
	for _, c := range earlyCharts {
		if c.Definition.ID == "preterm_png_weight_girls" && !c.Applicable {
			t.Fatal("expected postnatal follow-up chart applicable for 25w preterm at 3 days old (<2 years)")
		}
	}

	ga32 := 224 // 32+0 sem
	followObs := []Observation{
		{Source: "BIRTH", Date: "2026-01-01", AgeDays: 0, Weight: f(1.65), Height: f(41.5), Head: f(29.0)},
		{Source: "ENCOUNTER", Date: "2026-01-15", AgeDays: 14, Weight: f(1.95), Height: f(43.0), Head: f(30.4)},
		{Source: "ENCOUNTER", Date: "2026-02-15", AgeDays: 45, Weight: f(2.85), Height: f(48.0), Head: f(33.5)},
	}
	underTwo := refs.PatientPretermCharts("MALE", &ga32, 425, followObs)
	for _, c := range underTwo {
		if c.Definition.ID == "preterm_png_weight_boys" {
			if !c.Applicable || len(c.Points) != 2 {
				t.Fatalf("expected 2 encounter follow-up points and applicable=true under 2 years, got applicable=%v pts=%d", c.Applicable, len(c.Points))
			}
		}
	}
	overTwo := refs.PatientPretermCharts("MALE", &ga32, 800, followObs)
	for _, c := range overTwo {
		if c.Definition.ID == "preterm_png_weight_boys" {
			if c.Applicable || len(c.Points) != 2 {
				t.Fatalf("expected applicable=false and 2 historical points over 2 years, got applicable=%v pts=%d", c.Applicable, len(c.Points))
			}
		}
	}
}
