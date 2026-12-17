package api

import "testing"

func TestStaffRouteAllowlistAndClinicalBoundary(t *testing.T) {
	owner := "11111111-1111-4111-8111-111111111111"
	base := "/api/doctorchart/staff/owners/" + owner

	allowed := []struct {
		method string
		path   string
	}{
		{"GET", "/api/doctorchart/staff/session"},
		{"GET", "/api/doctorchart/staff/assignments"},
		{"POST", "/api/doctorchart/staff/login"},
		{"POST", "/api/doctorchart/staff/invitations/" + owner + "/accept"},
		{"GET", base + "/clinics/10/bookings"},
		{"GET", base + "/clinics/10/availability"},
		{"GET", base + "/clinics/10/booking-form"},
		{"POST", base + "/bookings"},
		{"PATCH", base + "/bookings/99/status"},
		{"POST", base + "/bookings/99/reschedule"},
		{"GET", base + "/patient-form"},
		{"GET", base + "/patients"},
		{"POST", base + "/patients"},
		{"POST", base + "/patients/check-dni"},
		{"GET", base + "/patients/42"},
		{"PUT", base + "/patients/42"},
		{"GET", base + "/patients/42/prescriptions"},
		{"GET", base + "/patients/42/prescriptions/7/pdf"},
		{"GET", base + "/patients/42/clinical-summaries"},
		{"GET", base + "/patients/42/clinical-summaries/8/pdf"},
	}
	for _, tc := range allowed {
		if !StaffRoute(tc.method, tc.path) {
			t.Errorf("expected StaffRoute(%s, %s) = true", tc.method, tc.path)
		}
	}

	denied := []struct {
		method string
		path   string
	}{
		{"DELETE", base + "/patients/42"},
		{"POST", base + "/patients/42/prescriptions"},
		{"DELETE", base + "/patients/42/prescriptions/7"},
		{"POST", base + "/patients/42/clinical-summaries"},
		{"PUT", base + "/patients/42/clinical-summaries/8"},
		{"DELETE", base + "/patients/42/clinical-summaries/8"},
		{"GET", base + "/patients/42/studies"},
		{"POST", base + "/patients/42/studies"},
		{"GET", base + "/patients/42/encounters"},
		{"GET", base + "/patients/42/clinical-history/pdf"},
		{"POST", base + "/patients/42/export"},
		{"GET", base + "/patients/0"},
		{"GET", "/api/doctorchart/patients"},
		{"GET", "/api/doctorchart/staff/invitations/" + owner + "/accept"},
		{"POST", "/api/doctorchart/staff/invitations/not-a-uuid/accept"},
	}
	for _, tc := range denied {
		if StaffRoute(tc.method, tc.path) {
			t.Errorf("expected StaffRoute(%s, %s) = false", tc.method, tc.path)
		}
	}
}
