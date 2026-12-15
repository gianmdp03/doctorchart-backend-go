package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func fixture(t *testing.T) *sql.DB {
	t.Helper()
	raw := os.Getenv("BASELINE_TEST_ADMIN_DSN")
	if raw == "" {
		t.Skip("owned disposable PostgreSQL admin DSN required")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() != "127.0.0.1" || u.Port() != "55439" && u.Port() != "55440" && u.Port() != "55442" && u.Port() != "55444" && u.Port() != "55468" && u.Port() != "55470" || u.Path != "/postgres" || u.User.Username() != "migration_fixture" {
		t.Fatal("owned loopback high-port admin DSN required")
	}
	admin, err := sql.Open("pgx", raw)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("stage3_baseline_%s_%d", Backend, time.Now().UnixNano())
	if _, err = admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	pool, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		if _, err := admin.Exec("DROP DATABASE " + name + " WITH (FORCE)"); err != nil {
			t.Error(err)
		}
		admin.Close()
	})
	return pool
}
func TestBaselineEmptyRestartAndSequences(t *testing.T) {
	pool := fixture(t)
	ctx := t.Context()
	if err := ensureFixture(ctx, pool, nil); err != nil {
		t.Fatal(err)
	}
	var before string
	if err := pool.QueryRow(catalogSQL, []string{}).Scan(&before); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := pool.QueryRow("SELECT count(*) FROM pg_tables WHERE schemaname='public'").Scan(&count); err != nil || count != 62 {
		t.Fatal(count, err)
	}
	var generation int64
	if err := pool.QueryRow("SELECT generation FROM clinic_entitlement_epoch WHERE id=1").Scan(&generation); err != nil || generation != 0 {
		t.Fatalf("expected initialized entitlement generation, got %d: %v", generation, err)
	}
	// Normal sequence advancement is data, never catalog drift.
	if _, err := pool.Exec("SELECT nextval(quote_ident(schemaname)||'.'||quote_ident(sequencename)) FROM pg_sequences WHERE schemaname='public'"); err != nil {
		t.Fatal(err)
	}
	var initialized time.Time
	if err := pool.QueryRow("SELECT initialized_at FROM app_schema_state WHERE id=1").Scan(&initialized); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := ensureFixture(ctx, pool, nil); err != nil {
			t.Fatal(err)
		}
	}
	var after string
	var timestamp time.Time
	pool.QueryRow(catalogSQL, []string{}).Scan(&after)
	pool.QueryRow("SELECT initialized_at FROM app_schema_state WHERE id=1").Scan(&timestamp)
	if before != after || !initialized.Equal(timestamp) {
		t.Fatal("restart changed catalog or marker")
	}
}
func TestBaselineRejectsDriftWithoutRepair(t *testing.T) {
	for _, mutation := range []string{
		"DROP TABLE app_schema_state", "ALTER TABLE app_schema_state DROP COLUMN initialized_at", "ALTER TABLE app_schema_state ALTER COLUMN backend TYPE varchar(40)", "ALTER TABLE app_schema_state ALTER COLUMN backend DROP NOT NULL", "ALTER TABLE app_schema_state ALTER COLUMN initialized_at DROP DEFAULT", "ALTER TABLE app_schema_state DROP CONSTRAINT app_schema_state_pkey", "ALTER TABLE app_schema_state ADD CONSTRAINT fixture_extra CHECK(backend<>'bad')", "CREATE INDEX fixture_extra ON app_schema_state(backend)", "CREATE TABLE fixture_unknown(id integer)", "CREATE DOMAIN fixture_domain AS integer CHECK(VALUE>0)", "CREATE SCHEMA fixture_namespace", "CREATE SCHEMA pgapp; CREATE TABLE pgapp.fixture_hidden(id integer)", "CREATE OPERATOR public.=== (LEFTARG=integer, RIGHTARG=integer, FUNCTION=pg_catalog.int4eq)", "CREATE AGGREGATE public.fixture_aggregate(integer) (SFUNC=pg_catalog.int4pl, STYPE=integer, INITCOND='0')", "CREATE RULE fixture_rule AS ON UPDATE TO app_schema_state DO ALSO NOTIFY fixture_rule",
		"UPDATE app_schema_state SET baseline_version=10", "UPDATE app_schema_state SET baseline_version=999", "UPDATE app_schema_state SET sql_sha256=repeat('0',64)", "UPDATE app_schema_state SET catalog_sha256=repeat('0',64)", "UPDATE app_schema_state SET backend='other'", "DELETE FROM app_schema_state",
		"ALTER TABLE patients DROP COLUMN phone", "DROP INDEX clinical_encounters_one_first_visit", "ALTER TABLE clinical_encounters DROP CONSTRAINT clinical_encounters_consultation_type_check",
		"ALTER TABLE patient_medical_studies DROP COLUMN study_name", "ALTER TABLE patient_medical_studies ALTER COLUMN study_name DROP NOT NULL",
		"ALTER TABLE patient_whatsapp_consultations DROP COLUMN consulted_at", "ALTER TABLE patient_whatsapp_consultations DROP CONSTRAINT patient_whatsapp_consultations_content_check",
		"ALTER TABLE patient_clinical_summaries DROP COLUMN diagnosis_text", "ALTER TABLE patient_clinical_summaries DROP CONSTRAINT patient_clinical_summaries_content_check",
		"ALTER TABLE doctor_google_connections DROP COLUMN google_email", "ALTER TABLE booking_teleconsultation_meetings DROP COLUMN meeting_url",
		"DROP TABLE staff_access_specialties", "ALTER TABLE staff_access DROP CONSTRAINT staff_access_permissions_check",
	} {
		t.Run(mutation, func(t *testing.T) {
			pool := fixture(t)
			if err := ensureFixture(t.Context(), pool, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(mutation); err != nil {
				t.Fatal(err)
			}
			var before string
			pool.QueryRow(catalogSQL, []string{}).Scan(&before)
			if err := ensureFixture(t.Context(), pool, nil); err == nil {
				t.Fatal("incompatible baseline accepted")
			}
			var after string
			pool.QueryRow(catalogSQL, []string{}).Scan(&after)
			if before != after {
				t.Fatal("rejected drift modified catalog")
			}
		})
	}
}
func TestBaselineRejectsUnmarkedAndForeignSchemas(t *testing.T) {
	for _, statement := range []string{Schema, "CREATE TABLE foreign_table(id integer); INSERT INTO foreign_table VALUES(42)", "CREATE DOMAIN foreign_domain AS integer", "CREATE FUNCTION foreign_function() RETURNS integer LANGUAGE SQL AS $$ SELECT 42 $$", "CREATE SCHEMA foreign_namespace", "CREATE SCHEMA pgapp; CREATE TABLE pgapp.hidden(id integer)", "CREATE OPERATOR public.=== (LEFTARG=integer, RIGHTARG=integer, FUNCTION=pg_catalog.int4eq)", `CREATE COLLATION foreign_collation FROM pg_catalog."C"`} {
		pool := fixture(t)
		if _, err := pool.Exec(statement); err != nil {
			t.Fatal(err)
		}
		var before string
		pool.QueryRow(catalogSQL, []string{}).Scan(&before)
		if err := ensureFixture(t.Context(), pool, nil); err == nil {
			t.Fatal("foreign/unmarked database adopted")
		}
		var after string
		pool.QueryRow(catalogSQL, []string{}).Scan(&after)
		if before != after {
			t.Fatal("foreign schema modified")
		}
	}
}
func TestBaselineSQLAndSeedRollback(t *testing.T) {
	pool := fixture(t)
	original := Schema
	t.Cleanup(func() { Schema = original })
	Schema = original + ";CREATE TABLE public.app_schema_state(id integer);"
	if err := ensureFixture(t.Context(), pool, nil); err == nil {
		t.Fatal("failing SQL accepted")
	}
	Schema = original
	var empty bool
	pool.QueryRow(emptySQL).Scan(&empty)
	if !empty {
		t.Fatal("failed SQL leaked objects")
	}
	if err := ensureFixture(t.Context(), pool, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "CREATE TABLE fixture_seed_side_effect(id integer)"); err != nil {
			return err
		}
		return errors.New("synthetic late seed failure")
	}); err == nil {
		t.Fatal("failed seed accepted")
	}
	pool.QueryRow(emptySQL).Scan(&empty)
	if !empty {
		t.Fatal("failed seed leaked DDL/marker")
	}
	if err := ensureFixture(t.Context(), pool, nil); err != nil {
		t.Fatal(err)
	}
}
func TestBaselineSixteenInstancesAndCancelledLock(t *testing.T) {
	pool := fixture(t)
	var current string
	pool.QueryRow("SELECT current_database()").Scan(&current)
	u, _ := url.Parse(os.Getenv("BASELINE_TEST_ADMIN_DSN"))
	u.Path = "/" + current
	start := make(chan struct{})
	done := make(chan error, 16)
	for range 16 {
		instance, _ := sql.Open("pgx", u.String())
		instance.SetMaxOpenConns(1)
		t.Cleanup(func() { instance.Close() })
		go func() { <-start; done <- ensureFixture(context.Background(), instance, nil) }()
	}
	close(start)
	for range 16 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	blocker, err := pool.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback()
	if _, err = blocker.Exec("SELECT pg_advisory_xact_lock($1,$2)", LockNamespace, LockKey); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	err = ensureFixture(ctx, pool, nil)
	cancel()
	if err == nil {
		t.Fatal("cancelled initialization passed lock")
	}
	blocker.Rollback()
	if err := ensureFixture(t.Context(), pool, nil); err != nil {
		t.Fatal("lock leaked", err)
	}
}
func TestBaselineCanonicalLineEndings(t *testing.T) {
	pool := fixture(t)
	if err := ensureFixture(t.Context(), pool, nil); err != nil {
		t.Fatal(err)
	}
	original := Schema
	t.Cleanup(func() { Schema = original })
	Schema = strings.ReplaceAll(strings.ReplaceAll(original, "\r\n", "\n"), "\n", "\r\n")
	if err := ensureFixture(t.Context(), pool, nil); err != nil {
		t.Fatal("equivalent line endings rejected", err)
	}
}

func ensureFixture(ctx context.Context, sqlPool *sql.DB, seed func(context.Context, *sql.Tx) error) error {
	if seed != nil {
		pool := mustPool(ctx, sqlPool)
		defer pool.Close()
		return Ensure(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "CREATE TABLE fixture_seed_side_effect(id integer)"); err != nil {
				return err
			}
			return errors.New("synthetic late seed failure")
		})
	}
	pool := mustPool(ctx, sqlPool)
	defer pool.Close()
	return Ensure(ctx, pool, nil)
}
func mustPool(ctx context.Context, sqlPool *sql.DB) *pgxpool.Pool {
	var name string
	sqlPool.QueryRowContext(context.Background(), "SELECT current_database()").Scan(&name)
	u, _ := url.Parse(os.Getenv("BASELINE_TEST_ADMIN_DSN"))
	u.Path = "/" + name
	pool, err := pgxpool.New(context.Background(), u.String())
	if err != nil {
		panic(err)
	}
	return pool
}

func TestConsolidatedCatalogDerivation(t *testing.T) {
	pool := fixture(t)
	tx, err := pool.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec("SET LOCAL search_path = public, pg_catalog"); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(Schema); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(migration021); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(migration022); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(migration023); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(migration024); err != nil {
		t.Fatal(err)
	}
	var major int
	var catalog string
	if err = tx.QueryRow("SELECT current_setting('server_version_num')::integer / 10000").Scan(&major); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(catalogSQL, []string{}).Scan(&catalog); err != nil {
		t.Fatal(err)
	}
	expected, err := catalogForMajor(major)
	if err != nil || digest(catalog) != expected {
		t.Fatalf("catalog derived from SQL has fingerprint %s, expected %s: %v", digest(catalog), expected, err)
	}
}

func TestMigration20To21PreservesDataAndRevisions(t *testing.T) {
	pool := fixture(t)
	ctx := t.Context()
	var major int
	if err := pool.QueryRowContext(ctx, "SELECT current_setting('server_version_num')::integer / 10000").Scan(&major); err != nil {
		t.Fatal(err)
	}
	v20Catalog, err := catalogForVersionMajor(baselineVersion, major)
	if err != nil {
		t.Fatal(err)
	}
	v20Checksum, err := schemaChecksumForVersion(baselineVersion)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, "SET LOCAL search_path = public, pg_catalog"); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, Schema); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO public.clinic_entitlement_epoch(id,generation) VALUES(1,0)"); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO public.app_schema_state(id,backend,baseline_version,sql_sha256,catalog_sha256) VALUES(1,$1,$2,$3,$4)", Backend, baselineVersion, v20Checksum, v20Catalog); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	clinicalFixture(t, pool)
	if _, err := pool.ExecContext(ctx, "INSERT INTO patient_whatsapp_consultations(id,patient_id,workspace_id,specialty_context_id,author_user_id,consulted_at,content) VALUES(1,1,1,1,'m1-owner',now(),'Pre-migration whatsapp')"); err != nil {
		t.Fatal(err)
	}
	beforePatients := readString(t, pool, "SELECT jsonb_agg(to_jsonb(p) ORDER BY id)::text FROM patients p")
	beforeEncounters := readString(t, pool, "SELECT jsonb_agg(to_jsonb(e) ORDER BY id)::text FROM clinical_encounters e")
	beforeWhatsApp := readString(t, pool, "SELECT jsonb_agg(to_jsonb(w) ORDER BY id)::text FROM patient_whatsapp_consultations w")

	if err := ensureFixture(ctx, pool, nil); err != nil {
		t.Fatalf("v20 -> v24 migration failed: %v", err)
	}
	if readString(t, pool, "SELECT baseline_version::text FROM app_schema_state WHERE id=1") != "24" {
		t.Fatal("expected migrated schema version 24")
	}
	if beforePatients != readString(t, pool, "SELECT jsonb_agg(to_jsonb(p) ORDER BY id)::text FROM patients p") ||
		beforeEncounters != readString(t, pool, "SELECT jsonb_agg(to_jsonb(e) ORDER BY id)::text FROM clinical_encounters e") ||
		beforeWhatsApp != readString(t, pool, "SELECT jsonb_agg(to_jsonb(w) ORDER BY id)::text FROM patient_whatsapp_consultations w") {
		t.Fatal("v20 -> v21 migration modified existing clinical rows")
	}
	// Idempotent restart after migration.
	if err := ensureFixture(ctx, pool, nil); err != nil {
		t.Fatalf("post-migration restart failed: %v", err)
	}
	// Verify new table and revision trigger work with migrated data.
	if _, err := pool.ExecContext(ctx, "INSERT INTO patient_clinical_summaries(id,patient_id,workspace_id,specialty_context_id,author_user_id,label,diagnosis_text) VALUES(1,1,1,1,'m1-owner','Obra social','Cuadriparesia')"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.ExecContext(ctx, "SELECT set_config('doctorchart.revision_actor','m1-owner',false); UPDATE patient_clinical_summaries SET treatment_text='Baclofeno 15 mg',version=version+1 WHERE id=1;"); err != nil {
		t.Fatal(err)
	}
	if readString(t, pool, "SELECT count(*)::text FROM clinical_revisions WHERE entity='CLINICAL_SUMMARY' AND entity_id=1") != "1" {
		t.Fatal("expected clinical revision recorded for patient_clinical_summaries")
	}
}

func TestMigration21To22PreservesClinicalDataAndTemplates(t *testing.T) {
	pool := fixture(t)
	ctx := t.Context()
	var major int
	if err := pool.QueryRowContext(ctx, "SELECT current_setting('server_version_num')::integer / 10000").Scan(&major); err != nil {
		t.Fatal(err)
	}
	v21Catalog, err := catalogForVersionMajor(v21Version, major)
	if err != nil {
		t.Fatal(err)
	}
	v21Checksum, err := schemaChecksumForVersion(v21Version)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, "SET LOCAL search_path = public, pg_catalog"); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, Schema); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, migration021); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO public.clinic_entitlement_epoch(id,generation) VALUES(1,0)"); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO public.app_schema_state(id,backend,baseline_version,sql_sha256,catalog_sha256) VALUES(1,$1,$2,$3,$4)", Backend, v21Version, v21Checksum, v21Catalog); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	clinicalFixture(t, pool)
	if _, err := pool.ExecContext(ctx, `
		INSERT INTO clinical_calculation_definitions(id,code,name,short_name,category,category_label,description,evidence_reference,summary_formula,required_parameters,result_unit,is_system,display_order)
		 VALUES(1,'imc','IMC','IMC','antropometria','Antropometría','Desc','Ref','Formula','["weightKg","heightCm"]','kg/m²',true,0);
		INSERT INTO patient_calculation_logs(patient_id,user_id,encounter_id,calculation_code,calculation_name,input_snapshot,formatted_result,created_at)
		 VALUES(1,'m1-owner',1,'imc','IMC','{}','20',now());
		INSERT INTO patient_clinical_summaries(id,patient_id,workspace_id,specialty_context_id,author_user_id,label,diagnosis_text)
		 VALUES(1,1,1,1,'m1-owner','Resumen','Diagnóstico');
		UPDATE specialties SET navigation='["DASHBOARD","PATIENTS","CALCULATORS","WIZARD"]' WHERE id=1;
	`); err != nil {
		t.Fatal(err)
	}
	beforePatients := readString(t, pool, "SELECT jsonb_agg(to_jsonb(p) ORDER BY id)::text FROM patients p")
	beforeEncounters := readString(t, pool, "SELECT jsonb_agg(to_jsonb(e) ORDER BY id)::text FROM clinical_encounters e")
	beforeSummaries := readString(t, pool, "SELECT jsonb_agg(to_jsonb(s) ORDER BY id)::text FROM patient_clinical_summaries s")
	beforeNav := readString(t, pool, "SELECT navigation::text FROM specialties WHERE id=1")

	if err := ensureFixture(ctx, pool, nil); err != nil {
		t.Fatalf("v21 -> v24 migration failed: %v", err)
	}
	if readString(t, pool, "SELECT baseline_version::text FROM app_schema_state WHERE id=1") != "24" {
		t.Fatal("expected migrated schema version 24")
	}
	if beforePatients != readString(t, pool, "SELECT jsonb_agg(to_jsonb(p) ORDER BY id)::text FROM patients p") ||
		beforeEncounters != readString(t, pool, "SELECT jsonb_agg(to_jsonb(e) ORDER BY id)::text FROM clinical_encounters e") ||
		beforeSummaries != readString(t, pool, "SELECT jsonb_agg(to_jsonb(s) ORDER BY id)::text FROM patient_clinical_summaries s") ||
		beforeNav != readString(t, pool, "SELECT navigation::text FROM specialties WHERE id=1") {
		t.Fatal("v21 -> v22 migration modified existing clinical rows or template navigation")
	}
	for _, table := range []string{"clinical_calculation_definitions", "specialty_calculator_defaults", "doctor_calculator_preferences", "doctor_calculator_selections", "patient_calculation_logs"} {
		if readString(t, pool, "SELECT (to_regclass('public."+table+"') IS NULL)::text") != "true" {
			t.Fatalf("calculator table %s still exists after migration 22", table)
		}
	}
	if err := ensureFixture(ctx, pool, nil); err != nil {
		t.Fatalf("post-migration restart failed: %v", err)
	}
}

func TestMigration22To23PreservesDataAndAddsGoogleMeet(t *testing.T) {
	pool := fixture(t)
	ctx := t.Context()
	var major int
	if err := pool.QueryRowContext(ctx, "SELECT current_setting('server_version_num')::integer / 10000").Scan(&major); err != nil {
		t.Fatal(err)
	}
	v22Catalog, err := catalogForVersionMajor(v22Version, major)
	if err != nil {
		t.Fatal(err)
	}
	v22Checksum, err := schemaChecksumForVersion(v22Version)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, "SET LOCAL search_path = public, pg_catalog"); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, Schema); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, migration021); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, migration022); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO public.clinic_entitlement_epoch(id,generation) VALUES(1,0)"); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO public.app_schema_state(id,backend,baseline_version,sql_sha256,catalog_sha256) VALUES(1,$1,$2,$3,$4)", Backend, v22Version, v22Checksum, v22Catalog); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	clinicalFixture(t, pool)
	beforePatients := readString(t, pool, "SELECT jsonb_agg(to_jsonb(p) ORDER BY id)::text FROM patients p")

	if err := ensureFixture(ctx, pool, nil); err != nil {
		t.Fatalf("v22 -> v24 migration failed: %v", err)
	}
	if readString(t, pool, "SELECT baseline_version::text FROM app_schema_state WHERE id=1") != "24" {
		t.Fatal("expected migrated schema version 24")
	}
	if beforePatients != readString(t, pool, "SELECT jsonb_agg(to_jsonb(p) ORDER BY id)::text FROM patients p") {
		t.Fatal("v22 -> v23 migration modified existing clinical rows")
	}
	for _, table := range []string{"doctor_google_connections", "doctor_google_oauth_states", "booking_teleconsultation_meetings"} {
		if readString(t, pool, "SELECT (to_regclass('public."+table+"') IS NOT NULL)::text") != "true" {
			t.Fatalf("expected table %s after migration 23", table)
		}
	}
	if err := ensureFixture(ctx, pool, nil); err != nil {
		t.Fatalf("post-migration restart failed: %v", err)
	}
}

func TestMigration23To24PreservesStaffAndAddsSpecialties(t *testing.T) {
	pool := fixture(t)
	ctx := t.Context()
	var major int
	if err := pool.QueryRowContext(ctx, "SELECT current_setting('server_version_num')::integer / 10000").Scan(&major); err != nil {
		t.Fatal(err)
	}
	v23Catalog, err := catalogForVersionMajor(v23Version, major)
	if err != nil {
		t.Fatal(err)
	}
	v23Checksum, err := schemaChecksumForVersion(v23Version)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, "SET LOCAL search_path = public, pg_catalog"); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, Schema); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, migration021); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, migration022); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, migration023); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO public.clinic_entitlement_epoch(id,generation) VALUES(1,0)"); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO public.app_schema_state(id,backend,baseline_version,sql_sha256,catalog_sha256) VALUES(1,$1,$2,$3,$4)", Backend, v23Version, v23Checksum, v23Catalog); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	clinicalFixture(t, pool)
	if _, err := pool.ExecContext(ctx, `
		INSERT INTO staff_access(id,workspace_id,email,name,permissions)
		VALUES('11111111-1111-4111-8111-111111111111',1,'sec@example.com','Ana',ARRAY['view','create'])
	`); err != nil {
		t.Fatal(err)
	}
	beforeStaff := readString(t, pool, "SELECT jsonb_agg(to_jsonb(s) ORDER BY id)::text FROM staff_access s")

	if err := ensureFixture(ctx, pool, nil); err != nil {
		t.Fatalf("v23 -> v24 migration failed: %v", err)
	}
	if readString(t, pool, "SELECT baseline_version::text FROM app_schema_state WHERE id=1") != "24" {
		t.Fatal("expected migrated schema version 24")
	}
	if beforeStaff != readString(t, pool, "SELECT jsonb_agg(to_jsonb(s) ORDER BY id)::text FROM staff_access s") {
		t.Fatal("v23 -> v24 migration modified existing staff_access rows")
	}
	if _, err := pool.ExecContext(ctx, `
		INSERT INTO staff_access(id,workspace_id,email,name,permissions)
		VALUES('22222222-2222-4222-8222-222222222222',1,'pat@example.com','Laura',ARRAY['patients_create','patients_view','patients_edit','prescriptions_print','summaries_download']);
		INSERT INTO staff_access_specialties(access_id,workspace_id,specialty_context_id)
		VALUES('22222222-2222-4222-8222-222222222222',1,1);
	`); err != nil {
		t.Fatalf("expected v24 permissions and specialty assignment to succeed: %v", err)
	}
	if err := ensureFixture(ctx, pool, nil); err != nil {
		t.Fatalf("post-migration restart failed: %v", err)
	}
}

func TestUnknownPostgreSQLMajorFailsClosed(t *testing.T) {
	for _, major := range []int{16, 20} {
		if _, err := catalogForMajor(major); err == nil {
			t.Fatalf("unsupported major %d accepted", major)
		}
	}
}

func TestBaselineTransactionSettings(t *testing.T) {
	pool := mustPool(t.Context(), fixture(t))
	defer pool.Close()
	err := Ensure(t.Context(), pool, func(ctx context.Context, tx pgx.Tx) error {
		for setting, expected := range map[string]string{"transaction_isolation": "read committed", "lock_timeout": "10s", "statement_timeout": "20s"} {
			var actual string
			if err := tx.QueryRow(ctx, "SHOW "+setting).Scan(&actual); err != nil {
				return err
			}
			if actual != expected {
				return fmt.Errorf("%s=%s, expected %s", setting, actual, expected)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
