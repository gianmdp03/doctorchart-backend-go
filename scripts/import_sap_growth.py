"""Build the embedded SAP (Libro Verde 2013) weight-for-age 0-19y LMS tables.

Scientific sources:
- Sociedad Argentina de Pediatría (SAP), Comité Nacional de Crecimiento y Desarrollo.
  Guía para la evaluación del crecimiento físico («Libro Verde»), 3.ª ed., 2013:
  Gráfico N.º 7 (Niñas, Peso Nacimiento - 19 años, pág. 42 / PDF pág. 37),
  Gráfico N.º 31 (Niños, Peso Nacimiento - 19 años, pág. 66 / PDF pág. 61),
  y Tablas 2a / 2b (págs. 88-93).
- Lejarraga H, Orfila J. Estándares de peso y estatura para niñas y niños argentinos
  desde el nacimiento hasta la madurez. Arch Argent Pediatr 1987;85:209-222.
- Lejarraga H, del Pino M, Fano V, Caino S, Cole TJ. Referencias de peso y estatura
  desde el nacimiento hasta la madurez para niñas y niños argentinos: Incorporación
  de datos de la OMS de 0 a 2 años, recálculo de percentilos para obtención de
  valores LMS. Arch Argent Pediatr 2009;107(2):126-133 (Tablas 3 y 4).
"""
import csv
import hashlib
import json
import math
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1] / 'internal' / 'growth' / 'data' / 'sap'
PDF_URL = 'https://www.scielo.org.ar/pdf/aap/v107n2/v107n2a05.pdf'
PINNED_PDF_SHA256 = '55bfd36621f1b8473525b2b4c646c27f2c3c88db314d163fd456ea5f4c1c44d9'

# Verbatim published knots from Arch Argent Pediatr 2009;107(2):126-133, p. 131:
# (age_years, P3, P10, P25, P50_M, P75, P90, P97, S, L)
BOYS_KNOTS = (
    (0.0,  2.533, 2.765, 3.014, 3.312, 3.630, 3.936, 4.256, 0.13770,  0.25),
    (0.25, 5.049, 5.445, 5.871, 6.377, 6.916, 7.434, 7.974, 0.12142,  0.19),
    (0.5,  6.410, 6.866, 7.357, 7.937, 8.556, 9.149, 9.768, 0.11195,  0.14),
    (0.75, 7.258, 7.753, 8.286, 8.917, 9.590, 10.236, 10.911, 0.10836, 0.09),
    (1.0,  7.855, 8.387, 8.960, 9.639, 10.367, 11.065, 11.797, 0.10812, 0.06),
    (1.5,  8.873, 9.485, 10.147, 10.936, 11.785, 12.604, 13.467, 0.11091, 0.02),
    (2.0,  9.826, 10.518, 11.270, 12.171, 13.145, 14.090, 15.090, 0.11406, -0.02),
    (3.0,  11.726, 12.578, 13.513, 14.644, 15.882, 17.096, 18.397, 0.11971, -0.12),
    (4.0,  13.259, 14.261, 15.369, 16.724, 18.223, 19.712, 21.325, 0.12625, -0.19),
    (5.0,  14.635, 15.787, 17.072, 18.658, 20.433, 22.215, 24.170, 0.13318, -0.25),
    (6.0,  16.109, 17.423, 18.903, 20.749, 22.843, 24.974, 27.344, 0.14031, -0.33),
    (7.0,  17.777, 19.259, 20.947, 23.080, 25.537, 28.079, 30.958, 0.14680, -0.42),
    (8.0,  19.653, 21.320, 23.238, 25.691, 28.559, 31.577, 35.056, 0.15272, -0.51),
    (9.0,  21.699, 23.585, 25.770, 28.592, 31.928, 35.481, 39.634, 0.15865, -0.56),
    (10.0, 23.755, 25.910, 28.418, 31.674, 35.547, 39.698, 44.583, 0.16571, -0.55),
    (11.0, 25.822, 28.325, 31.243, 35.036, 39.548, 44.381, 50.057, 0.17455, -0.47),
    (12.0, 28.168, 31.149, 34.614, 39.092, 44.375, 49.973, 56.460, 0.18405, -0.33),
    (13.0, 31.201, 34.820, 38.980, 44.276, 50.403, 56.750, 63.919, 0.19051, -0.13),
    (14.0, 35.194, 39.513, 44.389, 50.460, 57.297, 64.178, 71.718, 0.18921,  0.07),
    (15.0, 39.853, 44.668, 49.997, 56.487, 63.616, 70.616, 78.101, 0.17854,  0.22),
    (16.0, 44.013, 48.934, 54.309, 60.760, 67.740, 74.496, 81.623, 0.16377,  0.29),
    (17.0, 47.013, 51.834, 57.059, 63.286, 69.973, 76.401, 83.140, 0.15119,  0.30),
    (18.0, 48.880, 53.622, 58.737, 64.802, 71.282, 77.482, 83.954, 0.14345,  0.32),
    (19.0, 50.127, 54.840, 59.903, 65.878, 72.232, 78.284, 84.576, 0.13869,  0.34),
)

GIRLS_KNOTS = (
    (0.0,  2.441, 2.664, 2.906, 3.196, 3.507, 3.807, 4.122, 0.13917,  0.21),
    (0.25, 4.576, 4.950, 5.357, 5.847, 6.377, 6.893, 7.440, 0.12920,  0.07),
    (0.5,  5.794, 6.234, 6.717, 7.299, 7.934, 8.556, 9.219, 0.12349, -0.05),
    (0.75, 6.575, 7.058, 7.590, 8.235, 8.943, 9.640, 10.389, 0.12158, -0.14),
    (1.0,  7.150, 7.670, 8.244, 8.943, 9.715, 10.479, 11.305, 0.12169, -0.20),
    (1.5,  8.171, 8.765, 9.423, 10.229, 11.124, 12.017, 12.988, 0.12304, -0.27),
    (2.0,  9.181, 9.847, 10.586, 11.494, 12.505, 13.514, 14.615, 0.12343, -0.29),
    (3.0,  11.370, 12.170, 13.059, 14.152, 15.371, 16.592, 17.927, 0.12080, -0.34),
    (4.0,  13.173, 14.071, 15.076, 16.322, 17.728, 19.152, 20.732, 0.12007, -0.48),
    (5.0,  14.486, 15.494, 16.637, 18.076, 19.727, 21.433, 23.363, 0.12616, -0.62),
    (6.0,  15.838, 17.010, 18.355, 20.073, 22.081, 24.198, 26.646, 0.13685, -0.69),
    (7.0,  17.390, 18.781, 20.393, 22.475, 24.940, 27.574, 30.667, 0.14898, -0.68),
    (8.0,  19.109, 20.766, 22.694, 25.200, 28.186, 31.397, 35.189, 0.16042, -0.62),
    (9.0,  20.981, 22.930, 25.202, 28.160, 31.687, 35.477, 39.948, 0.16951, -0.54),
    (10.0, 23.129, 25.407, 28.064, 31.517, 35.625, 40.025, 45.188, 0.17668, -0.46),
    (11.0, 25.886, 28.536, 31.623, 35.624, 40.365, 45.416, 51.306, 0.18080, -0.39),
    (12.0, 29.527, 32.534, 36.023, 40.524, 45.827, 51.442, 57.944, 0.17834, -0.36),
    (13.0, 33.641, 36.830, 40.514, 45.248, 50.803, 56.665, 63.433, 0.16765, -0.41),
    (14.0, 37.446, 40.608, 44.253, 48.935, 54.433, 60.247, 66.989, 0.15331, -0.55),
    (15.0, 40.220, 43.264, 46.778, 51.300, 56.634, 62.314, 68.959, 0.14152, -0.73),
    (16.0, 41.777, 44.712, 48.110, 52.504, 57.724, 63.334, 69.976, 0.13476, -0.89),
    (17.0, 42.545, 45.416, 48.750, 53.085, 58.271, 63.896, 70.632, 0.13189, -1.01),
    (18.0, 42.924, 45.761, 49.068, 53.383, 58.576, 64.248, 71.103, 0.13089, -1.09),
    (19.0, 43.125, 45.941, 49.230, 53.538, 58.747, 64.471, 71.443, 0.13056, -1.15),
)

ZS_7 = (
    -1.8807936081512509,
    -1.2815515655446004,
    -0.6744897501960817,
    0.0,
    0.6744897501960817,
    1.2815515655446004,
    1.8807936081512509,
)


def lms_value(L: float, M: float, S: float, z: float) -> float:
    if L == 0.0:
        return M * math.exp(S * z)
    return M * ((1.0 + L * S * z) ** (1.0 / L))


def pchip(xs: list[float], ys: list[float]):
    """Fritsch-Carlson monotone piecewise cubic Hermite interpolant."""
    n = len(xs) - 1
    h = [xs[i + 1] - xs[i] for i in range(n)]
    delta = [(ys[i + 1] - ys[i]) / h[i] for i in range(n)]
    m = [0.0] * (n + 1)
    m[0] = ((2 * h[0] + h[1]) * delta[0] - h[0] * delta[1]) / (h[0] + h[1])
    if m[0] * delta[0] <= 0:
        m[0] = 0.0
    elif (delta[0] * delta[1] <= 0) and (abs(m[0]) > abs(3 * delta[0])):
        m[0] = 3 * delta[0]
    m[n] = ((2 * h[n - 1] + h[n - 2]) * delta[n - 1] - h[n - 1] * delta[n - 2]) / (h[n - 1] + h[n - 2])
    if m[n] * delta[n - 1] <= 0:
        m[n] = 0.0
    elif (delta[n - 1] * delta[n - 2] <= 0) and (abs(m[n]) > abs(3 * delta[n - 1])):
        m[n] = 3 * delta[n - 1]
    for i in range(1, n):
        if delta[i - 1] * delta[i] <= 0:
            m[i] = 0.0
        else:
            w1 = 2 * h[i] + h[i - 1]
            w2 = h[i] + 2 * h[i - 1]
            m[i] = (w1 + w2) / (w1 / delta[i - 1] + w2 / delta[i])

    def eval_at(x: float) -> float:
        if x <= xs[0]:
            return ys[0]
        if x >= xs[-1]:
            return ys[-1]
        i = 0
        while i < n - 1 and x >= xs[i + 1]:
            i += 1
        t = (x - xs[i]) / h[i]
        t2, t3 = t * t, t * t * t
        return (
            (2 * t3 - 3 * t2 + 1) * ys[i]
            + (t3 - 2 * t2 + t) * h[i] * m[i]
            + (-2 * t3 + 3 * t2) * ys[i + 1]
            + (t3 - t2) * h[i] * m[i + 1]
        )

    return eval_at


def main() -> None:
    originals = ROOT / 'originals'
    originals.mkdir(parents=True, exist_ok=True)
    pdf_path = originals / 'sap_lejarraga_2009_lms.pdf'
    if not pdf_path.exists():
        raise FileNotFoundError(f'Missing pinned original PDF at {pdf_path}')
    pdf_sha = hashlib.sha256(pdf_path.read_bytes()).hexdigest()
    if pdf_sha != PINNED_PDF_SHA256:
        raise ValueError(f'SAP PDF SHA-256 mismatch: {pdf_sha}')

    manifest = {}
    centile_fixtures = []

    specs = (
        ('wfa_sap_girls', GIRLS_KNOTS, 'Tabla 4', 7, 37, 42),
        ('wfa_sap_boys', BOYS_KNOTS, 'Tabla 3', 31, 61, 66),
    )

    for key, knots, table_name, chart_no, pdf_page, book_page in specs:
        xs = [round(r[0] * 12) for r in knots]
        for idx, r in enumerate(knots):
            age_y, p3, p10, p25, med, p75, p90, p97, s_val, l_val = r
            targets = (p3, p10, p25, med, p75, p90, p97)
            for z, target in zip(ZS_7, targets):
                got = lms_value(l_val, med, s_val, z)
                if abs(got - target) > 0.017:
                    raise ValueError(f'{key} age {age_y}: LMS mismatch got {got} vs {target}')
            centile_fixtures.append(
                {
                    'dataset': key,
                    'x': xs[idx],
                    'percentiles': [p3, p10, p50 := med, p90, p97],
                    'allSevenPercentiles': list(targets),
                }
            )

        sp_l = pchip(xs, [r[9] for r in knots])
        sp_m = pchip(xs, [r[4] for r in knots])
        sp_s = pchip(xs, [r[8] for r in knots])

        csv_path = ROOT / f'{key}.csv'
        prev_curves = None
        with csv_path.open('w', newline='', encoding='utf-8') as f:
            writer = csv.writer(f, lineterminator='\n')
            writer.writerow(('x', 'l', 'm', 's'))
            for month in range(0, 229):
                l_v = round(sp_l(month), 6)
                m_v = round(sp_m(month), 6)
                s_v = round(sp_s(month), 6)
                if m_v <= 0 or s_v <= 0:
                    raise ValueError(f'{key} month {month}: invalid M/S')
                curves = [lms_value(l_v, m_v, s_v, z) for z in (ZS_7[0], ZS_7[1], ZS_7[3], ZS_7[5], ZS_7[6])]
                if any(curves[i] >= curves[i + 1] for i in range(4)):
                    raise ValueError(f'{key} month {month}: non-ordered percentiles')
                if prev_curves is not None and any(curves[i] < prev_curves[i] - 1e-9 for i in range(5)):
                    raise ValueError(f'{key} month {month}: non-monotone percentile curve')
                prev_curves = curves
                writer.writerow((month, f'{l_v:g}', f'{m_v:g}', f'{s_v:g}'))

        norm_sha = hashlib.sha256(csv_path.read_bytes()).hexdigest()
        manifest[key] = {
            'publisher': 'Sociedad Argentina de Pediatría (SAP) · Comité Nacional de Crecimiento y Desarrollo',
            'book': 'Guía para la evaluación del crecimiento físico («Libro Verde»), 3.ª ed., 2013',
            'bookChartNumber': chart_no,
            'bookPage': book_page,
            'bookPdfPage': pdf_page,
            'originalStandard': 'Lejarraga H, Orfila J. Arch Argent Pediatr 1987;85:209-222',
            'lmsPaper': 'Lejarraga H, del Pino M, Fano V, Caino S, Cole TJ. Arch Argent Pediatr 2009;107(2):126-133',
            'lmsSource': {
                'url': PDF_URL,
                'sha256': pdf_sha,
                'file': 'originals/sap_lejarraga_2009_lms.pdf',
                'table': table_name,
                'knots': len(knots),
                'coordinate': 'Month',
                'rows': 229,
                'version': 'SAP 2013',
                'retrieved': '2026-12-02',
            },
            'normalizedSha256': norm_sha,
        }
        print(f'{key}: 229 monthly rows, sha256={norm_sha}')

    (ROOT / 'manifest.json').write_text(json.dumps(manifest, indent=2, ensure_ascii=False) + '\n', encoding='utf-8')
    (ROOT / 'official-centiles.json').write_text(
        json.dumps(centile_fixtures, indent=2, ensure_ascii=False) + '\n', encoding='utf-8'
    )


if __name__ == '__main__':
    main()
