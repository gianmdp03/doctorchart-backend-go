// Package db owns atomic schema creation and validation for PostgreSQL 17 and 18.
package db

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var Schema string

//go:embed migrations/021_clinical_summaries.sql
var migration021 string

//go:embed migrations/022_remove_calculators.sql
var migration022 string

//go:embed migrations/023_google_meet_teleconsultation.sql
var migration023 string

//go:embed migrations/024_staff_permissions_and_specialties.sql
var migration024 string

// SchemaWithMigrations returns the immutable baseline concatenated with all incremental migrations.
func SchemaWithMigrations() string {
	return Schema + "\n" + migration021 + "\n" + migration022 + "\n" + migration023 + "\n" + migration024
}

const Backend = "doctorchart"
const LockNamespace = 17209
const LockKey = 3
const TemplateCatalogLockKey = 41001
const baselineVersion = 20
const v21Version = 21
const v22Version = 22
const v23Version = 23
const currentVersion = 24

func digest(value string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.ReplaceAll(value, "\r\n", "\n"))))
}

func schemaChecksumForVersion(version int) (string, error) {
	switch version {
	case baselineVersion:
		return digest(Schema), nil
	case v21Version:
		return digest(Schema + "\n-- migration:021_clinical_summaries.sql\n" + migration021), nil
	case v22Version:
		return digest(Schema + "\n-- migration:021_clinical_summaries.sql\n" + migration021 + "\n-- migration:022_remove_calculators.sql\n" + migration022), nil
	case v23Version:
		return digest(Schema + "\n-- migration:021_clinical_summaries.sql\n" + migration021 + "\n-- migration:022_remove_calculators.sql\n" + migration022 + "\n-- migration:023_google_meet_teleconsultation.sql\n" + migration023), nil
	case currentVersion:
		return digest(Schema + "\n-- migration:021_clinical_summaries.sql\n" + migration021 + "\n-- migration:022_remove_calculators.sql\n" + migration022 + "\n-- migration:023_google_meet_teleconsultation.sql\n" + migration023 + "\n-- migration:024_staff_permissions_and_specialties.sql\n" + migration024), nil
	default:
		return "", fmt.Errorf("unsupported schema version %d", version)
	}
}

// Ensure initializes an empty database and verifies the installed baseline on restart.
func Ensure(ctx context.Context, pool *pgxpool.Pool, seed func(context.Context, pgx.Tx) error) (err error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("%s begin baseline: %w", Backend, err)
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		if e := tx.Rollback(cleanup); e != nil && !errors.Is(e, pgx.ErrTxClosed) {
			err = errors.Join(err, fmt.Errorf("rollback baseline: %w", e))
		}
	}()

	if _, err = tx.Exec(ctx, "SET LOCAL search_path = public, pg_catalog; SET LOCAL lock_timeout = '10s'; SET LOCAL statement_timeout = '20s'"); err != nil {
		return fmt.Errorf("configure baseline: %w", err)
	}
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1,$2)", LockNamespace, LockKey); err != nil {
		return fmt.Errorf("lock baseline: %w", err)
	}

	var major int
	if err = tx.QueryRow(ctx, "SELECT current_setting('server_version_num')::integer / 10000").Scan(&major); err != nil {
		return fmt.Errorf("inspect PostgreSQL major version: %w", err)
	}
	expected, err := catalogForMajor(major)
	if err != nil {
		return err
	}
	checksum, err := schemaChecksumForVersion(currentVersion)
	if err != nil {
		return err
	}

	var marker bool
	if err = tx.QueryRow(ctx, "SELECT to_regclass('public.app_schema_state') IS NOT NULL").Scan(&marker); err != nil {
		return err
	}
	if marker {
		if err = ensureExistingOrMigrate(ctx, tx, major, checksum, expected); err != nil {
			return err
		}
	} else {
		var empty bool
		if err = tx.QueryRow(ctx, emptySQL).Scan(&empty); err != nil {
			return err
		}
		if !empty {
			return fmt.Errorf("%s incompatible or partial schema: baseline marker absent; no changes performed", Backend)
		}
		if _, err = tx.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS public"); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, Schema); err != nil {
			return fmt.Errorf("create %s baseline: %w", Backend, err)
		}
		if _, err = tx.Exec(ctx, migration021); err != nil {
			return fmt.Errorf("apply %s migration 21: %w", Backend, err)
		}
		if _, err = tx.Exec(ctx, migration022); err != nil {
			return fmt.Errorf("apply %s migration 22: %w", Backend, err)
		}
		if _, err = tx.Exec(ctx, migration023); err != nil {
			return fmt.Errorf("apply %s migration 23: %w", Backend, err)
		}
		if _, err = tx.Exec(ctx, migration024); err != nil {
			return fmt.Errorf("apply %s migration 24: %w", Backend, err)
		}
	}

	if err = validateCatalog(ctx, tx, expected); err != nil {
		return err
	}
	if !marker {
		if _, err = tx.Exec(ctx, "INSERT INTO public.clinic_entitlement_epoch(id,generation) VALUES(1,0)"); err != nil {
			return fmt.Errorf("initialize clinic entitlement epoch: %w", err)
		}
	}
	if seed != nil {
		if err = seed(ctx, tx); err != nil {
			return fmt.Errorf("seed %s baseline: %w", Backend, err)
		}
		if err = validateCatalog(ctx, tx, expected); err != nil {
			return err
		}
	}
	if !marker {
		if _, err = tx.Exec(ctx, "INSERT INTO public.app_schema_state(id,backend,baseline_version,sql_sha256,catalog_sha256) VALUES(1,$1,$2,$3,$4)", Backend, currentVersion, checksum, expected); err != nil {
			return fmt.Errorf("insert %s baseline: %w", Backend, err)
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit %s baseline: %w", Backend, err)
	}
	return nil
}

func ensureExistingOrMigrate(ctx context.Context, tx pgx.Tx, major int, targetChecksum, targetCatalog string) error {
	var count int
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM public.app_schema_state").Scan(&count); err != nil {
		return fmt.Errorf("invalid baseline metadata: %w", err)
	}
	if count != 1 {
		return fmt.Errorf("%s invalid baseline metadata row count", Backend)
	}
	var backend, sqlHash, catalogHash string
	var version int
	if err := tx.QueryRow(ctx, "SELECT backend,baseline_version,sql_sha256,catalog_sha256 FROM public.app_schema_state WHERE id=1").Scan(&backend, &version, &sqlHash, &catalogHash); err != nil {
		return fmt.Errorf("invalid baseline metadata: %w", err)
	}
	if backend != Backend {
		return fmt.Errorf("%s incompatible baseline identity/version/checksum; requires an empty database or the consolidated baseline", Backend)
	}
	if version == currentVersion {
		return validateMarkerVersion(ctx, tx, currentVersion, targetChecksum, targetCatalog)
	}
	if version == v23Version {
		v23Checksum, err := schemaChecksumForVersion(v23Version)
		if err != nil {
			return err
		}
		v23Catalog, err := catalogForVersionMajor(v23Version, major)
		if err != nil {
			return err
		}
		if sqlHash != v23Checksum || catalogHash != v23Catalog {
			return fmt.Errorf("%s incompatible baseline identity/version/checksum; requires an empty database or the consolidated baseline", Backend)
		}
		if err := validateCatalog(ctx, tx, v23Catalog); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, migration024); err != nil {
			return fmt.Errorf("apply %s migration 24: %w", Backend, err)
		}
		if _, err := tx.Exec(ctx, "UPDATE public.app_schema_state SET baseline_version=$1,sql_sha256=$2,catalog_sha256=$3 WHERE id=1", currentVersion, targetChecksum, targetCatalog); err != nil {
			return fmt.Errorf("update %s schema state: %w", Backend, err)
		}
		return nil
	}
	if version == v22Version {
		v22Checksum, err := schemaChecksumForVersion(v22Version)
		if err != nil {
			return err
		}
		v22Catalog, err := catalogForVersionMajor(v22Version, major)
		if err != nil {
			return err
		}
		if sqlHash != v22Checksum || catalogHash != v22Catalog {
			return fmt.Errorf("%s incompatible baseline identity/version/checksum; requires an empty database or the consolidated baseline", Backend)
		}
		if err := validateCatalog(ctx, tx, v22Catalog); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, migration023); err != nil {
			return fmt.Errorf("apply %s migration 23: %w", Backend, err)
		}
		if _, err := tx.Exec(ctx, migration024); err != nil {
			return fmt.Errorf("apply %s migration 24: %w", Backend, err)
		}
		if _, err := tx.Exec(ctx, "UPDATE public.app_schema_state SET baseline_version=$1,sql_sha256=$2,catalog_sha256=$3 WHERE id=1", currentVersion, targetChecksum, targetCatalog); err != nil {
			return fmt.Errorf("update %s schema state: %w", Backend, err)
		}
		return nil
	}
	if version == v21Version {
		v21Checksum, err := schemaChecksumForVersion(v21Version)
		if err != nil {
			return err
		}
		v21Catalog, err := catalogForVersionMajor(v21Version, major)
		if err != nil {
			return err
		}
		if sqlHash != v21Checksum || catalogHash != v21Catalog {
			return fmt.Errorf("%s incompatible baseline identity/version/checksum; requires an empty database or the consolidated baseline", Backend)
		}
		if err := validateCatalog(ctx, tx, v21Catalog); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, migration022); err != nil {
			return fmt.Errorf("apply %s migration 22: %w", Backend, err)
		}
		if _, err := tx.Exec(ctx, migration023); err != nil {
			return fmt.Errorf("apply %s migration 23: %w", Backend, err)
		}
		if _, err := tx.Exec(ctx, migration024); err != nil {
			return fmt.Errorf("apply %s migration 24: %w", Backend, err)
		}
		if _, err := tx.Exec(ctx, "UPDATE public.app_schema_state SET baseline_version=$1,sql_sha256=$2,catalog_sha256=$3 WHERE id=1", currentVersion, targetChecksum, targetCatalog); err != nil {
			return fmt.Errorf("update %s schema state: %w", Backend, err)
		}
		return nil
	}
	if version == baselineVersion {
		baseChecksum, err := schemaChecksumForVersion(baselineVersion)
		if err != nil {
			return err
		}
		baseCatalog, err := catalogForVersionMajor(baselineVersion, major)
		if err != nil {
			return err
		}
		if sqlHash != baseChecksum || catalogHash != baseCatalog {
			return fmt.Errorf("%s incompatible baseline identity/version/checksum; requires an empty database or the consolidated baseline", Backend)
		}
		if err := validateCatalog(ctx, tx, baseCatalog); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, migration021); err != nil {
			return fmt.Errorf("apply %s migration 21: %w", Backend, err)
		}
		if _, err := tx.Exec(ctx, migration022); err != nil {
			return fmt.Errorf("apply %s migration 22: %w", Backend, err)
		}
		if _, err := tx.Exec(ctx, migration023); err != nil {
			return fmt.Errorf("apply %s migration 23: %w", Backend, err)
		}
		if _, err := tx.Exec(ctx, migration024); err != nil {
			return fmt.Errorf("apply %s migration 24: %w", Backend, err)
		}
		if _, err := tx.Exec(ctx, "UPDATE public.app_schema_state SET baseline_version=$1,sql_sha256=$2,catalog_sha256=$3 WHERE id=1", currentVersion, targetChecksum, targetCatalog); err != nil {
			return fmt.Errorf("update %s schema state: %w", Backend, err)
		}
		return nil
	}
	return fmt.Errorf("%s incompatible baseline identity/version/checksum; requires an empty database or the consolidated baseline", Backend)
}

func validateMarker(ctx context.Context, tx pgx.Tx, checksum, expected string) error {
	return validateMarkerVersion(ctx, tx, currentVersion, checksum, expected)
}

func validateMarkerVersion(ctx context.Context, tx pgx.Tx, expectedVersion int, checksum, expected string) error {
	var count int
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM public.app_schema_state").Scan(&count); err != nil {
		return fmt.Errorf("invalid baseline metadata: %w", err)
	}
	if count != 1 {
		return fmt.Errorf("%s invalid baseline metadata row count", Backend)
	}
	var backend, sqlHash, catalogHash string
	var version int
	if err := tx.QueryRow(ctx, "SELECT backend,baseline_version,sql_sha256,catalog_sha256 FROM public.app_schema_state WHERE id=1").Scan(&backend, &version, &sqlHash, &catalogHash); err != nil {
		return fmt.Errorf("invalid baseline metadata: %w", err)
	}
	if backend != Backend || version != expectedVersion || sqlHash != checksum {
		return fmt.Errorf("%s incompatible baseline identity/version/checksum; requires an empty database or the consolidated baseline", Backend)
	}
	if catalogHash != expected {
		return fmt.Errorf("%s schema drift: recorded catalog differs from expected version %d", Backend, version)
	}
	return nil
}
