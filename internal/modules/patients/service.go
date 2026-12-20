// Package patients implements Sprint 1: patient registration, OPD visit check-in/queue, and
// triage recording — the spine every later clinical module (Consultation, Lab, Pharmacy,
// Inpatient) attaches to via PatientVisit. Migrated in meaning from pos-api's pharmacy/clinical
// handlers (see migration-pos-pharmacy.md), not copy-pasted.
package patients

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/hospital-service/internal/ent"
	"github.com/bengobox/hospital-service/internal/ent/billablecharge"
	"github.com/bengobox/hospital-service/internal/ent/billableitemcatalog"
	"github.com/bengobox/hospital-service/internal/ent/patient"
	"github.com/bengobox/hospital-service/internal/ent/patientvisit"
	"github.com/bengobox/hospital-service/internal/ent/predicate"
	"github.com/bengobox/hospital-service/internal/ent/prescription"
	events "github.com/bengobox/hospital-service/internal/events"
	"github.com/bengobox/hospital-service/internal/modules/auditlog"
	"github.com/bengobox/hospital-service/internal/modules/billing"
	"github.com/bengobox/hospital-service/internal/modules/pharmacy"
	"github.com/bengobox/hospital-service/internal/modules/sequence"
)

// Service implements patient/visit/triage business logic.
type Service struct {
	client   *ent.Client
	billing  *billing.Service
	pharmacy *pharmacy.Service
	crm      crmUpserter      // optional, see SetCRMClient
	audit    *auditlog.Writer // optional, see SetAuditWriter
	log      *zap.Logger
}

// NewService creates a new patients service.
func NewService(client *ent.Client, billingSvc *billing.Service, log *zap.Logger) *Service {
	return &Service{client: client, billing: billingSvc, log: log.Named("patients.service")}
}

// SetPharmacyService wires the pharmacy service used by UpdatePatient's allergy-recheck
// auto-trigger. Late-bound (mirrors identity.Service.SetRBACService/SetAuditWriter) because
// pharmacy.Service is constructed after patients.Service in app.go — optional and always-safe:
// UpdatePatient simply skips the recheck when nil (e.g. in a partially-wired test setup).
func (s *Service) SetPharmacyService(svc *pharmacy.Service) {
	s.pharmacy = svc
}

// RegisterPatientRequest is the input to RegisterPatient.
type RegisterPatientRequest struct {
	FullName             string
	DOB                  *time.Time
	Sex                  string
	Phone                string
	IDNumber             string
	IdentificationType   string
	SHABeneficiaryNumber string
	PhotoURL             string
	Address              string
	NextOfKin            string
	Allergies            []string
	OutletID             uuid.UUID
	// CRMConsent is the patient's agreement to join the customer list for receipts and
	// statements. Only then are their name and phone sent to the CRM.
	CRMConsent bool
}

// RegisterPatient creates a new Patient with a sequence-allocated MRN.
func (s *Service) RegisterPatient(ctx context.Context, tenantID uuid.UUID, req RegisterPatientRequest) (*ent.Patient, error) {
	p, _, err := s.RegisterPatientWithCRMLink(ctx, tenantID, req)
	return p, err
}

// RegisterPatientWithCRMLink is RegisterPatient that also reports what happened to the CRM
// link, so the caller can tell the user when a consenting patient could not be linked.
func (s *Service) RegisterPatientWithCRMLink(ctx context.Context, tenantID uuid.UUID, req RegisterPatientRequest) (*ent.Patient, CRMLinkResult, error) {
	p, err := s.registerPatient(ctx, tenantID, req)
	if err != nil {
		return nil, CRMLinkResult{}, err
	}
	p, link := s.linkToCRM(ctx, tenantID, p)
	return p, link, nil
}

func (s *Service) registerPatient(ctx context.Context, tenantID uuid.UUID, req RegisterPatientRequest) (*ent.Patient, error) {
	if req.FullName == "" {
		return nil, fmt.Errorf("patients: full_name is required")
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("patients: begin transaction: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	mrn, err := sequence.Next(ctx, tx, tenantID, sequence.KindMRN, "MRN", 6)
	if err != nil {
		return nil, fmt.Errorf("patients: allocate mrn: %w", err)
	}

	create := tx.Patient.Create().
		SetTenantID(tenantID).
		SetOutletID(req.OutletID).
		SetMrn(mrn).
		SetFullName(req.FullName).
		SetSex(req.Sex).
		SetPhone(req.Phone).
		SetIDNumber(req.IDNumber).
		SetIdentificationType(req.IdentificationType).
		SetShaBeneficiaryNumber(req.SHABeneficiaryNumber).
		SetPhotoURL(req.PhotoURL).
		SetAddress(req.Address).
		SetNextOfKin(req.NextOfKin)
	if req.DOB != nil {
		create = create.SetDob(*req.DOB)
	}
	if req.Allergies != nil {
		create = create.SetAllergyFlags(req.Allergies)
	}
	if req.CRMConsent {
		create = create.SetCrmConsentAt(time.Now())
	}

	p, err := create.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("patients: create patient: %w", err)
	}

	if pubErr := events.Publish(ctx, tx.OutboxEvent, tenantID, p.ID.String(), events.EventPatientCreated, patientCreatedPayload(p)); pubErr != nil {
		s.log.Warn("publish patient.created failed", zap.Error(pubErr))
	}

	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("patients: commit registration: %w", err)
	}
	return p, nil
}

// patientCreatedPayload is the hospital.patient.created payload: ids only, never the name, phone,
// email or anything clinical. A patient linked to the CRM also carries crm_contact_id; anyone who
// needs the name reads it from hospital-api or the CRM. Registration publishes inside the save
// transaction and links to the CRM after it commits, so a newly registered patient is usually
// unlinked here.
func patientCreatedPayload(p *ent.Patient) map[string]any {
	payload := map[string]any{
		"patient_id": p.ID.String(),
		"mrn":        p.Mrn,
		"outlet_id":  p.OutletID.String(),
	}
	if p.CrmContactID != nil && *p.CrmContactID != uuid.Nil {
		payload["crm_contact_id"] = p.CrmContactID.String()
	}
	return payload
}

// GetPatient fetches a patient by ID, tenant-scoped.
func (s *Service) GetPatient(ctx context.Context, tenantID, patientID uuid.UUID) (*ent.Patient, error) {
	return s.client.Patient.Query().
		Where(patient.ID(patientID), patient.TenantID(tenantID)).
		Only(ctx)
}

// ListPatientsRequest filters the patient search/list.
type ListPatientsRequest struct {
	Query  string // matches full_name/phone/id_number/mrn
	Limit  int
	Offset int
}

// ListPatients searches/lists patients for a tenant.
func (s *Service) ListPatients(ctx context.Context, tenantID uuid.UUID, req ListPatientsRequest) ([]*ent.Patient, error) {
	q := s.client.Patient.Query().Where(patient.TenantID(tenantID))
	if req.Query != "" {
		q = q.Where(patient.Or(
			patient.FullNameContainsFold(req.Query),
			patient.PhoneContainsFold(req.Query),
			patient.IDNumberContainsFold(req.Query),
			patient.MrnContainsFold(req.Query),
		))
	}
	limit := req.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	return q.Order(ent.Desc(patient.FieldCreatedAt)).Limit(limit).Offset(req.Offset).All(ctx)
}

// CheckInVisitRequest is the input to CheckInVisit.
type CheckInVisitRequest struct {
	PatientID      uuid.UUID
	OutletID       uuid.UUID
	VisitType      string // "OPD" | "IPD" — defaults to OPD
	ChiefComplaint string
	RegisteredBy   *uuid.UUID
}

// CheckInVisit opens a new PatientVisit episode of care for an already-registered patient.
func (s *Service) CheckInVisit(ctx context.Context, tenantID uuid.UUID, req CheckInVisitRequest) (*ent.PatientVisit, error) {
	if req.PatientID == uuid.Nil {
		return nil, fmt.Errorf("patients: patient_id is required")
	}
	// Confirm the patient exists in this tenant before opening a visit against it.
	if _, err := s.GetPatient(ctx, tenantID, req.PatientID); err != nil {
		return nil, fmt.Errorf("patients: patient not found: %w", err)
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("patients: begin transaction: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	visitNo, err := sequence.Next(ctx, tx, tenantID, sequence.KindVisitNumber, "V", 6)
	if err != nil {
		return nil, fmt.Errorf("patients: allocate visit_number: %w", err)
	}

	visitType := resolveVisitType(req.VisitType)

	create := tx.PatientVisit.Create().
		SetTenantID(tenantID).
		SetOutletID(req.OutletID).
		SetPatientID(req.PatientID).
		SetVisitNumber(visitNo).
		SetVisitType(visitType).
		SetChiefComplaint(req.ChiefComplaint)
	if req.RegisteredBy != nil {
		create = create.SetRegisteredBy(*req.RegisteredBy)
	}

	v, err := create.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("patients: create visit: %w", err)
	}

	s.chargeRegistrationFee(ctx, tx, tenantID, v, req.RegisteredBy)

	if pubErr := events.Publish(ctx, tx.OutboxEvent, tenantID, v.ID.String(), events.EventVisitAdmitted, map[string]any{
		"visit_id":     v.ID.String(),
		"patient_id":   v.PatientID.String(),
		"visit_number": v.VisitNumber,
		"outlet_id":    v.OutletID.String(),
	}); pubErr != nil {
		s.log.Warn("publish visit.admitted failed", zap.Error(pubErr))
	}

	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("patients: commit check-in: %w", err)
	}
	return v, nil
}

// GetVisit fetches a visit by ID, tenant-scoped.
func (s *Service) GetVisit(ctx context.Context, tenantID, visitID uuid.UUID) (*ent.PatientVisit, error) {
	return s.client.PatientVisit.Query().
		Where(patientvisit.ID(visitID), patientvisit.TenantID(tenantID)).
		Only(ctx)
}

// CancelVisit cancels a mis-registered/duplicate visit at any pre-terminal stage, waiving any
// pending charges on its account (mirrors lab.Service.CancelOrder/pharmacy.Service.
// CancelPrescription's own waive-pending-charges pattern). Closes PatientVisit.cancelled, the
// one dead visit-status value with an unambiguous, low-risk fix — dispensed/admitted are
// deliberately left untouched (admitted is reserved for Sprint 6 Inpatient; dispensed has no
// unambiguous terminal-state meaning without a larger visit-lifecycle redesign).
func (s *Service) CancelVisit(ctx context.Context, tenantID, visitID uuid.UUID, reason string) (*ent.PatientVisit, error) {
	visit, err := s.GetVisit(ctx, tenantID, visitID)
	if err != nil {
		return nil, fmt.Errorf("patients: visit not found: %w", err)
	}
	if visit.Status == patientvisit.StatusCompleted || visit.Status == patientvisit.StatusCancelled {
		return nil, fmt.Errorf("patients: a %s visit cannot be cancelled", visit.Status)
	}
	if s.billing != nil {
		if _, charges, aerr := s.billing.GetAccountByVisit(ctx, tenantID, visitID); aerr == nil {
			for _, c := range charges {
				if c.Status == billablecharge.StatusPending || c.Status == billablecharge.StatusInvoiced {
					if _, werr := s.billing.WaiveCharge(ctx, tenantID, c.ID); werr != nil {
						return nil, fmt.Errorf("patients: waive charge for cancelled visit: %w", werr)
					}
				}
			}
		}
		// aerr != nil (no account for this visit yet, e.g. billing disabled or the registration
		// fee failed to post) simply means nothing to waive — not a reason to block cancellation.
	}
	upd := s.client.PatientVisit.UpdateOneID(visitID).SetStatus(patientvisit.StatusCancelled)
	if reason != "" {
		complaint := visit.ChiefComplaint
		if complaint != "" {
			complaint += " | "
		}
		upd = upd.SetChiefComplaint(complaint + "Cancelled: " + reason)
	}
	return upd.Save(ctx)
}

// ListVisitsRequest filters the OPD queue.
type ListVisitsRequest struct {
	Status    string // empty = all open (not completed/cancelled), unless PatientID is set
	OutletID  *uuid.UUID
	PatientID *uuid.UUID // when set, returns the patient's FULL visit history (any status)
	Limit     int
}

// ListVisits returns the OPD queue for a tenant, optionally filtered by status/outlet — or, when
// PatientID is set, a specific patient's full visit history (every status, newest first, for the
// patient detail page) rather than just the open queue.
func (s *Service) ListVisits(ctx context.Context, tenantID uuid.UUID, req ListVisitsRequest) ([]*ent.PatientVisit, error) {
	q := s.client.PatientVisit.Query().Where(patientvisit.TenantID(tenantID))
	if req.PatientID != nil {
		q = q.Where(patientvisit.PatientID(*req.PatientID))
	}
	if req.Status != "" {
		q = q.Where(patientvisit.StatusEQ(patientvisit.Status(req.Status)))
	} else if req.PatientID == nil {
		q = q.Where(patientvisit.StatusNotIn(patientvisit.StatusCompleted, patientvisit.StatusCancelled))
	}
	if req.OutletID != nil {
		q = q.Where(patientvisit.OutletID(*req.OutletID))
	}
	limit := req.Limit
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	if req.PatientID != nil {
		// Chart history view: newest first, no acuity reordering — that's an OPD-queue concept.
		return q.Order(ent.Desc(patientvisit.FieldCreatedAt)).Limit(limit).All(ctx)
	}
	visits, err := q.WithTriageRecords().Order(ent.Asc(patientvisit.FieldCreatedAt)).Limit(limit).All(ctx)
	if err != nil {
		return nil, err
	}
	sortVisitsByAcuity(visits)
	return visits, nil
}

// sortVisitsByAcuity reorders the registered/triaged subsequence of an otherwise-FIFO visit list
// urgent-first, using each visit's latest TriageRecord.priority — a visit already past triage
// (in_examination and beyond) is left exactly where check-in order put it, since it no longer
// needs acuity-based queue placement. Every non-reorderable visit keeps its original slot; only
// the reorderable ones are redistributed among the positions they already occupied, so this never
// changes where a non-triage-bucket visit sits relative to its neighbours.
func sortVisitsByAcuity(visits []*ent.PatientVisit) {
	var positions []int
	var subset []*ent.PatientVisit
	for i, v := range visits {
		if v.Status == patientvisit.StatusRegistered || v.Status == patientvisit.StatusTriaged {
			positions = append(positions, i)
			subset = append(subset, v)
		}
	}
	if len(subset) < 2 {
		return
	}
	sort.SliceStable(subset, func(i, j int) bool {
		return acuityRank(latestTriagePriority(subset[i])) < acuityRank(latestTriagePriority(subset[j]))
	})
	for k, pos := range positions {
		visits[pos] = subset[k]
	}
}

// latestTriagePriority returns the priority string from the visit's latest (by taken_at)
// eager-loaded TriageRecord, or "" if the visit hasn't been triaged yet (still registered).
func latestTriagePriority(v *ent.PatientVisit) string {
	var latest *ent.TriageRecord
	for _, t := range v.Edges.TriageRecords {
		if latest == nil || t.TakenAt.After(latest.TakenAt) {
			latest = t
		}
	}
	if latest == nil {
		return ""
	}
	return latest.Priority
}

// acuityRank maps a free-form TriageRecord.priority value to a sort rank, lower = more urgent.
// TriageRecord.priority is deliberately free-form ("so a facility can adopt its own scale" per
// its own schema comment) — this defensively handles both the ESI-style numeric convention
// ("1".."5", 1=most urgent) documented there and hospital-ui's own triage form's word scale
// (routine|urgent|emergency). Anything unrecognized, including no triage at all yet, ranks last
// so it never jumps ahead of a genuinely triaged patient.
func acuityRank(priority string) int {
	switch strings.ToLower(strings.TrimSpace(priority)) {
	case "1", "emergency":
		return 0
	case "2", "urgent":
		return 1
	case "3":
		return 2
	case "4":
		return 3
	case "5", "routine":
		return 4
	default:
		return 99
	}
}

// CheckDuplicatesRequest is the input to CheckPossibleDuplicates.
type CheckDuplicatesRequest struct {
	FullName string
	Phone    string
	IDNumber string
}

// PatientSummary is a lightweight projection of a possibly-duplicate Patient, enough for a
// front-desk clerk to recognise "is this the same person" without a full patient fetch.
type PatientSummary struct {
	ID       uuid.UUID  `json:"id"`
	Mrn      string     `json:"mrn"`
	FullName string     `json:"full_name"`
	Phone    string     `json:"phone,omitempty"`
	IDNumber string     `json:"id_number,omitempty"`
	Dob      *time.Time `json:"dob,omitempty"`
}

// CheckPossibleDuplicates is a non-blocking pre-registration lookup: does a patient matching
// this name/phone/id_number already exist for this tenant? Queries the existing (tenant_id,phone)
// / (tenant_id,id_number) / (tenant_id,full_name) indexes — no new index needed. Called by the UI
// before the final "Register" submit, surfaced as a "continue anyway?" warning, never a hard
// block: a genuinely new patient who happens to share a name/phone with someone else must never
// be prevented from registering. Real merge of an actual duplicate is a separate, larger,
// not-yet-built follow-up (see mvp-gap-backlog-2026-09-02.md Sprint 1 item 4b).
func (s *Service) CheckPossibleDuplicates(ctx context.Context, tenantID uuid.UUID, req CheckDuplicatesRequest) ([]PatientSummary, error) {
	if req.FullName == "" && req.Phone == "" && req.IDNumber == "" {
		return nil, nil
	}
	var filters []predicate.Patient
	if req.Phone != "" {
		filters = append(filters, patient.PhoneEQ(req.Phone))
	}
	if req.IDNumber != "" {
		filters = append(filters, patient.IDNumberEQ(req.IDNumber))
	}
	if req.FullName != "" {
		filters = append(filters, patient.FullNameEqualFold(req.FullName))
	}
	matches, err := s.client.Patient.Query().
		Where(patient.TenantID(tenantID), patient.Or(filters...)).
		Limit(10).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("patients: check duplicates: %w", err)
	}
	out := make([]PatientSummary, 0, len(matches))
	for _, m := range matches {
		out = append(out, PatientSummary{ID: m.ID, Mrn: m.Mrn, FullName: m.FullName, Phone: m.Phone, IDNumber: m.IDNumber, Dob: m.Dob})
	}
	return out, nil
}

// UpdatePatientRequest is the input to UpdatePatient — every field is a pointer so only fields
// the caller actually sent are changed. `mrn`/`outlet_id`/`status` are deliberately not editable
// here: MRN is the sequence-generated business identifier, the registering outlet is historical,
// and status (active/inactive/merged) needs its own audited action, not a plain field edit.
type UpdatePatientRequest struct {
	FullName             *string
	DOB                  *time.Time
	Sex                  *string
	Phone                *string
	IDNumber             *string
	IdentificationType   *string
	SHABeneficiaryNumber *string
	PhotoURL             *string
	Address              *string
	NextOfKin            *string
	Allergies            *[]string
	// CRMConsent nil leaves consent as it is. True records consent (keeping the first consent
	// time) and links the patient if not linked yet. False withdraws it: the local link is
	// cleared, the CRM contact is left alone, and the withdrawal is written to the audit log.
	CRMConsent *bool
	// ActorID is the user making the change, for the audit log.
	ActorID uuid.UUID
}

// UpdatePatient applies a partial update to a patient's demographic/chart fields.
func (s *Service) UpdatePatient(ctx context.Context, tenantID, patientID uuid.UUID, req UpdatePatientRequest) (*ent.Patient, error) {
	p, _, err := s.UpdatePatientWithCRMLink(ctx, tenantID, patientID, req)
	return p, err
}

// UpdatePatientWithCRMLink is UpdatePatient that also reports what happened to the CRM link.
func (s *Service) UpdatePatientWithCRMLink(ctx context.Context, tenantID, patientID uuid.UUID, req UpdatePatientRequest) (*ent.Patient, CRMLinkResult, error) {
	existing, updated, err := s.updatePatient(ctx, tenantID, patientID, req)
	if err != nil {
		return nil, CRMLinkResult{}, err
	}
	if req.CRMConsent == nil {
		return updated, CRMLinkResult{Linked: updated.CrmContactID != nil}, nil
	}
	if !*req.CRMConsent {
		if existing.CrmConsentAt != nil || existing.CrmContactID != nil {
			s.recordConsentWithdrawal(ctx, tenantID, req.ActorID, existing, time.Now())
		}
		return updated, CRMLinkResult{}, nil
	}
	updated, link := s.linkToCRM(ctx, tenantID, updated)
	return updated, link, nil
}

func (s *Service) updatePatient(ctx context.Context, tenantID, patientID uuid.UUID, req UpdatePatientRequest) (*ent.Patient, *ent.Patient, error) {
	existing, err := s.client.Patient.Query().
		Where(patient.ID(patientID), patient.TenantID(tenantID)).
		Only(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("patients: patient not found: %w", err)
	}
	upd := s.client.Patient.UpdateOneID(existing.ID)
	if req.FullName != nil {
		if *req.FullName == "" {
			return nil, nil, fmt.Errorf("patients: full_name cannot be empty")
		}
		upd = upd.SetFullName(*req.FullName)
	}
	if req.DOB != nil {
		upd = upd.SetDob(*req.DOB)
	}
	if req.Sex != nil {
		upd = upd.SetSex(*req.Sex)
	}
	if req.Phone != nil {
		upd = upd.SetPhone(*req.Phone)
	}
	if req.IDNumber != nil {
		upd = upd.SetIDNumber(*req.IDNumber)
	}
	if req.IdentificationType != nil {
		upd = upd.SetIdentificationType(*req.IdentificationType)
	}
	if req.SHABeneficiaryNumber != nil {
		upd = upd.SetShaBeneficiaryNumber(*req.SHABeneficiaryNumber)
	}
	if req.PhotoURL != nil {
		upd = upd.SetPhotoURL(*req.PhotoURL)
	}
	if req.Address != nil {
		upd = upd.SetAddress(*req.Address)
	}
	if req.NextOfKin != nil {
		upd = upd.SetNextOfKin(*req.NextOfKin)
	}
	if req.Allergies != nil {
		upd = upd.SetAllergyFlags(*req.Allergies)
	}
	if req.CRMConsent != nil {
		if *req.CRMConsent {
			// Keep the first consent time, it is the proof of when consent was given.
			if existing.CrmConsentAt == nil {
				upd = upd.SetCrmConsentAt(time.Now())
			}
		} else {
			upd = upd.ClearCrmConsentAt().ClearCrmContactID()
		}
	}
	updated, err := upd.Save(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("patients: update patient: %w", err)
	}

	if req.Allergies != nil && !allergyFlagsEqual(existing.AllergyFlags, *req.Allergies) {
		s.recheckOpenPrescriptions(ctx, tenantID, patientID, *req.Allergies)
	}
	return existing, updated, nil
}

// allergyFlagsEqual reports whether two allergy-flag sets are the same, order-insensitive.
func allergyFlagsEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]int, len(a))
	for _, v := range a {
		seen[v]++
	}
	for _, v := range b {
		seen[v]--
	}
	for _, count := range seen {
		if count != 0 {
			return false
		}
	}
	return true
}

// recheckOpenPrescriptions auto-triggers pharmacy.Service.RecheckInteractions for every
// pre-dispense prescription this patient still has open, whenever UpdatePatient changes their
// allergy flags — closing the wiring gap flagged in mvp-gap-backlog-2026-09-02.md Sprint 4 item 3
// (the recheck mechanism itself was already correct, it just never fired automatically on the
// upstream allergy change, only when someone manually triggered it on a specific prescription).
// Best-effort: never lets a recheck failure surface as an UpdatePatient error, same convention as
// every other post-save side effect in this codebase (chargeRegistrationFee etc.).
func (s *Service) recheckOpenPrescriptions(ctx context.Context, tenantID, patientID uuid.UUID, allergyFlags []string) {
	if s.pharmacy == nil {
		return
	}
	rxIDs, err := s.client.Prescription.Query().
		Where(
			prescription.TenantID(tenantID),
			prescription.PatientID(patientID),
			prescription.StatusIn(
				prescription.StatusPending, prescription.StatusFlagged, prescription.StatusPharmacistReview,
				prescription.StatusApproved, prescription.StatusLocked,
			),
		).
		IDs(ctx)
	if err != nil {
		s.log.Warn("allergy recheck: list open prescriptions failed", zap.Error(err))
		return
	}
	for _, rxID := range rxIDs {
		if _, _, rerr := s.pharmacy.RecheckInteractions(ctx, tenantID, rxID, allergyFlags); rerr != nil {
			s.log.Warn("allergy recheck: RecheckInteractions failed", zap.String("prescription_id", rxID.String()), zap.Error(rerr))
		}
	}
}

// RecordTriageRequest is the input to RecordTriage.
type RecordTriageRequest struct {
	VisitID            uuid.UUID
	TakenBy            uuid.UUID
	BPSystolic         *int
	BPDiastolic        *int
	TemperatureCelsius *float64
	PulseBPM           *int
	RespirationRate    *int
	SpO2Percent        *float64
	WeightKg           *float64
	HeightCm           *float64
	Priority           string
	Notes              string
}

// RecordTriage records a vitals/acuity reading for a visit and advances its status to
// "triaged" (unless the visit has already moved past that stage — a re-triage doesn't rewind
// the workflow).
func (s *Service) RecordTriage(ctx context.Context, tenantID uuid.UUID, req RecordTriageRequest) (*ent.TriageRecord, error) {
	visit, err := s.GetVisit(ctx, tenantID, req.VisitID)
	if err != nil {
		return nil, fmt.Errorf("patients: visit not found: %w", err)
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("patients: begin transaction: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	create := tx.TriageRecord.Create().
		SetTenantID(tenantID).
		SetVisitID(req.VisitID).
		SetTakenBy(req.TakenBy).
		SetPriority(req.Priority).
		SetNotes(req.Notes)
	if req.BPSystolic != nil {
		create = create.SetBpSystolic(*req.BPSystolic)
	}
	if req.BPDiastolic != nil {
		create = create.SetBpDiastolic(*req.BPDiastolic)
	}
	if req.TemperatureCelsius != nil {
		create = create.SetTemperatureCelsius(*req.TemperatureCelsius)
	}
	if req.PulseBPM != nil {
		create = create.SetPulseBpm(*req.PulseBPM)
	}
	if req.RespirationRate != nil {
		create = create.SetRespirationRate(*req.RespirationRate)
	}
	if req.SpO2Percent != nil {
		create = create.SetSpo2Percent(*req.SpO2Percent)
	}
	if req.WeightKg != nil {
		create = create.SetWeightKg(*req.WeightKg)
	}
	if req.HeightCm != nil {
		create = create.SetHeightCm(*req.HeightCm)
	}

	t, err := create.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("patients: create triage record: %w", err)
	}

	if next, ok := nextVisitStatusAfterTriage(visit.Status); ok {
		if _, err = tx.PatientVisit.UpdateOneID(req.VisitID).SetStatus(next).Save(ctx); err != nil {
			return nil, fmt.Errorf("patients: advance visit status: %w", err)
		}
	}

	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("patients: commit triage: %w", err)
	}
	return t, nil
}

// chargeRegistrationFee posts the tenant's configured registration/return-visit fee for a fresh
// check-in — best-effort: a tenant with no configured/active catalog row, or any billing
// failure, must never block check-in itself (mirrors this codebase's established "must never
// break the primary flow" convention, e.g. tenant.Syncer.ensureBillableItemsSeeded). Determines
// first-visit vs return-visit by counting the patient's OTHER visits (excluding the one just
// created, within the same transaction so the count can't race a concurrent check-in).
func (s *Service) chargeRegistrationFee(ctx context.Context, tx *ent.Tx, tenantID uuid.UUID, v *ent.PatientVisit, registeredBy *uuid.UUID) {
	if s.billing == nil {
		return
	}
	priorCount, err := tx.PatientVisit.Query().
		Where(patientvisit.TenantID(tenantID), patientvisit.PatientID(v.PatientID), patientvisit.IDNEQ(v.ID)).
		Count(ctx)
	if err != nil {
		s.log.Warn("registration fee: count prior visits failed", zap.Error(err))
		return
	}
	item, err := findActiveBillableItem(ctx, tx, tenantID, billableitemcatalog.DepartmentRecords, registrationAppliesTo(priorCount))
	if err != nil {
		return // nothing configured/active for this tenant — nothing to charge, not an error
	}
	if item.Price == nil || *item.Price <= 0 {
		return // priced elsewhere or free — nothing to post
	}
	req := billing.PostChargeRequest{
		PatientID: v.PatientID, VisitID: v.ID, SourceModule: "records", SourceRefID: &v.ID,
		Description: item.Name, Amount: *item.Price, BillableItemID: &item.ID,
	}
	if registeredBy != nil {
		req.CreatedByUser = *registeredBy
	}
	if _, err := s.billing.PostCharge(ctx, tx, tenantID, req); err != nil {
		s.log.Warn("registration fee: post charge failed", zap.Error(err))
	}
}

// registrationAppliesTo decides which BillableItemCatalog `applies_to` value governs the
// registration fee for a new visit, based on how many prior visits this patient already has
// (0 = their first ever visit). Pure/testable — the catalog lookup itself (including the "all"
// fallback for a tenant that hasn't configured a first/return-specific row) lives in
// findActiveBillableItem.
func registrationAppliesTo(priorVisitCount int) billableitemcatalog.AppliesTo {
	if priorVisitCount == 0 {
		return billableitemcatalog.AppliesToFirstVisit
	}
	return billableitemcatalog.AppliesToReturnVisit
}

// findActiveBillableItem looks up one active BillableItemCatalog row for a department, preferring
// an exact applies_to match and falling back to "all" when the tenant hasn't configured a more
// specific row. Returns an ent.IsNotFound-wrappable error when neither exists — callers must
// treat that as "nothing configured to charge here," not a real failure.
func findActiveBillableItem(ctx context.Context, tx *ent.Tx, tenantID uuid.UUID, dept billableitemcatalog.Department, appliesTo billableitemcatalog.AppliesTo) (*ent.BillableItemCatalog, error) {
	item, err := tx.BillableItemCatalog.Query().
		Where(billableitemcatalog.TenantID(tenantID), billableitemcatalog.DepartmentEQ(dept),
			billableitemcatalog.AppliesToEQ(appliesTo), billableitemcatalog.IsActive(true)).
		First(ctx)
	if err == nil {
		return item, nil
	}
	if !ent.IsNotFound(err) {
		return nil, err
	}
	return tx.BillableItemCatalog.Query().
		Where(billableitemcatalog.TenantID(tenantID), billableitemcatalog.DepartmentEQ(dept),
			billableitemcatalog.AppliesToEQ(billableitemcatalog.AppliesToAll), billableitemcatalog.IsActive(true)).
		First(ctx)
}

// resolveVisitType normalizes the requested visit type to a valid patientvisit.VisitType. Only
// an exact "IPD" match opts into inpatient; anything else (empty string, "OPD", or a garbage
// value) defaults to OPD, matching CheckInVisit's pre-extraction inline behaviour.
func resolveVisitType(reqVisitType string) patientvisit.VisitType {
	if reqVisitType == string(patientvisit.VisitTypeIPD) {
		return patientvisit.VisitTypeIPD
	}
	return patientvisit.VisitTypeOPD
}

// nextVisitStatusAfterTriage decides whether recording a triage reading should advance the
// visit's status to "triaged", and returns ok=false when it shouldn't. A re-triage on a visit
// that has already moved past the initial "registered" stage does not rewind the workflow — the
// caller leaves the visit's status untouched in that case.
func nextVisitStatusAfterTriage(current patientvisit.Status) (next patientvisit.Status, ok bool) {
	if current == patientvisit.StatusRegistered {
		return patientvisit.StatusTriaged, true
	}
	return "", false
}
