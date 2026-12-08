-- Migración incremental v21 -> v22: Eliminación definitiva del módulo de calculadoras médicas.
-- Preserva íntegramente los datos clínicos y los fingerprints de especialidades/plantillas existentes.

DROP TABLE public.doctor_calculator_selections;
DROP TABLE public.doctor_calculator_preferences;
DROP TABLE public.specialty_calculator_defaults;
DROP TABLE public.patient_calculation_logs;
DROP TABLE public.clinical_calculation_definitions;
