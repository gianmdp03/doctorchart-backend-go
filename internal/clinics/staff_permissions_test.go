package clinics

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestValidStaffPermissionsAndScopes(t *testing.T) {
	cases := []struct {
		name        string
		permissions []string
		clinics     []string
		specialties []int64
		want        bool
	}{
		{"agenda only", []string{"view", "create"}, []string{"1"}, nil, true},
		{"agenda mutation without view", []string{"create"}, []string{"1"}, nil, false},
		{"agenda without clinics", []string{"view"}, nil, nil, false},
		{"patients_create only", []string{"patients_create"}, nil, []int64{10}, true},
		{"patients_create with dangling clinic", []string{"patients_create"}, []string{"1"}, []int64{10}, false},
		{"patients_create without specialties", []string{"patients_create"}, nil, nil, false},
		{"patients_edit without patients_view", []string{"patients_edit"}, nil, []int64{10}, false},
		{"prescriptions_print without patients_view", []string{"prescriptions_print"}, nil, []int64{10}, false},
		{"summaries_download without patients_view", []string{"summaries_download"}, nil, []int64{10}, false},
		{"full combined permissions", []string{"view", "create", "patients_create", "patients_view", "patients_edit", "prescriptions_print", "summaries_download"}, []string{"1"}, []int64{10}, true},
		{"unknown permission", []string{"view", "delete_all"}, []string{"1"}, nil, false},
		{"duplicate permission", []string{"view", "view"}, []string{"1"}, nil, false},
		{"empty permissions", nil, []string{"1"}, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := validStaffPermissionsAndScopes(tc.permissions, tc.clinics, tc.specialties); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNormalizeStaffPhone(t *testing.T) {
	got, err := normalizeStaffPhone("+54 9 11 2345-6789")
	if err != nil || got != "+5491123456789" {
		t.Fatalf("expected normalized E.164, got %q err=%v", got, err)
	}
	got, err = normalizeStaffPhone("")
	if err != nil || got != "" {
		t.Fatalf("expected empty phone allowed, got %q err=%v", got, err)
	}
	for _, bad := range []string{"5491123456789", "+0123456789", "+54911<script>"} {
		if _, err := normalizeStaffPhone(bad); err == nil {
			t.Fatalf("expected %q to fail", bad)
		}
	}
}

func TestStaffEditReactivateSpecialtiesAndAssignments(t *testing.T) {
	f, c, _ := staffFixture(t)
	var ownerSpecID, otherSpecID int64
	if err := f.pool.QueryRow(t.Context(), `SELECT sc.id FROM doctor_specialty_contexts sc JOIN doctor_workspaces w ON w.id=sc.workspace_id WHERE w.user_id=$1 LIMIT 1`, owner).Scan(&ownerSpecID); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(t.Context(), `SELECT sc.id FROM doctor_specialty_contexts sc JOIN doctor_workspaces w ON w.id=sc.workspace_id WHERE w.user_id=$1 LIMIT 1`, other).Scan(&otherSpecID); err != nil {
		t.Fatal(err)
	}

	// Invite with patients_create only (0 clinics, 1 specialty) + formatted E.164 phone.
	inviteBody := map[string]any{
		"email":               "clinical-sec@example.invalid",
		"name":                "Laura",
		"phone":               "+54 9 11 5555-1234",
		"clinicIds":           []string{},
		"specialtyContextIds": []int64{ownerSpecID},
		"permissions":         []string{PermPatientsCreate},
	}
	w := f.request("POST", "/secretaries/invitations", owner, jsonString(inviteBody))
	assertCode(t, w, 201, "")
	var invited struct {
		ID             string
		InvitationCode string
	}
	if err := json.Unmarshal(w.Body.Bytes(), &invited); err != nil {
		t.Fatal(err)
	}

	// Activate secretary.
	act := staffReq(f, staffTestClient{}, "POST", "/activate", map[string]string{
		"email":          "clinical-sec@example.invalid",
		"password":       staffTestPassword,
		"invitationCode": invited.InvitationCode,
	})
	assertCode(t, act, 200, "")
	var actBody struct{ CSRFToken string }
	_ = json.Unmarshal(act.Body.Bytes(), &actBody)
	client := staffTestClient{cookie: act.Result().Cookies()[0], csrf: actBody.CSRFToken}

	// Assignments must include doctors + specialties + serverNow even with 0 clinics.
	asg := staffReq(f, client, "GET", "/assignments", nil)
	assertCode(t, asg, 200, "")
	var assignments struct {
		ServerNow string `json:"serverNow"`
		Items     []any  `json:"items"`
		Doctors   []struct {
			OwnerID     string   `json:"ownerId"`
			Permissions []string `json:"permissions"`
			Specialties []struct {
				ID int64 `json:"id"`
			} `json:"specialties"`
		} `json:"doctors"`
	}
	if err := json.Unmarshal(asg.Body.Bytes(), &assignments); err != nil {
		t.Fatal(err)
	}
	if assignments.ServerNow == "" || len(assignments.Items) != 0 || len(assignments.Doctors) != 1 || len(assignments.Doctors[0].Specialties) != 1 || assignments.Doctors[0].Specialties[0].ID != ownerSpecID {
		t.Fatalf("unexpected assignments response: %s", asg.Body.String())
	}

	// Revoke activated secretary.
	assertCode(t, f.request("DELETE", "/secretaries/"+invited.ID, owner, ""), 204, "")

	// Re-read version and reactivate via PUT with updated name, phone, clinics, and specialties.
	listW := f.request("GET", "/secretaries", owner, "")
	assertCode(t, listW, 200, "")
	var list struct{ Items []staffAccess }
	_ = json.Unmarshal(listW.Body.Bytes(), &list)
	if len(list.Items) != 1 || list.Items[0].Active || !list.Items[0].Activated {
		t.Fatalf("expected revoked activated secretary, got %s", listW.Body.String())
	}

	editBody := map[string]any{
		"expectedVersion":     list.Items[0].Version,
		"name":                "Laura Actualizada",
		"phone":               "+54 9 11 4444-9999",
		"clinicIds":           []string{c.ID},
		"specialtyContextIds": []int64{ownerSpecID},
		"permissions":         []string{PermAgendaView, PermPatientsCreate, PermPatientsView, PermPatientsEdit, PermPrescriptionsPrint, PermSummariesDownload},
	}
	editW := f.request("PUT", "/secretaries/"+invited.ID, owner, jsonString(editBody))
	assertCode(t, editW, 200, "")
	var updated staffAccess
	_ = json.Unmarshal(editW.Body.Bytes(), &updated)
	if !updated.Active || updated.Name != "Laura Actualizada" || updated.Phone != "+5491144449999" || len(updated.ClinicIDs) != 1 || len(updated.SpecialtyContextIDs) != 1 {
		t.Fatalf("unexpected updated secretary: %s", editW.Body.String())
	}

	// AuthorizeStaffClinical allows assigned specialty and rejects foreign specialty.
	svc := NewWithBookings(f.runtime, f.rights, true, true).WithStaff(true, staffTestOrigin)
	req := httptest.NewRequest(http.MethodGet, "/api/doctorchart/staff/owners/"+owner+"/patients", nil)
	req.SetPathValue("ownerId", owner)
	req.AddCookie(client.cookie)
	grant, err := svc.AuthorizeStaffClinical(req, []string{PermPatientsView}, ownerSpecID)
	if err != nil || grant.OwnerID != owner || !grant.Has(PermPrescriptionsPrint) {
		t.Fatalf("expected clinical grant for assigned specialty, got grant=%+v err=%v", grant, err)
	}
	if _, err := svc.AuthorizeStaffClinical(req, []string{PermPatientsView}, otherSpecID); err == nil {
		t.Fatal("expected foreign specialty to be denied")
	}

	// Disable secretary management entitlement and verify unavailable list is returned.
	f.staff.Store(false)
	_, _ = f.pool.Exec(t.Context(), "UPDATE clinic_entitlement_epoch SET generation = generation + 1")
	_ = f.rights.Invalidate(t.Context())
	unavailW := staffReq(f, client, "GET", "/assignments", nil)
	assertCode(t, unavailW, 200, "")
	var unavail struct {
		Doctors     []any `json:"doctors"`
		Unavailable []struct {
			OwnerID string `json:"ownerId"`
			Reason  string `json:"reason"`
		} `json:"unavailable"`
	}
	_ = json.Unmarshal(unavailW.Body.Bytes(), &unavail)
	if len(unavail.Doctors) != 0 || len(unavail.Unavailable) != 1 || unavail.Unavailable[0].Reason != "SECRETARY_MANAGEMENT_DISABLED" {
		t.Fatalf("expected unavailable doctor diagnostic, got %s", unavailW.Body.String())
	}
}
