# Hospital API — Integration Guide

**Last updated:** 2026-09-02, later the same day (§1.5 extended — confirmed the exact asset-route
paths/auth bypass and two real `AssetReservation` gaps behind the shipped `equipment_asset_ids`
linkage design, see the section itself and `docs/architecture.md`'s "Biomedical Equipment / Asset
Integration" section). Previously updated the same day: §2A.1 and §2D.1
added — deepened ambulance billing linkage and the inter-facility referral/transfer shape, planned
design only, see the sections themselves and `docs/architecture.md`'s "Referral, Transfer & Ambulance
Billing" section. Previously updated
2026-08-29 (§1.7, §2C, §2D, §2E added after a KenyaEMR technical audit and a Kenya
national-HIE research pass, see `docs/kenyaemr-technical-reference.md` and `docs/compliance-kenya.md`
§9-10; later the same day, §1.1-1.3 and §2.1 flipped to "implemented" once Sprint 4/5-core actually
shipped — see the status note below)

> **Status note (2026-08-29):** the inventory-api and treasury-api S2S clients described in §1/§2
> are now implemented — `internal/modules/{inventory,treasury}/client.go`, built on
> `shared-service-client` (circuit breaker + retry + OTel), not a hand-rolled HTTP client like
> pos-api's `internal/modules/inventory/client.go` (that file's endpoint contracts were reused,
> its implementation pattern was not). Drug lookup/interaction-check (§1.1-1.2) and reservation
> consumption (§1.3) are exercised for real by Sprint 4's pharmacy module; invoice/payment-intent
> creation (§2.1) is exercised for real by Sprint 5 core's `billing.CollectCharge`. **Still not
> wired to any real flow**: the insurance eligibility/claim methods in §2.2 exist on the treasury
> client and the S2S routes exist treasury-api-side, but no hospital-api handler calls them from an
> actual dispense/billing flow yet — see the master plan's Known Gaps. Asset/blood-lot integrations
> (§1.5-1.6) and everything in §2A/2B remain unimplemented (Sprint 6+).

---

## 1. Inventory Service Integration

hospital-api is a thin client of `inventory-api` for anything drug/item-master related. It must
never store its own copy of drug classification, lot/expiry, or interaction rules.

### 1.1 Drug master lookup & classification

**Client:** `internal/modules/inventory/client.go` — `SearchItems` (added 2026-09-02, via
`shared-service-client`)
**Calls:** `GET /v1/{tenant}/inventory/items?type=DRUG&search=...&lean=1`, proxied to the
frontend via `GET /{tenant}/hospital/pharmacy/drug-search` so the New Prescription form's line
picker never needs its own inventory-api credentials.
**Reads:** `sku`, `name`, `generic_name`, `dosage_form`, `strength`, `drug_class`,
`is_controlled_substance`, `selling_price`, `available` (live stock preview).
**hospital-api stores:** free-text snapshot fields on `PrescriptionLine` (drug name, SKU, dose,
unit price) captured at prescribing time — never the live master row; a line can still be typed
by hand for a genuinely uncataloged item.
**Corrected 2026-09-02**: this section previously claimed a single-SKU lookup method
(`GET /v1/{tenant}/inventory/items/{sku}`) was already implemented — it was not; only the four
reservation/interaction-check methods existed. The search method above closes that gap for real.

### 1.2 Drug interaction / allergy check

**Calls:** `POST /v1/{tenant}/inventory/items/check-interactions` (same contract pos-api's
`CheckInteractions` already proves in production).
**Trigger:** every time a prescriber adds a line to a `Prescription`.
**Status (2026-08-29):** implemented — `pharmacy.CreatePrescription` calls this automatically and
flags the prescription for review on any finding (requires an explicit override reason to approve).

### 1.3 Lot/expiry-aware dispensing

**Calls:** `POST /v1/{tenant}/inventory/consumption` (FEFO lot consumption), reservations via
`POST /v1/{tenant}/inventory/reservations` + `/{id}/consume` — same contract as pos-api's pharmacy
checkout flow. `ConsumedLot` (lot number, expiry) is stored on `PrescriptionLine` as an audit
snapshot, not re-modeled locally.
**Status (2026-08-29):** implemented — `pharmacy.Dispense` calls the now-fixed FEFO-aware
`ConsumeReservation` (see the inventory-api fix in the migration plan's Phase 0) and stamps the
real lot/expiry it returns onto each dispensed line.

### 1.4 Stock/expiry alerts (consumed)

**Subscribes to:** `inventory.lot.expiry_warning`, `inventory.stock.low` — surfaced to pharmacy
staff via a dashboard alert, not re-published as a new event type.

### 1.5 Biomedical equipment / hospital assets (already built — reuse, don't rebuild)

**Discovery (2026-07-31):** `inventory-api` already has `Asset` and `AssetMaintenance` ent schemas
(`inventory-service/inventory-api/internal/ent/{asset,assetmaintenance}.go`) covering asset tag,
category, serial/model/manufacturer, purchase/current/salvage value, depreciation rate+method, KRA
capital-allowance class, location, `outlet_id`, assigned-to/custodian, optional link to an
inventory `Item`, status/condition, warranty expiry, and a full maintenance-schedule +
`AssetMaintenance` history (type, scheduled/completed dates, performed-by, cost, findings, downtime
hours). This is exactly a biomedical-equipment/hospital-bed/ambulance-as-capital-asset register.

**Calls:** `GET /v1/{tenant}/inventory/assets`, `GET /v1/{tenant}/inventory/assets/{id}`,
`GET/POST /v1/{tenant}/inventory/assets/{id}/maintenance` (exact paths TBD when inventory-api's
asset handlers are confirmed — coordinate with inventory-api's own `docs/integrations.md`).
hospital-api's UI surfaces this data as "Biomedical Equipment" and lets clinical staff see e.g.
"ventilator X is due for maintenance" — it does **not** own a parallel asset table. Depreciation
accounting for the same asset is already wired via `treasury-api`'s `FixedAssetDepreciation`
(references `asset_id`) — hospital-api never posts depreciation.

**Confirmed and shipped 2026-09-02 (path/auth detail, brought forward from Sprint 9).** A direct
read of inventory-api's own route table and middleware (not the plan above, the actual code)
confirmed the exact paths and access story the shipped `equipment_asset_ids` linkage on
`Bed`/`TheatreBooking`/`ICUEpisode` (a JSON array, not a single `asset_id`, and not on `Ward` — see
`docs/architecture.md`'s "Biomedical Equipment / Asset Integration" section for the full corrected
design) depends on:

- Every asset `GET` route (`/inventory/assets`, `/{id}`, and every detail-object list —
  `/maintenance`, `/transfers`, `/disposals`, `/insurance`, `/audits`, `/reservations`) is registered
  with no middleware at all — confirmed ungated by reading the route table directly.
- Every mutating asset route requires inventory-api's `fixed_assets` feature flag plus a real
  permission — **both are fully bypassed** for hospital-api's actual S2S caller, because
  `internal/modules/inventory/client.go` authenticates with the static `X-API-Key`
  (`INTERNAL_SERVICE_KEY`), and inventory-api's tenant-tree guard recognizes that exact key and
  injects `Claims{IsService: true, SubscriptionExempt: true}` rather than resolving a real user — both
  the permission gate and the feature gate short-circuit unconditionally on those two claim fields.
  Full detail and the reasoning for why this matters: `docs/architecture.md`'s new "Biomedical
  Equipment / Asset Integration" section.
- **Known gaps in `AssetReservation`** (relevant if the concurrent work reuses it for a time-bound
  equipment booking, e.g. an anaesthesia machine reserved for a theatre slot): `POST
  /inventory/assets/{id}/reservations` performs no overlap/conflict check against any existing
  reservation for the same asset and time window, and no route exists to transition a reservation's
  `status` past its default `pending` once created. Neither is fixed by this pass — hospital-api's own
  booking logic should not assume either protection exists yet. Full detail:
  `docs/architecture.md`'s Asset Integration section and `docs/sprints/sprint-7-theatre-icu.md`'s gap
  audit.

### 1.6 Blood-unit stock (lot-tracked, no bespoke blood inventory)

Physical blood bags are modeled as a short-shelf-life, lot-tracked item category
(`InventoryLot`) in inventory-api, the same mechanism already used for drug batch/expiry. hospital-api's
Blood Bank module (`DonorRecord`, `CrossmatchRequest`, `TransfusionRecord`) references `lot_id` for
the physical unit and calls the same consumption/reservation endpoints pharmacy dispensing uses —
no second inventory system for blood.

### 1.7 Commodity/stock national reporting (future, explicitly out of scope now)

**Finding (2026-08-29):** Kenya's national medical-supplies parastatal (KEMSA) runs its own
integrated Logistics Management Information System ("i-LMIS", covering roughly 8,500 of Kenya's
~9,500 facilities), and a separate, legally-defined National Logistics Management Information
Services Platform is described in the draft Digital Health (Data Exchange) Regulations
(`docs/compliance-kenya.md` §9) that suppliers must report into, directly or via an interoperable
system. Neither is integrated with inventory-api today, and a technical audit of KenyaEMR's own
commodity module (a fork of the generic OpenMRS stock-management module) found no confirmed
integration between it and KEMSA's system either, these remain two separate, unlinked systems in the
market this platform is entering. This is a future integration point for inventory-api, deferred, not
silently dropped, since inventory-api already owns drug/lot data for the whole Codevertex platform
and would be the natural single point of integration if this is ever built.

---

## 2A. Logistics Service Integration — Ambulance & Emergency Dispatch

**ADR (2026-07-31):** Ambulance dispatch is a **thin reference into logistics-api**, not a new
fleet/dispatch/pricing engine inside hospital-api. Kenyan private-ambulance pricing (researched this
round) is a fixed call-out fee plus a per-km rate from base→call-out→hospital→return-to-base —
this maps exactly to logistics-api's existing `PricingRule` (`rule_type: "distance"`,
`distance_tiers` JSON). logistics-api's `Task.task_type` is a free-form string field (documented
values: `food_delivery | retail_delivery | outlet_transfer | commercial_courier | drop_shipping |
pickup | return | ride`) — adding `ambulance_dispatch` requires **zero schema/migration change** in
logistics-api, exactly the additive-metadata approach preferred over a new table.

**Flow:**
```
1. hospital-api calls POST /v1/{tenant}/tasks on logistics-api (S2S via shared/service-client)
   { task_type: "ambulance_dispatch", source_service: "hospital-service", pickup_location, ... }
2. logistics-api assigns a FleetMember tagged "ambulance" (specialization_tags), returns task_id
3. hospital-api stores logistics_task_id on its own AmbulanceBooking row (reference only)
4. hospital-api subscribes to logistics.task.assigned / logistics.task.completed for status updates
5. Billing: the distance-based fare from the completed task is passed to treasury-api as a line
   item on the patient's invoice, same as any other billable service (see § 2.1)
```

**Optional (Phase 3+):** a recurring "ambulance membership" product (individual/family annual plan,
mirroring St John Kenya's existing model) — billed as a treasury-api recurring/subscription charge,
not a new billing engine.

**hospital-api does NOT**: store rider/vehicle profiles, dispatch task lifecycle, or pricing rules —
all of that stays in logistics-api exactly as it does for every other service that dispatches tasks
(ordering-backend, pos-api).

### 2A.1 Billing linkage (2026-09-02, planned, additive)

**The gap**: `ambulance_booking.fare_amount` (step 5 above) previously had nowhere real to go once
known — it was never actually posted as a `BillableCharge`. Confirmed via research: St John Kenya runs
a distinct, named "Patient Transfers" service line separate from its Emergency Ambulance call-out and
membership products, corroborating that an inter-facility patient transfer is operationally distinct
from a standalone call-out in the Kenyan private ambulance market, independent of pricing. General
(non-Kenya-specific) EMS billing literature describes hospital-to-hospital transport of an
already-admitted inpatient as typically billed to the transferring/receiving facility rather than
directly to the patient, a materially different flow from a standalone community call. See
`docs/architecture.md`'s "Referral, Transfer & Ambulance Billing" section for the full sourcing.

**Design**: `AmbulanceBooking` gains `patient_account_id`, `billable_charge_id`, `referral_id`, and
`patient_transfer_id` (all nullable, see `erd.md`).

- If the booking belongs to a patient with an open `PatientAccount` (an admitted inpatient being
  transferred, or an OPD patient whose visit already opened an account), the fare posts as a normal
  `BillableCharge` (`department: "ambulance"`, `source_module: "ambulance"`,
  `source_reference_id: ambulance_booking.id`) onto that SAME account once the completed task returns
  a fare, exactly like step 5 already says, just now with a real, wired posting step instead of a
  dead-end field.
- If the booking is a standalone call-out with no prior registration (`patient_visit_id` stays
  nullable for exactly this reason), `patient_account_id`/`billable_charge_id` stay null unless/until
  the patient is later registered and the charge is posted retroactively. A call that never becomes a
  hospital-api patient record (dispatched but the patient ends up elsewhere, or a pure community
  call-out the ambulance operator bills directly) simply never gets these fields populated — hospital-api
  does not force every booking into a ledger it may not belong in.
- `referral_id` / `patient_transfer_id` link the booking back to whichever inter-facility referral or
  transfer (see §2D and `docs/sprints/sprint-6-inpatient.md`) required the ambulance leg, when
  applicable.
- **Not confirmed**: a distinct "referral coordination" or "transfer administrative" fee separate from
  the transport fare itself, in Kenyan private/faith-based facility billing practice. No source for
  this was found. If a tenant wants one, it is an ordinary tenant-configured `BillableItemCatalog` row
  (e.g. `department: "records"`, code `REFERRAL_COORDINATION_FEE`), not a new schema concept.

---

## 2. Treasury Service Integration

hospital-api never owns financial documents or insurance data — treasury-api is the system of
record for money and tax, exactly as it is for every other Codevertex service.

### 2.1 Per-encounter billing

**Flow:**
```
1. hospital-api aggregates encounter charges (consultation fee, lab fee, drug dispense charge)
2. hospital-api calls treasury-api S2S: POST /api/v1/s2s/{tenant}/invoices
   (line items referencing inventory_item_id for drugs, flat fee codes for services)
3. treasury-api creates the Invoice, returns invoice_id
4. hospital-api stores invoice_id on the PatientVisit/Encounter as a reference
5. Patient pays via M-Pesa/card/insurance — treasury-api owns the payment intent lifecycle
```

**Status (2026-08-29):** implemented as the billing ledger's `collect` primitive rather than a
single end-of-encounter aggregation — see `docs/sprints/sprint-5-billing-insurance.md` and
`docs/architecture.md`'s "Distributed Billing & Patient Accounts". `billing.CollectCharge` creates
a real treasury invoice + payment intent per collection event (one or several pending charges
collected together), the same underlying S2S calls this flow describes.

### 2.2 SHA/SHIF/NHIF eligibility & claims (opt-in per tenant/service)

**Calls:** treasury-api's existing DAWA insurance connector — `ListPatientCoverages`,
`CheckInsuranceEligibility`, claim submission endpoints (`internal/modules/insurance/*` on
treasury-api) — same pattern as pos-api's `internal/modules/treasury/client.go`. **Not every
encounter requires this** — many clinical services do not carry insurance coverage or a fiscal
invoice; hospital-api gates the call on the service/tenant configuration, never fires it
unconditionally.
**Status (2026-08-29):** the client methods (`CheckEligibility`/`SubmitClaim`/`ListCoverages`/
`CreateCoverage`/`PollClaimStatus`) exist on `internal/modules/treasury/client.go` and the
treasury-api S2S routes exist (both shipped Phase 0), but **no hospital-api handler calls them from
an actual dispense/billing flow yet** — this is Sprint 5's remaining work, tracked in the master
migration plan's Known Gaps, not silently dropped.

### 2.3 KRA eTIMS transmission (opt-in per tenant/service)

**ADR (2026-07-31):** eTIMS/ETR-compliant invoicing is **opt-in**, not mandatory on every
billable clinical service. Facilities that are VAT/ToT-registered (or otherwise legally required
to issue a fiscal invoice for a given service) enable it per tenant/service in configuration;
treasury-api then follows its existing `pos.sale.finalized`-style flow (submit → `treasury.etims.invoice_transmitted`
→ consumer populates `etims_invoice_number`/`etims_qr_code_url` on the hospital-side record) —
hospital-api never calls the KRA API directly and never stores `ETIMS_*` credentials, mirroring the
eTIMS-ownership ADR already established in `pos-api/docs/integrations.md`.

**Wired end to end 2026-09-02**: `treasury.Client.SignSaleNow` (Source: `hospital_sale`) existed
since Phase 0 but had zero call sites — every hospital sale silently went unfiscalized. Now
called best-effort from `billing.Service.CollectCharge` and `CollectWalkInSale` (mirrors
pos-api's own synchronous sign-at-checkout pattern; a signing failure never undoes an
already-collected payment). Required a matching treasury-api fix: `s2sSignPOSSaleRequest` had
no `source` field at all, so a caller-supplied `hospital_sale` was silently dropped and every
sale defaulted to `pos_sale` attribution — fixed treasury-api-side the same day.

### 2.4 Taifa Care HMIS — confirmed technical contract (2026-08-29)

SHA's transition to Taifa Care HMIS (announced 2026-06-29, a roughly 90-day provider integration
window) means treasury-api's insurance connector needs a Taifa Care adapter in addition to whatever
NHIF/SHA API it already targets. **This stays a treasury-api enhancement, not hospital-api's job** —
hospital-api only ever calls treasury-api's stable internal contract (`CheckInsuranceEligibility`,
claim submit) regardless of which government system treasury-api talks to underneath.

A set of official DHA UAT API specifications (the "Kenya Digital Superhighway" project, saved in
full at `docs/sha-taifacare-api-specs/`) confirms the actual contract treasury-api's adapter needs to
implement:

- **Auth is two-layer and short-lived.** Basic Auth (credentials issued via the "AfyaLink" developer
  dashboard) against `GET /v1/hie-auth?key={consumer_key}` returns a JWT that expires after **20
  seconds**. treasury-api's adapter must fetch a fresh token immediately before each call, this is
  too short to cache.
- **Client Registry lookup returns encrypted PII.** `GET /v3/client-registry/fetch-client` (by
  identification type/number) returns a patient record with its PII field encrypted, decryptable
  only with a private key whose matching public key is registered on the AfyaLink dashboard. This is
  a real key-custody requirement (the private key must live in treasury-api's secrets store, never
  in hospital-api), not just a bearer-token integration.
- **Facility and practitioner verification are separate, queryable endpoints**:
  `GET /v1/facility-search?facility_code=` returns a facility's approval/operational status and
  license expiry; `GET /v1/practitioner-search?identification_type=&identification_number=` returns
  a practitioner's registration number and active status. These are worth using at onboarding time
  (validate a tenant's facility code, or a doctor's practising license before granting Consultation
  access), not only at claim-submission time.
- **Claims are submitted as a FHIR-style `Bundle`, not a bespoke JSON shape**: `POST
  /v1/shr-med/bundle`, `resourceType: "Bundle"`, `type: "message"`, with `entry` items for
  `Organization` (the facility, an `FID-xx-xxxxxx-x` style ID), `Coverage` (references the `Patient`,
  carries `schemeCategory: "SOCIAL HEALTH AUTHORITY"`), `Patient` (a Client Registry `CR...` ID), and
  `Claim` (`type`/`subType` such as `institutional`/`op`, a `diagnosis` code and display, one or more
  `item`s with a `productOrService` code like `SHA-02-005`, `quantity`, `unitPrice`, and a `total`).
- **Diagnosis coding is ICD-11**, confirmed by the sample claim's `"code": "1A00", "display":
  "Cholera"` (ICD-10's code for cholera is `A00`, not `1A00`). `docs/erd.md`'s
  `diagnosis_catalog_default.code` column, previously described as "ICD-10-ish", should be treated as
  ICD-11 going forward.
- **Claim submission is asynchronous.** The submit call returns a `mediator_id`, not a final
  adjudication, the caller polls `GET /v1/shr-med/claim-status?claim_id=&bundle_id=` for the result.
- **Not confirmed by these specs**: the production base URL (both environments in the source docs
  point at the same `uat.dha.go.ke` host), the exact DHA software-certification workflow (see §2.5),
  rate limits, and whether the `agent` field (examples show `"SAFARICOM-CONSORTIUM-SANDBOX"`) implies
  integration must route through a sanctioned aggregator rather than direct-to-DHA. Confirm the
  access model with DHA before building against a direct-access assumption.

Until the Taifa Care adapter ships, hospital-api should support a manual/CSV claim-upload fallback so
facilities aren't blocked.

### 2.5 DHA Software Certification — a separate, legal gate (not a technical integration)

Distinct from the data-exchange contract in §2.4: under the Digital Health Act 2023 and its 2025
implementing regulations, a healthcare provider may not legally use a digital health solution that
has not been certified by the Digital Health Agency (DHA). This applies to hospital-api and
hospital-ui directly, not only to treasury-api's insurance connector, a tenant cannot go live against
national health systems on an uncertified build regardless of whether the Taifa Care adapter above is
technically complete. Certification also carries its own technical requirements beyond the claims API
(HL7 FHIR R4 conformance, national terminology mapping, a minimum 20-year audit-log retention, a
48-hour DHA breach-notification clock separate from the ODPC's 72-hour one). Full detail, including
which parts of this are confirmed law versus still-unverified vendor commentary, lives in
`docs/compliance-kenya.md` §4. This is a Sprint 12 (`docs/sprints/sprint-12-compliance-hardening.md`)
concern, not a Sprint 5 one.

---

## 2B. KHIS/DHIS2 Aggregate Reporting Integration

**ADR (2026-07-31):** Kenya's Health Information Systems Interoperability Framework (KHISIF)
requires facilities — especially public and donor-funded ones running ART/TB/immunization
programmes — to submit aggregate health indicators to the national KHIS (powered by DHIS2) via the
**ADX (Aggregate Data Exchange)** standard. This is **distinct from SHA/Taifa Care** (which is
insurance-claims reporting, owned by treasury-api) — KHIS reporting is public-health surveillance,
computed from hospital-api's own specialized-programme records (ANC, PNC, ART, TB, Immunization).

**Scope (Phase 2, Sprint 10):** hospital-api computes the required indicator aggregates from its own
data on a schedule and exports them in ADX XML/JSON to the tenant-configured KHIS endpoint (or
provides a downloadable export for facilities that submit manually — many Kenyan facilities still do
this via the KHIS web UI directly). hospital-api does **not** implement the DHIS2 platform itself,
only the export side. Facility Master Facility List (MFL) code is stored as tenant metadata, not a
new schema table.

**External validation (2026-08-29):** DHA's own RMNCAH platform tender (see `docs/compliance-kenya.md`
§8) names DHIS2 as the specific national system a future AI-driven health platform will ingest
facility RMNCAH data from, and lists ANC coverage, skilled birth attendance, immunisation coverage,
and maternal/newborn mortality as the indicators it expects. That is the same target this ADX export
is already aimed at, so the design direction above stands confirmed rather than changed.

**Watch item, not current scope:** the same tender describes a future national platform that writes
data back into facility EMRs (point-of-care consultation transcription and clinical decision-support
flags, only after clinician review). If a national exchange DHIS2-adjacent platform ever calls
hospital-api directly rather than only receiving its exports, that implies an inbound API surface
(accept structured consultation data / clinical flags) in addition to the outbound export above. No
such platform exists yet to integrate against (DHA's own tender is procuring the team that will define
it), so this is a design note for whoever revisits this section once a real conformance suite is
published, not a Sprint 10 task.

---

## 2C. National Digital Health Infrastructure — Enterprise Service Bus & Shared Health Record (2026-08-29)

A direct read of the draft Digital Health (Data Exchange) Regulations, 2024 (full detail:
`docs/compliance-kenya.md` §9) describes the actual national architecture treasury-api's Taifa Care
adapter and hospital-api's own eventual DHA certification sit inside, beyond the raw claims API
already documented in §2.4. **This is drawn from a draft text not yet reconciled against the final
in-force regulation numbering** — treat the shape as directionally reliable, not as citable final
law.

**The Shared Health Record (SHR) carries a concrete engineering obligation worth designing toward
now**: a certified solution must push an update to the national SHR within **24 hours of a client
encounter**, with only a **7-day grace period for exceptional circumstances (the solution being
offline)**. The confirmed profile set this maps to is the **Kenya Patient Summary FHIR
Implementation Guide** (`docs/compliance-kenya.md` §10): Patient, Condition, MedicationStatement,
Encounter, Observation, Immunization, Claim, ClaimResponse, Coverage, ExplanationOfBenefit, and
MedicationDispense. This is Sprint 12 scope (compliance hardening), not Sprint 5, but the sprint's
task list should track it as a named requirement, not a vague "FHIR someday" note.

**A confirmed fee schedule exists for routing through the ESB**, separate from the DHA certification
fee already in `docs/compliance-kenya.md` §4: onboarding runs KES 2,000 to 100,000 by facility level,
an annual licence fee of KES 1,000 to 25,000, and a per-transaction fee (KES 10 to 2,000, scaled by
bill size) on every claim/bill routed through the bus. Worth factoring into treasury-api's own
insurance-connector cost model once the Taifa Care adapter is built, this is treasury-api's concern,
not hospital-api's, per the existing ownership split in §2.4.

## 2D. Community Health & e-Referral (design-forward note, 2026-08-29)

Kenya's community health layer, **eCHIS** (built on Medic's Community Health Toolkit, deployed to
roughly 100,000 Community Health Promoters nationally), is FHIR-compliant and explicitly intended to
**integrate directly with facility EMRs for referral coordination and defaulter tracing**, per the
Ministry's own published description. This makes hospital-api's `Referral` entity a genuine future
integration surface, not only an internal inter-department/inter-facility record. Separately, a
national e-Referral policy is still in stakeholder review, but its technical standard is already
being drafted as a Kenya Referral FHIR Implementation Guide, reusing the same `ServiceRequest`/`Task`
resource shapes as the other Kenya FHIR IGs. **Design implication**: no integration work is scheduled
now, but `Referral`'s field shape (`referred_to`, `reason`, `status`) should be kept easy to map onto
FHIR `ServiceRequest`/`Task` later, rather than designed in a way that would need a rewrite once a
concrete community-health or national referral integration becomes real work.

### 2D.1 Inter-facility referral and transfer shape (2026-09-02, planned, additive)

A client-facing engineer flagged that this design note, while directionally correct, had not yet been
turned into an actual field shape for a genuine inter-facility referral (patient physically leaves for
another facility), as opposed to the internal department hand-off `Referral` already covers well via
the visit status machine. This round did that, and separately designed the transfer concept (a
ward/bed move during an ongoing admission, or an inter-facility move of an active inpatient) that did
not exist in any form before. Full field lists: `erd.md`'s `referral` and new `patient_transfer` rows.
Full design reasoning and sourcing: `docs/architecture.md`'s "Referral, Transfer & Ambulance Billing"
section. Summary of what's new:

- `Referral` gains `referral_type` (`internal_department`|`inter_facility`), `referral_summary` (the
  letter's clinical content), `receiving_facility_name`/`receiving_facility_mfl_code`,
  `pre_referral_contact_confirmed`, an `ambulance_booking_id` link, and counter-referral fields
  (`counter_referral_received_at`/`_summary`/`_received_by`). All additive; existing rows and values
  are unaffected.
- A new `PatientTransfer` entity (not new fields on `Admission`, see the architecture doc for why)
  records both intra-facility ward/bed moves and inter-facility transfer-out events, with a
  `transfer_type` discriminator.
- Kenya's own 2014 national referral guideline (confirmed via two independent peer-reviewed adherence
  studies, see the architecture doc) requires a pre-transfer phone confirmation with the receiving
  facility and an appropriately-equipped ambulance for a transfer, which is exactly why
  `pre_referral_contact_confirmed` and the ambulance/transfer linkage fields exist, not invented
  requirements. The same research found real-world adherence to a written referral letter is weak
  (as low as ~48-49% even under active enforcement at one Kenyan teaching hospital), which is why the
  design allows a referral/transfer to progress on a phone-confirmed basis before a formal letter
  exists, rather than gating on one.
- Kenya's MOH 100 "Community Referral Form" (confirmed real, via the Ministry's own Department of
  Family Health) is the community-health-worker-to-facility referral, a different direction from a
  facility-to-facility referral and not to be conflated with the `referral_summary` letter content
  above. No confirmed MOH form number for a facility-to-facility referral letter was found this round.
- A national "Kenya Healthcare Referral Policy" is under active MOH stakeholder engagement (per a 2026
  KBC News report), updating rather than replacing the "still in stakeholder review" note already
  above. Its final content is not yet settled; nothing in this design assumes a specific outcome.

## 2E. Laboratory — national batch-referral workflow (design note, 2026-08-29)

A technical audit of KenyaEMR's real lab-manifest module found Kenya's dominant clinical EMR models
referred-out national testing (viral load, early-infant-diagnosis, TB) as a **batch courier-manifest
workflow**, not live analyzer/device integration: specimens are grouped into a manifest with
collection/dispatch dates and courier handoff details, then couriered to a centralized reference lab,
with results returned asynchronously against the manifest. This is a materially different, and likely
more realistic, integration target for Kenya than assuming every facility has an in-house analyzer
speaking HL7/ASTM. `sprint-3-laboratory.md`'s in-house result-entry design should sit alongside, not
replace, this manifest/batch-referral pattern once referred-out national testing is in scope, full
detail: `docs/kenyaemr-technical-reference.md` §8.

---

## 3. Auth Service Integration

Standard SSO pattern, identical to every sibling service:
- JWT validation via `shared-auth-client` (JWKS, RS256, audience `codevertex`).
- JIT user provisioning on first request with a valid token but no local user row
  (`internal/modules/identity`, `EnsureUserFromToken` — self-heals role assignment on every
  request, not just first creation).
- `GET /api/v1/{tenant}/hospital/auth/me` returns hospital-specific role + fine-grained
  `hospital.{module}.{action}` permissions, merged with the global JWT roles (Trinity Layer 3).

**Status (2026-08-01): SHIPPED.** JWKS validator + `RequireAuth` (`internal/app/app.go`), local
RBAC tables (`internal/modules/rbac`, ent schemas `HospitalPermission`/`HospitalRole`/
`RolePermission`/`UserRoleAssignment`), tenant/outlet sync with self-healing UUID-drift repoint
(`internal/modules/tenant/syncer.go`), `auth.user.*`/`auth.outlet.*` NATS event subscribers
(`internal/modules/identity`), and the full middleware chain (`RequireAuth` → `SubscriptionGate`
→ JIT → `TenantV2` → `OutletContext` → route) are all wired in `internal/http/router/router.go`.
`TenantV2` (httpware v0.19.1) runs report-only: a header or URL tenant that differs from the token's
is logged as `tenant mismatch (report-only)` and will be refused with 403 once the logs show no legitimate caller.
auth-service registers `hospital-ui` as an OAuth client and a `"hospital"` outlet use_case
(`ApplicableServices("hospital") -> ["hospital-api"]`) — outlet-sync events now actually reach
this service. **Update (2026-08-29):** the clinical ent schemas this section once described as
future work now exist (Patient/PatientVisit/TriageRecord/Referral/ExaminationRecord/
DiagnosisCatalog/LabOrder/Prescription/BillableCharge/etc., see `docs/migration-pos-pharmacy.md`
and `docs/sprints/`), and every Sprint 1-5-core endpoint is a real, permission-gated domain route
behind this plumbing — no longer just the placeholder `/ping`.

**Update (2026-08-30) — use-case-scoped provisioning.** `codevertex-demo` (and any tenant with
staff spanning several verticals) hosts every vertical's outlets and staff under ONE auth-api
tenant, and global SSO role names like `admin`/`superuser`/`manager`/`cashier`/`receptionist` are
reused verbatim by every vertical. The `auth.user.*` NATS consumers and the synchronous
`EnsureUserFromToken` JIT path both now gate provisioning through `identity.isHospitalRelevant`
before creating a `HospitalUser` row or assigning a role: trust a resolved outlet's `use_case`
exclusively when available (the local `Outlet` mirror only ever holds `hospital`-use-case
outlets — see `tenant.HospitalAcceptedUseCases`, the single definition both outlet-sync paths
share); otherwise trust only a role name unique to the hospital vertical
(`rbac.HasUnambiguousHospitalRole` — `doctor`/`clinician`/`physician`/`nurse`/`pharmacist`/
`records_clerk`) or a tenant whose own primary `use_case` is `"hospital"` (a genuine
single-vertical hospital tenant's founding admin, before any outlet exists). Platform owners
always bypass this gate. The same ambiguous-role problem existed one layer deeper, at
request-authorization time: `rbac.HasAnyPermissionViaGlobalRoles` (the `/auth/me`-style 3rd-tier
permission-check fallback) now also takes the caller's `outlet_use_case` JWT claim and blocks
immediately on a confirmed non-hospital value, independent of whatever rows exist locally.

**Update (2026-08-30) — real invite-staff flow + tenant-scoped identity fix.**
`identity.Service.InviteMember` (via the new `authapi.Client.InviteTenantMember`) calls auth-api's
S2S `POST /api/v1/s2s/tenants/{tenant_id}/members` — the SAME mechanism every other Codevertex
frontend's own staff-invite flow already uses (e.g. pos-api's `staff.go`), not a new identity
path. It finds-or-creates the auth-api account (returning a one-time temp password for a
brand-new one) and fires `auth.user.created`, which this service's own `identity/auth_events.go`
already consumes — inviting with the right hospital role name (or an `outlet_id` resolving to a
hospital outlet) is enough for the invitee's role to apply the moment they first log in; no
separate "pending role assignment" table was needed. Separately, `HospitalUser`'s identity model
was corrected: it's now unique per `(tenant_id, auth_service_user_id)` rather than globally
unique per auth user, so the same person can correctly hold a row in more than one hospital
tenant (see `docs/architecture.md`'s "User Management Module" section for the full writeup).

**Update (2026-08-30, later the same day) — per-user outlet enforcement.** `HospitalUserOutlet`
(new local junction table, same pattern already proven in pos-api/inventory-api/erp-api) now
gates non-HQ, non-platform-owner staff to only their assigned outlet(s); `OutletContextMiddleware`
enforces it and `auth.outlet.*`/`auth.user.*` events auto-reconcile assignments going forward.
Zero-assignment users remain unrestricted (progressive rollout — no lockout for existing staff
before an admin assigns anything). auth-api's own `TenantMembership.outlet_id` stays a single
nullable "default outlet" field and is still not enforced at that layer; this enforcement lives
entirely in hospital-api's own request path, same division of responsibility as the other
domain services above.

---

## 4. Subscriptions Service Integration

**Status (2026-08-01): SHIPPED.** `service_tag: "hospital"`, three tiers (`AFYA_CLINIC`,
`AFYA_FACILITY`, `AFYA_HOSPITAL`, + one-time perpetual licenses for Clinic/Facility + annual
support plans for all three) seeded in `subscriptions-service/subscriptions-api/cmd/seed/
plans_hospital.go`, matching `CODEVERTEX AFRICA HOSPITAL MANAGEMENT SYSTEMS PRICING MODEL.md`.
Full cross-service feature matrix per tier (clinical core every tier; `in_house_lab`,
`inpatient_module`, `controlled_substance_register`, `insurance_claims` from Facility;
`theatre_module`, `specialized_programmes`, `multi_branch`, `api_access`, ERP HR/payroll, and
logistics `ambulance_dispatch` at Hospital tier only, per the pricing doc) — see the file header
comment there for the full block-by-block breakdown. hospital-api's own consumer side
(`internal/platform/subscriptions/{client,gate,features}.go`) is wired: mutations-only
enforcement via `SubscriptionGate()` in the router chain, fails open on a subscriptions-api
lookup failure (never lock out an active tenant), matching every other domain service.

---

## 5. Notifications Service Integration

hospital-api never sends SMS/WhatsApp/email directly. It publishes outbox events; notifications-api
subscribes and renders the appropriate template:

| Event | Trigger | Notification |
|---|---|---|
| `hospital.appointment.reminder_due` | Scheduled job, N hours before an appointment | SMS/WhatsApp reminder |
| `hospital.lab_order.resulted` | Lab result entered | "Results ready" SMS to patient |
| `hospital.prescription.ready` | Pharmacy marks a prescription dispensed | "Prescription ready for collection" SMS |

Credit-gated SMS follows the same pattern notifications-api already uses for `isp.*`/`pos.*` events
(per-tenant SMS credit balance, Africa's Talking/Twilio providers).

---

## 5A. MarketFlow CRM Integration (November 2026)

marketflow-api owns customer identity, but a patient reaches it only with consent.

- **Consent.** Registering or updating a patient takes a `crm_consent` flag, stored as `crm_consent_at`. Without it the patient is never sent to the CRM. Only name and phone are shared. Clinical data, MRN and diagnoses never leave hospital-api.
- **Withdrawal.** Withdrawing consent removes the link and is written to the RBAC audit log as `patient.crm_consent_withdrawn`. There is no dedicated patient consent log yet.
- **Client.** `github.com/Bengo-Hub/shared-service-client/crm` (v0.5.0), configured with `MARKETFLOW_SERVICE_URL` (default `https://marketflowapi.codevertexafrica.com`) and `INTERNAL_SERVICE_KEY`.
- **Refusal versus outage.** A CRM answer of 400 or 422 is shown to the user. An outage (401, 403, 429, 5xx, no answer) saves the patient unlinked and a reconciler links it later. Registration never waits on the CRM.
- **Billing.** An invoice for a linked patient carries the CRM contact id as its customer id.
- **Patient events.** `hospital.patient.created` carries `patient_id`, `mrn` and `outlet_id`. For a patient linked to the CRM it adds `crm_contact_id`. It never carries the name (linked or not), a phone, an email or anything clinical; a consumer that needs the name reads it from hospital-api or the CRM. Registration writes the event in the same transaction as the patient and links to the CRM only after that commits, so most `patient.created` events are for a not yet linked patient and carry the three ids alone. No service consumes `hospital.patient.created` at present (notifications-api included), so dropping the name broke nothing.
- **Link check.** `GET /api/v1/s2s/{tenant}/crm-links/{contact_id}` (X-API-Key with `INTERNAL_SERVICE_KEY`; `{tenant}` is the UUID or slug) answers `{"referenced": true|false}`: whether any patient still carries that contact id. The id is matched in every tenant, not only the one asked: CRM contact ids are random UUIDs minted by marketflow, so a match anywhere is the same person, and a tenant mismatch can only answer "referenced", which keeps the contact. marketflow asks it when a person's details are erased elsewhere; patients are kept for the retention period, so a linked contact is stripped to a minimal record instead of deleted. A tenant the hospital has no local row for (unknown slug, or a UUID it does not hold, as after a tenant id drift) answers 404, which marketflow treats as "cannot answer" and keeps the contact. The answer is the flag only and the logs carry ids only.

---

## 6. Migration ADR — Pharmacy/Clinical Logic Currently in pos-api

**See the dedicated plan: [`docs/migration-pos-pharmacy.md`](migration-pos-pharmacy.md).**

**Decision (revised 2026-07-31):** All clinical/pharmacy workflow logic currently living in
`pos-service/pos-api` moves to hospital-api in full, once hospital-api reaches feature parity.
**No backward-compatibility shim is kept** — this is a clean cut, not a dual-write period. **pos-api
keeps no pharmacy logic at all, for any facility size** — a standalone chemist is simply
hospital-api's Pharmacy module used in isolation (see the migration doc § 6), not a separate
pos-api "Dawa" product. This corrects the original 2026-07-31 draft of this ADR, which incorrectly
proposed pos-api retain a standalone chemist product.

**Progress (2026-08-29):** hospital-api's Sprints 1-5-core were built to feature parity this
session (see `.claude/plans/pharmacy-to-hospital-service-migration-2026-08-29.md` for the full
phase-by-phase log). pos-api has NOT been touched — its pharmacy module remains fully intact until
the parity verification (Phase 8) and decisive removal (Phase 9) phases run, both still ahead.
