# DoctorChart Backend

![Go](https://img.shields.io/badge/Go-1.27-00ADD8?style=flat-square&logo=go&logoColor=white)
![PostgreSQL](https://img.shields.io/badge/PostgreSQL-17%2F18_RLS-4169E1?style=flat-square&logo=postgresql&logoColor=white)
![Storage](https://img.shields.io/badge/Storage-Local_%7C_S3%2FR2-F38020?style=flat-square)
![Docker](https://img.shields.io/badge/Docker-Ready-2496ED?style=flat-square&logo=docker&logoColor=white)

> **Go 1.27 backend** for **DoctorChart** — a production electronic health records (EHR) API featuring PostgreSQL Row-Level Security (RLS), specialty-isolated clinical records, UTF-8 PDF generation, WHO pediatric growth charts, private medical study storage, and clinic scheduling.

## Overview

Built with Go's standard `net/http`, explicit dependency wiring, `pgxpool`, parameterized SQL, transactions, and optimistic locking. Data isolation is enforced at the **database level via PostgreSQL RLS policies** and restricted runtime roles (`doctorchart_app`, `doctorchart_media`), guaranteeing tenant and specialty boundaries even if an application query misses a filter.

## Key Capabilities

- **PostgreSQL RLS & Role Separation:** Dedicated `init-db` command provisions 55 tables, 70 foreign keys, catalogs, and metadata atomically under advisory lock `(17209, 3)`. Runtime logins carry no admin privileges.
- **Clinical Integrity:** Workspace-level quota serialization, patient-locked encounter writes, and partial unique index `clinical_encounters_one_first_visit`.
- **WHO Pediatric Growth Charts:** 20 LMS-backed growth curves served via dedicated endpoints ([`docs/growth-charts.md`](docs/growth-charts.md)).
- **Clinical PDF Documents:** UTF-8 font support, `private, no-store` cache headers, and strict `422 PDF_UNSUPPORTED_CHARACTER` rejection for unrepresentable glyphs.
- **Private Study Storage:** Supports isolated local storage (`0700`/`0600`) or S3-compatible buckets (Cloudflare R2). Delegates JPEG/PNG/WebP optimization to the shared explicit-profile image converter microservice with strict validation.
- **Billing & Gateway Trust:** Requires authenticated gateway headers and validates active plan access before serving clinical routes.
- **Scheduling & Secretaries:** Clinic schedules, appointments, booking publication, and staff workflows.

## Getting Started

Requires **Go 1.27.4+** and a dedicated **PostgreSQL 17 or 18** database.

```bash
# 1. Initialize database schema using owner credentials
DATABASE_URL="postgresql://doctorchart_owner:<encoded-password>@localhost:5432/doctorchart" \
  go run ./cmd/api init-db

# 2. Configure .env from .env.example and start the API server
cp .env.example .env
go run ./cmd/api
```

### Health Probes

- `GET /api/doctorchart/ping` — Liveness (`200`)
- `GET /api/doctorchart/health` — Readiness (PostgreSQL + fresh Billing limits snapshot, `200`/`503`)

## Testing & Verification

```bash
# Full specialty end-to-end lab (disposable PostgreSQL 17 & 18 in Docker)
node ops/testing/specialty-m6-lab.mjs prepare
node ops/testing/specialty-m6-lab.mjs build
node ops/testing/specialty-m6-lab.mjs reset-e2e
node ops/testing/specialty-m6-lab.mjs go-gates 17
node ops/testing/specialty-m6-lab.mjs go-gates 18 race

# Static quality gate
python .agents/skills/go-backend/scripts/check_go.py . --target go1.27.4 --require-vulncheck
```

## Documentation

- [`db/README.md`](db/README.md) — Schema policy, RLS roles, fingerprints, and migration rules
- [`docs/growth-charts.md`](docs/growth-charts.md) — WHO growth curves catalog, sources, and tests
- [`ops/local/README.md`](ops/local/README.md) — Local development stack guide
- [`integration/REPORT.md`](integration/REPORT.md) — Historical staging integration closure report
- [`migration/REPORT.md`](migration/REPORT.md) — Archived Spring-to-Go migration report

## Related Public Repositories

- [`doctorchart-app`](https://github.com/gianmdp03/doctorchart-app) — Angular 22 clinical frontend
