-- Migración incremental v23 -> v24: Permisos clínicos/documentales y especialidades asignadas para secretaría.
-- Preserva íntegramente todos los datos existentes de secretaría, turnos e historia clínica.

ALTER TABLE public.staff_access
    DROP CONSTRAINT staff_access_permissions_check;

ALTER TABLE public.staff_access
    ADD CONSTRAINT staff_access_permissions_check CHECK (
        (permissions <@ ARRAY[
            'view'::text,
            'create'::text,
            'cancel'::text,
            'reschedule'::text,
            'status'::text,
            'patients_create'::text,
            'patients_view'::text,
            'patients_edit'::text,
            'prescriptions_print'::text,
            'summaries_download'::text
        ])
        AND (cardinality(permissions) > 0)
    );

CREATE TABLE public.staff_access_specialties (
    access_id uuid NOT NULL,
    workspace_id bigint NOT NULL,
    specialty_context_id bigint NOT NULL,
    CONSTRAINT staff_access_specialties_pkey PRIMARY KEY (access_id, specialty_context_id),
    CONSTRAINT staff_access_specialties_access_fkey FOREIGN KEY (access_id, workspace_id)
        REFERENCES public.staff_access(id, workspace_id) ON DELETE CASCADE,
    CONSTRAINT staff_access_specialties_context_fkey FOREIGN KEY (specialty_context_id, workspace_id)
        REFERENCES public.doctor_specialty_contexts(id, workspace_id) ON DELETE CASCADE
);

CREATE INDEX staff_access_specialties_context_idx
    ON public.staff_access_specialties USING btree (workspace_id, specialty_context_id);

GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.staff_access_specialties TO doctorchart_app;
