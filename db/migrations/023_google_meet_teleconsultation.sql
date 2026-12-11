-- Migración incremental v22 -> v23: Integración de Google Meet por médico para teleconsultas.
-- Preserva íntegramente todos los datos clínicos, turnos y configuraciones existentes.

CREATE TABLE public.doctor_google_connections (
    workspace_id bigint NOT NULL,
    google_subject character varying(255) DEFAULT ''::character varying NOT NULL,
    google_email character varying(320) DEFAULT ''::character varying NOT NULL,
    refresh_token_ciphertext bytea DEFAULT ''::bytea NOT NULL,
    access_token_ciphertext bytea DEFAULT ''::bytea NOT NULL,
    access_token_expires_at timestamp with time zone,
    scopes text DEFAULT ''::text NOT NULL,
    status character varying(20) NOT NULL,
    last_error_code character varying(80) DEFAULT ''::character varying NOT NULL,
    connected_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    disconnected_at timestamp with time zone,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT doctor_google_connections_pkey PRIMARY KEY (workspace_id),
    CONSTRAINT doctor_google_connections_workspace_fkey FOREIGN KEY (workspace_id) REFERENCES public.doctor_workspaces(id) ON DELETE RESTRICT,
    CONSTRAINT doctor_google_connections_status_check CHECK (((status)::text = ANY (ARRAY['ACTIVE'::text, 'NEEDS_REAUTH'::text, 'DISCONNECTED'::text]))),
    CONSTRAINT doctor_google_connections_state_check CHECK ((((status)::text = 'DISCONNECTED'::text AND octet_length(refresh_token_ciphertext) = 0 AND octet_length(access_token_ciphertext) = 0) OR ((status)::text = ANY (ARRAY['ACTIVE'::text, 'NEEDS_REAUTH'::text]) AND btrim((google_subject)::text) <> ''::text AND btrim((google_email)::text) <> ''::text AND octet_length(refresh_token_ciphertext) > 0))),
    CONSTRAINT doctor_google_connections_timestamps_check CHECK ((updated_at >= connected_at))
);

CREATE TABLE public.doctor_google_oauth_states (
    state_hash character(64) NOT NULL,
    workspace_id bigint NOT NULL,
    user_id character varying(100) NOT NULL,
    pkce_verifier_ciphertext bytea NOT NULL,
    redirect_uri character varying(512) NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    consumed_at timestamp with time zone,
    CONSTRAINT doctor_google_oauth_states_pkey PRIMARY KEY (state_hash),
    CONSTRAINT doctor_google_oauth_states_workspace_fkey FOREIGN KEY (workspace_id) REFERENCES public.doctor_workspaces(id) ON DELETE CASCADE,
    CONSTRAINT doctor_google_oauth_states_hash_check CHECK (((state_hash)::text ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT doctor_google_oauth_states_user_check CHECK ((btrim((user_id)::text) <> ''::text)),
    CONSTRAINT doctor_google_oauth_states_pkce_check CHECK ((octet_length(pkce_verifier_ciphertext) > 0)),
    CONSTRAINT doctor_google_oauth_states_redirect_check CHECK ((btrim((redirect_uri)::text) <> ''::text)),
    CONSTRAINT doctor_google_oauth_states_window_check CHECK ((expires_at > created_at))
);

CREATE INDEX idx_doctor_google_oauth_states_workspace
    ON public.doctor_google_oauth_states USING btree (workspace_id, created_at DESC);

CREATE INDEX idx_doctor_google_oauth_states_expires
    ON public.doctor_google_oauth_states USING btree (expires_at);

CREATE TABLE public.booking_teleconsultation_meetings (
    booking_id bigint NOT NULL,
    workspace_id bigint NOT NULL,
    provider character varying(20) DEFAULT 'GOOGLE_MEET'::character varying NOT NULL,
    status character varying(20) NOT NULL,
    space_name character varying(255) DEFAULT ''::character varying NOT NULL,
    meeting_code character varying(64) DEFAULT ''::character varying NOT NULL,
    meeting_url character varying(512) DEFAULT ''::character varying NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    next_retry_at timestamp with time zone,
    last_error character varying(200) DEFAULT ''::character varying NOT NULL,
    created_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    updated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    CONSTRAINT booking_teleconsultation_meetings_pkey PRIMARY KEY (booking_id),
    CONSTRAINT booking_teleconsultation_meetings_booking_fkey FOREIGN KEY (booking_id) REFERENCES public.bookings(id) ON DELETE RESTRICT,
    CONSTRAINT booking_teleconsultation_meetings_workspace_fkey FOREIGN KEY (workspace_id) REFERENCES public.doctor_workspaces(id) ON DELETE RESTRICT,
    CONSTRAINT booking_teleconsultation_meetings_provider_check CHECK (((provider)::text = 'GOOGLE_MEET'::text)),
    CONSTRAINT booking_teleconsultation_meetings_status_check CHECK (((status)::text = ANY (ARRAY['PENDING'::text, 'READY'::text, 'FAILED'::text, 'CANCELLED'::text]))),
    CONSTRAINT booking_teleconsultation_meetings_attempts_check CHECK ((attempts >= 0)),
    CONSTRAINT booking_teleconsultation_meetings_ready_check CHECK ((((status)::text <> 'READY'::text) OR (((meeting_url)::text LIKE 'https://meet.google.com/%'::text) AND (btrim((space_name)::text) <> ''::text) AND (btrim((meeting_code)::text) <> ''::text)))),
    CONSTRAINT booking_teleconsultation_meetings_timestamps_check CHECK ((updated_at >= created_at))
);

CREATE INDEX idx_booking_teleconsultation_meetings_retry
    ON public.booking_teleconsultation_meetings USING btree (next_retry_at, booking_id)
    WHERE (((status)::text = 'PENDING'::text));

CREATE INDEX idx_booking_teleconsultation_meetings_workspace
    ON public.booking_teleconsultation_meetings USING btree (workspace_id, booking_id);

GRANT SELECT, INSERT, UPDATE ON public.doctor_google_connections, public.booking_teleconsultation_meetings TO doctorchart_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON public.doctor_google_oauth_states TO doctorchart_app;
