package patients

import (
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/hospital-service/internal/ent"
)

// A patient linked to the CRM is named in hospital.patient.created by crm_contact_id only.
func TestPatientCreatedPayloadLinkedHasNoName(t *testing.T) {
	contactID := uuid.New()
	p := &ent.Patient{ID: uuid.New(), OutletID: uuid.New(), Mrn: "MRN000001", FullName: "Jane Wanjiru", Phone: "+254712345678", CrmContactID: &contactID}

	got := patientCreatedPayload(p)
	if got["crm_contact_id"] != contactID.String() || got["patient_id"] != p.ID.String() || got["mrn"] != "MRN000001" {
		t.Fatalf("ids missing: %v", got)
	}
	for _, k := range []string{"full_name", "name", "phone", "email"} {
		if _, ok := got[k]; ok {
			t.Errorf("linked patient payload must not carry %q", k)
		}
	}
}

// A patient with no CRM link carries ids only too: nothing consumes the event, so the name is
// dropped for everyone.
func TestPatientCreatedPayloadUnlinkedHasNoName(t *testing.T) {
	p := &ent.Patient{ID: uuid.New(), OutletID: uuid.New(), Mrn: "MRN000002", FullName: "John Otieno", Phone: "+254700000000"}

	got := patientCreatedPayload(p)
	if got["patient_id"] != p.ID.String() || got["mrn"] != "MRN000002" || got["outlet_id"] != p.OutletID.String() {
		t.Fatalf("ids missing: %v", got)
	}
	for _, k := range []string{"full_name", "name", "phone", "email", "crm_contact_id"} {
		if _, ok := got[k]; ok {
			t.Errorf("unlinked patient payload must not carry %q", k)
		}
	}
}
