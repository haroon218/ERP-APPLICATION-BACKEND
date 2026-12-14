package sales

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Prescription is the doctor and patient of a sale of prescription or controlled medicines (X5, ADR-0048).
// It is kept with the invoice and prints on the receipt.
type Prescription struct {
	DoctorName   string `json:"doctor_name"`
	DoctorRegNo  string `json:"doctor_reg_no"`
	PatientName  string `json:"patient_name"`
	PatientPhone string `json:"patient_phone"`
	RxNo         string `json:"rx_no"`
	Notes        string `json:"notes"`
}

func (p *Prescription) trim() {
	for _, f := range []*string{&p.DoctorName, &p.DoctorRegNo, &p.PatientName, &p.PatientPhone, &p.RxNo, &p.Notes} {
		*f = strings.TrimSpace(*f)
	}
}

// checkPharmacy applies the pharmacy rules to a sale's items: a prescription medicine needs the doctor and the
// patient; a controlled one also the prescription number. It returns the drug details by item for the MRP check.
func checkPharmacy(ctx context.Context, tx pgx.Tx, preps []linePrep, rx *Prescription) (map[uuid.UUID]inventory.ItemPharma, error) {
	ids := make([]uuid.UUID, 0, len(preps))
	for _, p := range preps {
		ids = append(ids, p.item.ID)
	}
	ph, err := inventory.PharmaOf(ctx, tx, ids)
	if err != nil || len(ph) == 0 {
		return ph, err
	}
	if rx != nil {
		rx.trim()
	}
	var needRx, needNo []string
	for _, p := range preps {
		switch ph[p.item.ID].Schedule {
		case inventory.ScheduleControlled:
			needNo = append(needNo, p.item.Name)
			needRx = append(needRx, p.item.Name)
		case inventory.SchedulePrescription:
			needRx = append(needRx, p.item.Name)
		}
	}
	if len(needRx) > 0 && (rx == nil || rx.DoctorName == "" || rx.PatientName == "") {
		return nil, apperr.Validation("prescription_required", "%s needs a prescription: enter the doctor and the patient", strings.Join(needRx, ", "))
	}
	if len(needNo) > 0 && rx.RxNo == "" {
		return nil, apperr.Validation("prescription_number_required", "%s is a controlled medicine: enter the prescription number for the register", strings.Join(needNo, ", "))
	}
	return ph, nil
}

// checkMRP refuses a price above the medicine's maximum retail price (DRAP), per base unit, before discount.
func checkMRP(ph map[uuid.UUID]inventory.ItemPharma, item inventory.Item, price, factor dec.Decimal, lineNo int) error {
	p, ok := ph[item.ID]
	if !ok || p.MRP == nil || !factor.IsPositive() {
		return nil
	}
	if per := dec.Money(dec.Div(price, factor)); per.GreaterThan(*p.MRP) {
		return apperr.Validation("above_mrp", "line %d: %s cannot be sold above its maximum retail price of %s a unit (asked %s)",
			lineNo, item.Name, p.MRP.StringFixed(2), per.StringFixed(2))
	}
	return nil
}

func savePrescription(ctx context.Context, tx pgx.Tx, tenantID, companyID, invoiceID uuid.UUID, date time.Time, rx *Prescription, by any) error {
	if rx == nil || (rx.DoctorName == "" && rx.PatientName == "") {
		return nil
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO sales.prescriptions (invoice_id, tenant_id, company_id, doc_date, doctor_name, doctor_reg_no, patient_name, patient_phone, rx_no, notes, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		invoiceID, tenantID, companyID, date, rx.DoctorName, rx.DoctorRegNo, rx.PatientName, rx.PatientPhone, rx.RxNo, rx.Notes, by)
	return err
}

// PrescriptionOf returns the prescription kept with an invoice, if any.
func PrescriptionOf(ctx context.Context, tx pgx.Tx, invoiceID uuid.UUID) (*Prescription, error) {
	var p Prescription
	err := tx.QueryRow(ctx, `SELECT doctor_name, doctor_reg_no, patient_name, patient_phone, rx_no, notes FROM sales.prescriptions WHERE invoice_id = $1`, invoiceID).
		Scan(&p.DoctorName, &p.DoctorRegNo, &p.PatientName, &p.PatientPhone, &p.RxNo, &p.Notes)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return &p, err
}
