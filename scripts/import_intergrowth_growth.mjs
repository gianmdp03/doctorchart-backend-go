import { createHash } from 'node:crypto';
import { existsSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { inflateRawSync } from 'node:zlib';

const __dirname = dirname(fileURLToPath(import.meta.url));
const ROOT = resolve(__dirname, '..');
const DATA_DIR = join(ROOT, 'internal', 'growth', 'data', 'intergrowth');
const ORIGINALS_DIR = join(DATA_DIR, 'originals');

const BASE_URL = 'https://raw.githubusercontent.com/ropensci/gigs/main/data-raw/tables';

const XLSX_SOURCES = [
  {
    key: 'nbs_weight',
    file: 'newborn_bw_params.xlsx',
    url: `${BASE_URL}/ig_nbs/Newborn%20standards%20parameters%20(BW).xlsx`,
    paper: 'Villar et al. Lancet 2014;384:857-68',
  },
  {
    key: 'nbs_length',
    file: 'newborn_bl_params.xlsx',
    url: `${BASE_URL}/ig_nbs/Newborn%20standards%20parameters%20(BL).xlsx`,
    paper: 'Villar et al. Lancet 2014;384:857-68',
  },
  {
    key: 'nbs_head',
    file: 'newborn_hc_params.xlsx',
    url: `${BASE_URL}/ig_nbs/Newborn%20standards%20parameters%20(HC).xlsx`,
    paper: 'Villar et al. Lancet 2014;384:857-68',
  },
];

const CENTILE_SOURCES = [
  ...['weight', 'len', 'hc'].flatMap((ind) =>
    ['male', 'female'].map((sex) => ({
      dataset: `nbs_${ind === 'len' ? 'length' : ind === 'hc' ? 'head' : 'weight'}_${sex === 'male' ? 'boys' : 'girls'}`,
      kind: 'nbs',
      file: `ig_nbs_${ind}_${sex}_percentiles.csv`,
      url: `${BASE_URL}/ig_nbs/ig_nbs_${ind}_${sex}_percentiles.csv`,
    })),
  ),
  ...['weight', 'len', 'hc'].flatMap((ind) =>
    ['male', 'female'].map((sex) => ({
      dataset: `png_${ind === 'len' ? 'length' : ind === 'hc' ? 'head' : 'weight'}_${sex === 'male' ? 'boys' : 'girls'}`,
      kind: 'png',
      file: `ig_png_${ind}_${sex}_percentiles.csv`,
      url: `${BASE_URL}/ig_png/ig_png_${ind}_${sex}_percentiles.csv`,
    })),
  ),
];

function sha256(buf) {
  return createHash('sha256').update(buf).digest('hex');
}

function unzipEntries(buf) {
  // Locate End of Central Directory (0x06054b50)
  let eocd = -1;
  for (let i = buf.length - 22; i >= Math.max(0, buf.length - 65557); i--) {
    if (buf.readUInt32LE(i) === 0x06054b50) {
      eocd = i;
      break;
    }
  }
  if (eocd < 0) throw new Error('Invalid XLSX/ZIP: missing EOCD');
  const cdOffset = buf.readUInt32LE(eocd + 16);
  const totalEntries = buf.readUInt16LE(eocd + 10);
  const entries = new Map();
  let pos = cdOffset;
  for (let i = 0; i < totalEntries; i++) {
    if (buf.readUInt32LE(pos) !== 0x02014b50) throw new Error('Invalid central directory header');
    const method = buf.readUInt16LE(pos + 10);
    const compSize = buf.readUInt32LE(pos + 20);
    const nameLen = buf.readUInt16LE(pos + 28);
    const extraLen = buf.readUInt16LE(pos + 30);
    const commentLen = buf.readUInt16LE(pos + 32);
    const localHeaderOffset = buf.readUInt32LE(pos + 42);
    const name = buf.toString('utf8', pos + 46, pos + 46 + nameLen);
    pos += 46 + nameLen + extraLen + commentLen;

    const lNameLen = buf.readUInt16LE(localHeaderOffset + 26);
    const lExtraLen = buf.readUInt16LE(localHeaderOffset + 28);
    const dataStart = localHeaderOffset + 30 + lNameLen + lExtraLen;
    const raw = buf.subarray(dataStart, dataStart + compSize);
    const data = method === 0 ? Buffer.from(raw) : method === 8 ? inflateRawSync(raw) : null;
    if (!data) throw new Error(`Unsupported compression method ${method} for ${name}`);
    entries.set(name, data);
  }
  return entries;
}

function decodeXmlEntities(str) {
  return str
    .replace(/&amp;/g, '&')
    .replace(/&lt;/g, '<')
    .replace(/&gt;/g, '>')
    .replace(/&quot;/g, '"')
    .replace(/&apos;/g, "'");
}

function parseSharedStrings(xml) {
  if (!xml) return [];
  const strings = [];
  const siRegex = /<si\b[^>]*>([\s\S]*?)<\/si>/g;
  let match;
  while ((match = siRegex.exec(xml)) !== null) {
    const parts = [];
    const tRegex = /<t\b[^>]*>([\s\S]*?)<\/t>/g;
    let tMatch;
    while ((tMatch = tRegex.exec(match[1])) !== null) {
      parts.push(decodeXmlEntities(tMatch[1]));
    }
    strings.push(parts.join(''));
  }
  return strings;
}

function colIndexFromRef(ref) {
  const letters = ref.replace(/[0-9]/g, '');
  let idx = 0;
  for (let i = 0; i < letters.length; i++) {
    idx = idx * 26 + (letters.charCodeAt(i) - 64);
  }
  return idx - 1;
}

function parseSheetRows(sheetXml, sharedStrings) {
  const rows = [];
  const rowRegex = /<row\b[^>]*>([\s\S]*?)<\/row>/g;
  let rMatch;
  while ((rMatch = rowRegex.exec(sheetXml)) !== null) {
    const cells = [];
    const cellRegex = /<c\b([^>]*)>([\s\S]*?)<\/c>/g;
    let cMatch;
    while ((cMatch = cellRegex.exec(rMatch[1])) !== null) {
      const attrs = cMatch[1];
      const body = cMatch[2];
      const refMatch = attrs.match(/\br="([A-Z]+\d+)"/);
      const typeMatch = attrs.match(/\bt="([^"]+)"/);
      const valMatch = body.match(/<v>([\s\S]*?)<\/v>/);
      if (!refMatch || !valMatch) continue;
      const col = colIndexFromRef(refMatch[1]);
      let value = valMatch[1];
      if (typeMatch && typeMatch[1] === 's') {
        value = sharedStrings[Number(value)] ?? '';
      }
      cells[col] = value;
    }
    if (cells.length > 0) rows.push(cells);
  }
  return rows;
}

function parseParamsWorkbook(buf) {
  const entries = unzipEntries(buf);
  const shared = parseSharedStrings(entries.get('xl/sharedStrings.xml')?.toString('utf8'));
  const sheetXml = entries.get('xl/worksheets/sheet2.xml')?.toString('utf8');
  if (!sheetXml) throw new Error('Missing sheet2.xml in INTERGROWTH workbook');
  const rows = parseSheetRows(sheetXml, shared);
  const header = rows[0].map((v) => String(v ?? '').trim());
  const idx = {
    sex: header.indexOf('sex'),
    ga: header.indexOf('GA'),
    mu: header.indexOf('mu'),
    sigma: header.indexOf('sigma'),
    nu: header.indexOf('nu'),
    tau: header.indexOf('tau'),
  };
  for (const [k, v] of Object.entries(idx)) {
    if (v < 0) throw new Error(`Missing column ${k} in header ${header.join(',')}`);
  }
  const bySex = { boys: [], girls: [] };
  for (const row of rows.slice(1)) {
    const sex = String(row[idx.sex] ?? '').trim();
    const ga = Number(row[idx.ga]);
    const mu = Number(row[idx.mu]);
    const sigma = Number(row[idx.sigma]);
    const nu = Number(row[idx.nu]);
    const tau = Number(row[idx.tau]);
    if (!Number.isInteger(ga) || ga < 231 || ga > 300) {
      throw new Error(`Unexpected GA day ${row[idx.ga]}`);
    }
    if (![mu, sigma, nu, tau].every(Number.isFinite) || sigma <= 0 || nu <= 0 || tau <= 0) {
      throw new Error(`Invalid ST3 parameters at GA ${ga}`);
    }
    const target = sex === 'Male' ? bySex.boys : sex === 'Female' ? bySex.girls : null;
    if (!target) throw new Error(`Unexpected sex ${sex}`);
    target.push({ ga, mu, sigma, nu, tau });
  }
  for (const k of ['boys', 'girls']) {
    bySex[k].sort((a, b) => a.ga - b.ga);
    if (bySex[k].length !== 70 || bySex[k][0].ga !== 231 || bySex[k][69].ga !== 300) {
      throw new Error(`Expected 70 daily rows (231..300) for ${k}, got ${bySex[k].length}`);
    }
  }
  return bySex;
}

async function fetchOrRead(filePath, url, download) {
  if (download) {
    const res = await fetch(url);
    if (!res.ok) throw new Error(`HTTP ${res.status} fetching ${url}`);
    const buf = Buffer.from(await res.arrayBuffer());
    writeFileSync(filePath, buf);
    return buf;
  }
  if (!existsSync(filePath)) {
    throw new Error(`Missing original file ${filePath}; run with --download`);
  }
  return readFileSync(filePath);
}

async function main() {
  const download = process.argv.includes('--download');
  mkdirSync(ORIGINALS_DIR, { recursive: true });

  const manifest = {};
  for (const src of XLSX_SOURCES) {
    const filePath = join(ORIGINALS_DIR, src.file);
    const buf = await fetchOrRead(filePath, src.url, download);
    const origHash = sha256(buf);
    const parsed = parseParamsWorkbook(buf);
    for (const sex of ['boys', 'girls']) {
      const key = `${src.key}_${sex}`;
      const lines = ['ga_days,mu,sigma,nu,tau'];
      for (const row of parsed[sex]) {
        lines.push(`${row.ga},${row.mu},${row.sigma},${row.nu},${row.tau}`);
      }
      const csvContent = lines.join('\n') + '\n';
      const csvPath = join(DATA_DIR, `${key}.csv`);
      writeFileSync(csvPath, csvContent, 'utf8');
      manifest[key] = {
        url: src.url,
        paper: src.paper,
        originalFile: `internal/growth/data/intergrowth/originals/${src.file}`,
        originalSha256: origHash,
        normalizedSha256: sha256(Buffer.from(csvContent, 'utf8')),
        rows: parsed[sex].length,
        gaDaysMin: 231,
        gaDaysMax: 300,
      };
    }
  }

  const officialCentiles = {};
  for (const src of CENTILE_SOURCES) {
    const filePath = join(ORIGINALS_DIR, src.file);
    const buf = await fetchOrRead(filePath, src.url, download);
    const text = buf.toString('utf8').replace(/^\uFEFF/, '').trim();
    const lines = text.split(/\r?\n/);
    const rows = [];
    for (const line of lines) {
      const parts = line.trim().split(/\s+/);
      if (parts.length !== 8) {
        throw new Error(`Unexpected columns in ${src.file}: ${line}`);
      }
      let x;
      if (src.kind === 'nbs') {
        const [w, d] = parts[0].split('+').map(Number);
        x = w * 7 + d;
      } else {
        x = Number(parts[0]);
      }
      // Columns in ropensci/gigs tables: x, P03, P05, P10, P50, P90, P95, P97
      rows.push({
        x,
        p3: Number(parts[1]),
        p10: Number(parts[3]),
        p50: Number(parts[4]),
        p90: Number(parts[5]),
        p97: Number(parts[7]),
      });
    }
    officialCentiles[src.dataset] = {
      url: src.url,
      sha256: sha256(buf),
      rows,
    };
  }

  writeFileSync(join(DATA_DIR, 'manifest.json'), JSON.stringify(manifest, null, 2) + '\n', 'utf8');
  writeFileSync(join(DATA_DIR, 'official-centiles.json'), JSON.stringify(officialCentiles, null, 2) + '\n', 'utf8');
  console.log(`Imported ${Object.keys(manifest).length} ST3 tables and ${Object.keys(officialCentiles).length} official centile verification tables.`);
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
