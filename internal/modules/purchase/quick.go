package purchase

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/tax"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// Capture holds how the second measure of a dual-unit item (pieces of goods bought by weight, or the
// weight of goods bought by piece) was captured on a receipt line.
type Capture struct {
	// CountMethod is weight_only (second measure not tracked on this line), sample (count a sample
	// and estimate the rest), full (everything was counted: Qty2), or vendor_std (the vendor's or
	// the item's standard conversion). Left empty it is inferred: sample when a sample is given,
	// full when Qty2 is given, else vendor_std.
	CountMethod string `json:"count_method"`
	// Qty2 is the full count in the item's secondary unit (method full).
	Qty2 dec.Decimal `json:"qty2"`
	// SampleQty pieces were counted and weighed SampleWeight (method sample). The weight is in the
	// item's own weight unit unless SampleWeightUom names another (e.g. "kg").
	SampleQty       dec.Decimal `json:"sample_qty"`
	SampleWeight    dec.Decimal `json:"sample_weight"`
	SampleWeightUom string      `json:"sample_weight_uom"`
	// StdQty2PerQty is the vendor's standard: secondary units per one base unit (method vendor_std).
	// Zero uses the item's own standard.
	StdQty2PerQty dec.Decimal `json:"std_qty2_per_qty"`
}

// QuickPurchaseLine is one item bought.
type QuickPurchaseLine struct {
	ItemID uuid.UUID `json:"item_id"`
	// Qty is in the unit given by UomID or Uom (a code such as "bag"); with neither, the item's
	// default purchase unit, else its base unit.
	Qty       dec.Decimal `json:"entered_qty"`
	UomID     uuid.UUID   `json:"entered_uom_id"`
	Uom       string      `json:"uom"`
	UnitPrice dec.Decimal `json:"unit_price"`
	// LineTotal, when given, is the amount of the line and the unit price is derived from it
	// ("10 kg for 10,000").
	LineTotal dec.Decimal `json:"line_total"`
	// LotNo names the lot of a lot-tracked item; empty generates one.
	LotNo      string     `json:"lot_no"`
	ExpiryDate *time.Time `json:"-"`
	// TaxGroupID sets the tax of the line. Nil resolves it (item, category, vendor, company
	// default); the zero uuid means no tax.
	TaxGroupID *uuid.UUID `json:"tax_group_id"`
	// Serials are the serial numbers / IMEIs of a serial-tracked item, one per base unit.
	Serials []string `json:"serials"`
	Capture
}

// QuickPurchaseInput is the Quick Purchase screen: what was bought, from whom, extra charges and
// how much was paid.
type QuickPurchaseInput struct {
	CompanyID   uuid.UUID `json:"company_id"`
	VendorID    uuid.UUID `json:"vendor_id"`
	WarehouseID uuid.UUID `json:"warehouse_id"`
	Date        time.Time `json:"-"`
	// DueDate of the unpaid part. Nil uses the vendor's credit days.
	DueDate   *time.Time          `json:"-"`
	VendorRef string              `json:"vendor_ref"`
	Notes     string              `json:"notes"`
	Lines     []QuickPurchaseLine `json:"lines"`
	Charges   []ChargeInput       `json:"charges"`
	// PricesIncludeTax says the prices include tax; nil uses the company setting.
	PricesIncludeTax *bool `json:"prices_include_tax"`
	// WithholdingCodeID sets the withholding deducted from the vendor. Nil uses the vendor's; the
	// zero uuid means none.
	WithholdingCodeID *uuid.UUID `json:"withholding_code_id"`
	// Payment nil buys on credit.
	Payment *PaymentInput `json:"payment"`
}

// PurchasedLine is a posted bill line.
type PurchasedLine struct {
	ID          uuid.UUID   `json:"id"`
	ItemID      uuid.UUID   `json:"item_id"`
	LotID       uuid.UUID   `json:"lot_id"`
	LotNo       string      `json:"lot_no,omitempty"`
	Qty         dec.Decimal `json:"qty"`        // base unit
	Qty2        dec.Decimal `json:"qty2"`       // secondary unit
	UnitPrice   dec.Decimal `json:"unit_price"` // without tax
	LineTotal   dec.Decimal `json:"line_total"` // without tax
	LandedCost  dec.Decimal `json:"landed_cost"`
	UnitCost    dec.Decimal `json:"unit_cost"` // per base unit, charges and tax that cannot be claimed back included
	TaxGroupID  uuid.UUID   `json:"tax_group_id"`
	TaxAmount   dec.Decimal `json:"tax_amount"`
	Withholding dec.Decimal `json:"withholding"`
}

// PurchaseResult is a posted purchase bill.
type PurchaseResult struct {
	BillID         uuid.UUID       `json:"id"`
	DocNo          string          `json:"doc_no"`
	JournalID      uuid.UUID       `json:"journal_id"`
	OpenItemID     uuid.UUID       `json:"open_item_id"`
	DueDate        time.Time       `json:"due_date"`
	Subtotal       dec.Decimal     `json:"subtotal"`
	Charges        dec.Decimal     `json:"charges_total"` // all charges, whoever is paid
	Tax            dec.Decimal     `json:"tax_total"`     // tax on the lines and the vendor's own charges
	Total          dec.Decimal     `json:"total"`         // the bill with tax: lines, the vendor's own charges and tax
	Withholding    dec.Decimal     `json:"withholding_total"`
	Payable        dec.Decimal     `json:"payable"` // what the purchase vendor is owed: Total − Withholding
	AdvanceApplied dec.Decimal     `json:"advance_applied"`
	Paid           dec.Decimal     `json:"paid_amount"`
	Open           dec.Decimal     `json:"open_amount"`
	PaymentID      uuid.UUID       `json:"payment_id"`
	VendorBalance  dec.Decimal     `json:"vendor_balance"`    // what we owe the vendor in total
	GRNIDs         []uuid.UUID     `json:"grn_ids,omitempty"` // receipts the bill covers (bills against receipts)
	Lines          []PurchasedLine `json:"lines"`
	LandedCosts    []LandedCost    `json:"landed_costs,omitempty"`
	Taxes          []tax.CodeTotal `json:"taxes,omitempty"` // tax per code
}

// QuickPurchase posts a purchase in one transaction: the bill, lots, stock in, the journal, the
// payable with its due date, advances the vendor holds, and the payment.
//
//	Dr Inventory (net line total + tax not recoverable + its share of charges) · Dr Input Tax
//		/ Cr AP vendor (gross) · Cr AP or Cash for charges paid to others
//	withholding: Dr AP vendor / Cr Withholding Tax Payable
//	then, if paid: Dr AP vendor / Cr Cash or Bank (acct.PostPayment)
func (s *Service) QuickPurchase(ctx context.Context, in QuickPurchaseInput) (PurchaseResult, error) {
	var out PurchaseResult
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = QuickPurchaseTx(ctx, tx, in)
		return err
	})
	return out, err
}

// received is a receipt line converted to base units with its second measure captured.
type received struct {
	Item      inventory.Item
	UomID     uuid.UUID
	Factor    dec.Decimal
	Qty       dec.Decimal
	Qty2      dec.Decimal
	Avg       dec.Decimal // secondary per base, for the lot
	Method    string
	LotID     uuid.UUID
	LotNo     string
	UnitPrice dec.Decimal
	LineTotal dec.Decimal
}

// sampleAvg turns "SampleQty pieces weigh SampleWeight" into secondary units per base unit.
func sampleAvg(ctx context.Context, tx pgx.Tx, item inventory.Item, c Capture) (dec.Decimal, error) {
	if !c.SampleQty.IsPositive() || !c.SampleWeight.IsPositive() {
		return dec.Zero, apperr.Validation("sample_required", "item %s: give the sample count and its weight", item.Name)
	}
	base, err := loadUomInfo(ctx, tx, item.BaseUomID)
	if err != nil {
		return dec.Zero, err
	}
	sec, err := loadUomInfo(ctx, tx, item.SecondaryUomID)
	if err != nil {
		return dec.Zero, err
	}
	// The weight side is the base unit unless the item is stocked by count.
	weightIsBase := base.Category != "count" && base.Category != "pack"
	wu := base
	if !weightIsBase {
		wu = sec
	}
	if c.SampleWeightUom != "" {
		uid, err := inventory.UomID(ctx, tx, c.SampleWeightUom)
		if err != nil {
			return dec.Zero, err
		}
		if wu, err = loadUomInfo(ctx, tx, uid); err != nil {
			return dec.Zero, err
		}
		switch wu.Category {
		case base.Category:
			weightIsBase = true
		case sec.Category:
			weightIsBase = false
		default:
			return dec.Zero, apperr.Validation("uom_not_convertible", "item %s: the sample cannot be weighed in %s", item.Name, c.SampleWeightUom)
		}
	}
	if weightIsBase {
		w := c.SampleWeight.Mul(wu.Factor).Div(base.Factor)
		return dec.Cost(dec.Div(c.SampleQty, w)), nil
	}
	w := c.SampleWeight.Mul(wu.Factor).Div(sec.Factor)
	return dec.Cost(dec.Div(w, c.SampleQty)), nil
}

// receive converts an entered quantity to base units and captures the second measure.
func receive(ctx context.Context, tx pgx.Tx, item inventory.Item, qty dec.Decimal, uomID uuid.UUID, uom string, c Capture) (received, error) {
	r := received{Item: item}
	if !qty.IsPositive() {
		return r, apperr.Validation("bad_qty", "item %s: quantity must be greater than zero", item.Name)
	}
	var err error
	if r.UomID, err = resolveUom(ctx, tx, item, uomID, uom); err != nil {
		return r, err
	}
	if !item.Dual() {
		conv, err := inventory.ToBase(ctx, tx, item, dec.Zero, qty, r.UomID)
		r.Qty, r.Factor = conv.Qty, conv.Factor
		return r, err
	}
	r.Method = c.CountMethod
	if r.Method == "" {
		switch {
		case c.SampleQty.IsPositive() && c.SampleWeight.IsPositive():
			r.Method = "sample"
		case c.Qty2.IsPositive():
			r.Method = "full"
		default:
			r.Method = "vendor_std"
		}
	}
	avg := item.StdQty2PerQty
	switch r.Method {
	case "sample":
		if avg, err = sampleAvg(ctx, tx, item, c); err != nil {
			return r, err
		}
	case "vendor_std":
		if c.StdQty2PerQty.IsPositive() {
			avg = c.StdQty2PerQty
		}
	case "full":
		if !c.Qty2.IsPositive() {
			return r, apperr.Validation("qty2_required", "item %s: give the full count", item.Name)
		}
	case "weight_only":
	default:
		return r, apperr.Validation("bad_count_method", "unknown count method %q (use weight_only, sample, full or vendor_std)", r.Method)
	}
	conv, err := inventory.ToBase(ctx, tx, item, avg, qty, r.UomID)
	if err != nil {
		return r, err
	}
	r.Qty, r.Qty2, r.Factor, r.Avg = conv.Qty, conv.Qty2, conv.Factor, avg
	if conv.ViaSecondary {
		return r, nil // entered in the secondary unit: that amount is the second measure
	}
	switch r.Method {
	case "full":
		r.Qty2 = dec.Qty(c.Qty2)
		r.Avg = dec.Cost(dec.Div(r.Qty2, r.Qty))
	case "weight_only":
		r.Qty2, r.Avg = dec.Zero, dec.Zero
	default:
		if r.Qty2, err = inventory.RoundQty(ctx, tx, r.Qty.Mul(avg), item.SecondaryUomID); err != nil {
			return r, err
		}
	}
	return r, nil
}

// ensureLot finds or creates the lot of a receipt line of a lot-tracked item.
func ensureLot(ctx context.Context, tx pgx.Tx, companyID, vendorID uuid.UUID, srcType string, srcID uuid.UUID, r *received, lotNo string, expiry *time.Time) error {
	if r.Item.Tracking != "lot" {
		return nil
	}
	if r.Item.HasExpiry && expiry == nil {
		return apperr.Validation("expiry_required", "item %s needs an expiry date", r.Item.Name)
	}
	var err error
	if r.LotID, err = inventory.EnsureLot(ctx, tx, inventory.LotInput{
		CompanyID: companyID, ItemID: r.Item.ID, LotNo: lotNo, VendorID: vendorID, SourceType: srcType, SourceID: srcID,
		ExpiryDate: expiry, AvgQty2PerQty: r.Avg,
	}); err != nil {
		return err
	}
	return tx.QueryRow(ctx, `SELECT lot_no FROM inventory.lots WHERE id = $1`, r.LotID).Scan(&r.LotNo)
}

// price works out the amount and unit price of a line from what was entered.
func price(itemName string, qty, unitPrice, lineTotal dec.Decimal) (dec.Decimal, dec.Decimal, error) {
	if unitPrice.IsNegative() || lineTotal.IsNegative() {
		return dec.Zero, dec.Zero, apperr.Validation("bad_price", "item %s: price cannot be negative", itemName)
	}
	if lineTotal.IsPositive() {
		total := dec.Money(lineTotal)
		return total, dec.Cost(dec.Div(total, qty)), nil
	}
	return dec.Money(qty.Mul(unitPrice)), dec.Cost(unitPrice), nil
}

// QuickPurchaseTx is QuickPurchase inside the caller's transaction.
func QuickPurchaseTx(ctx context.Context, tx pgx.Tx, in QuickPurchaseInput) (PurchaseResult, error) {
	var out PurchaseResult
	id, companyID, err := scope(ctx, in.CompanyID)
	if err != nil {
		return out, err
	}
	if len(in.Lines) == 0 {
		return out, apperr.Validation("lines_required", "add at least one item")
	}
	date := orToday(in.Date)
	v, err := loadVendor(ctx, tx, companyID, in.VendorID)
	if err != nil {
		return out, err
	}
	warehouseID, err := defaultWarehouse(ctx, tx, companyID, in.WarehouseID)
	if err != nil {
		return out, err
	}
	due := date.AddDate(0, 0, v.CreditDays)
	if in.DueDate != nil {
		due = dateOnly(*in.DueDate)
		if due.Before(date) {
			return out, apperr.Validation("bad_due_date", "the due date cannot be before the purchase date")
		}
	}
	billID := ids.New()
	docNo, err := numbering.Next(ctx, tx, companyID, "purchase.vendor_bill", "BILL")
	if err != nil {
		return out, err
	}

	// Tax: whether prices include it, and the withholding deducted from the vendor.
	rz, err := tax.NewResolver(ctx, tx, companyID, tax.Purchase, date)
	if err != nil {
		return out, err
	}
	inclusive := rz.Inclusive(in.PricesIncludeTax)
	wh, err := rz.Withholding(ctx, v.ID, in.WithholdingCodeID)
	if err != nil {
		return out, err
	}

	// Lines: units, second measure, lots, amounts, tax.
	recs := make([]received, len(in.Lines))
	lineIDs := make([]uuid.UUID, len(in.Lines))
	inputs := make([]tax.LineInput, len(in.Lines))
	groups := make([]uuid.UUID, len(in.Lines))
	for i, l := range in.Lines {
		item, err := inventory.GetItem(ctx, tx, l.ItemID)
		if err != nil {
			return out, err
		}
		if item.CompanyID != companyID {
			return out, apperr.NotFound("item")
		}
		if !item.Stocked() {
			return out, apperr.Validation("not_stocked", "item %s does not hold stock: record it as an expense instead", item.Name)
		}
		r, err := receive(ctx, tx, item, l.Qty, l.UomID, l.Uom, l.Capture)
		if err != nil {
			return out, err
		}
		if r.LineTotal, r.UnitPrice, err = price(item.Name, l.Qty, l.UnitPrice, l.LineTotal); err != nil {
			return out, err
		}
		if err := ensureLot(ctx, tx, companyID, v.ID, SrcVendorBill, billID, &r, l.LotNo, l.ExpiryDate); err != nil {
			return out, err
		}
		rv, err := rz.Line(ctx, tax.LineRef{ItemID: item.ID, CategoryID: item.CategoryID, PartyID: v.ID, GroupID: l.TaxGroupID})
		if err != nil {
			return out, err
		}
		inputs[i], groups[i] = rv.Input(r.LineTotal, inclusive), rv.GroupID
		lineIDs[i] = ids.New()
		recs[i] = r
	}
	calc := tax.Calc(inputs, rz.Mode(inclusive, wh))
	alloc := make([]allocLine, len(recs))
	subtotal := dec.Zero
	for i := range recs {
		r := &recs[i]
		if net := calc.Lines[i].Net; !net.Equal(r.LineTotal) { // the price included tax
			r.LineTotal, r.UnitPrice = net, dec.Cost(dec.Div(net, in.Lines[i].Qty))
		}
		alloc[i] = allocLine{LineID: lineIDs[i], Item: r.Item, LotID: r.LotID, Qty: r.Qty, LineTotal: r.LineTotal}
		subtotal = subtotal.Add(r.LineTotal)
	}

	// Charges: every share goes into the cost of the goods coming in.
	plans, err := planCharges(ctx, tx, companyID, rz, v, alloc, in.Charges)
	if err != nil {
		return out, err
	}
	landed := make([]dec.Decimal, len(recs))
	ownNet, ownTax, allCharges := dec.Zero, dec.Zero, dec.Zero
	for _, p := range plans {
		for i := range recs {
			landed[i] = landed[i].Add(p.Amounts[i])
		}
		allCharges = allCharges.Add(p.Net)
		if p.Payee.ID == v.ID {
			ownNet, ownTax = ownNet.Add(p.Net), ownTax.Add(p.Tax)
		}
	}
	billTax := calc.Tax.Add(ownTax)
	total := subtotal.Add(ownNet).Add(billTax)
	wht := calc.Withholding
	var whtCode uuid.UUID
	if wh != nil {
		whtCode = wh.CodeID
	}

	if err := insertBill(ctx, tx, id, billHeader{
		ID: billID, CompanyID: companyID, DocNo: docNo, Date: date, Kind: "quick", VendorID: v.ID, WarehouseID: warehouseID,
		VendorRef: in.VendorRef, DueDate: due, Subtotal: subtotal, Freight: ownNet, Tax: billTax, WHT: wht, Total: total,
		Inclusive: inclusive, WHTCodeID: whtCode, Notes: in.Notes,
	}); err != nil {
		return out, err
	}

	moves := make([]inventory.Move, len(recs))
	jl := make([]acct.Line, 0, len(recs)+len(plans)+4)
	for i, r := range recs {
		l, lt := in.Lines[i], calc.Lines[i]
		var sq, sw *dec.Decimal
		if r.Method == "sample" {
			sq, sw = &l.SampleQty, &l.SampleWeight
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO purchase.vendor_bill_lines (id, tenant_id, company_id, vendor_bill_id, line_no, item_id, lot_id, entered_qty, entered_uom_id,
				uom_factor, qty, qty2, unit_price, line_total, landed_cost, count_method, sample_qty, sample_weight,
				tax_group_id, tax_amount, tax_recoverable, wht_amount)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22)`,
			lineIDs[i], id.TenantID, companyID, billID, i+1, r.Item.ID, r.LotID, dec.Qty(l.Qty), r.UomID, dec.Cost(r.Factor), r.Qty, r.Qty2,
			r.UnitPrice, r.LineTotal, landed[i], nullStr(r.Method), sq, sw,
			nullUUID(groups[i]), lt.Tax, lt.Recoverable, lt.Withholding); err != nil {
			return out, err
		}
		// Tax that cannot be claimed back is part of what the goods cost.
		value := r.LineTotal.Add(lt.NonRecoverable).Add(landed[i])
		moves[i] = inventory.Move{
			Date: date, ItemID: r.Item.ID, LotID: r.LotID, WarehouseID: warehouseID, Qty: r.Qty, Qty2: r.Qty2, Value: &value,
			MoveType: "purchase", SourceType: SrcVendorBill, SourceID: billID, SourceLineID: lineIDs[i], PartyID: v.ID,
		}
		if err := inventory.ReceiveSerials(ctx, tx, companyID, r.Item, warehouseID, r.Qty, l.Serials, dec.Div(value, r.Qty),
			inventory.SerialReceipt{Date: date, SourceType: "vendor_bill", SourceID: billID}); err != nil {
			return out, err
		}
		jl = append(jl, acct.Dr(acct.RoleInventory, value).WithItem(r.Item.ID, r.Item.CategoryID))
		out.Lines = append(out.Lines, PurchasedLine{
			ID: lineIDs[i], ItemID: r.Item.ID, LotID: r.LotID, LotNo: r.LotNo, Qty: r.Qty, Qty2: r.Qty2, UnitPrice: r.UnitPrice,
			LineTotal: r.LineTotal, LandedCost: landed[i], UnitCost: dec.Cost(dec.Div(value, r.Qty)),
			TaxGroupID: groups[i], TaxAmount: lt.Tax, Withholding: lt.Withholding,
		})
	}
	if _, err := inventory.Post(ctx, tx, companyID, moves); err != nil {
		return out, err
	}

	entries := calc.Entries(tax.DirectionInput, lineIDs)
	jl = append(jl, tax.PostingLines(entries)...)
	jl = append(jl, acct.Cr(acct.RoleAP, subtotal.Add(calc.Tax)).WithParty(v.ID))
	if wht.IsPositive() {
		jl = append(jl, acct.Dr(acct.RoleAP, wht).WithParty(v.ID).WithMemo("Withholding tax"))
	}
	for _, p := range plans {
		cr, err := p.creditLine()
		if err != nil {
			return out, err
		}
		jl = append(append(jl, tax.PostingLines(p.Entries)...), cr)
	}
	journalID, err := acct.Post(ctx, tx, acct.Journal{
		CompanyID: companyID, Date: date, SourceType: SrcVendorBill, SourceID: billID, Memo: "Purchase " + docNo + " from " + v.Name, Lines: jl,
	})
	if err != nil {
		return out, err
	}
	if err := tax.Record(ctx, tx, tax.Doc{
		CompanyID: companyID, Date: date, SourceType: SrcVendorBill, SourceID: billID, DocNo: docNo, PartyID: v.ID, JournalID: journalID,
	}, entries); err != nil {
		return out, err
	}
	for i := range plans {
		plans[i].Journal = journalID
		if err := saveCharge(ctx, tx, id, companyID, billID, date, alloc, plans[i]); err != nil {
			return out, err
		}
		if plans[i].Payee.ID != v.ID { // the vendor's own charges are part of the bill
			if err := bookChargePayable(ctx, tx, companyID, date, plans[i]); err != nil {
				return out, err
			}
		}
		out.LandedCosts = append(out.LandedCosts, LandedCost{
			ID: plans[i].ID, DocNo: plans[i].DocNo, ChargeType: plans[i].Charge.ChargeType, Method: plans[i].Method,
			Total: plans[i].Net, Tax: plans[i].Tax, StockAmount: plans[i].Cost, JournalID: journalID,
		})
	}

	st, err := settleBill(ctx, tx, companyID, v, billID, docNo, date, due, total, wht, journalID, in.Payment)
	if err != nil {
		return out, err
	}
	if err := finishBill(ctx, tx, billID, journalID, st, in.Payment); err != nil {
		return out, err
	}
	bal, err := acct.PartyBalance(ctx, tx, companyID, v.ID, acct.SideAP)
	if err != nil {
		return out, err
	}
	out.BillID, out.DocNo, out.JournalID, out.OpenItemID, out.DueDate = billID, docNo, journalID, st.OpenItemID, due
	out.Subtotal, out.Charges, out.Tax, out.Total = subtotal, allCharges, billTax, total
	out.Withholding, out.Payable, out.Taxes = wht, total.Sub(wht), calc.Taxes
	out.AdvanceApplied, out.Paid, out.Open, out.PaymentID, out.VendorBalance = st.Advance, st.Paid, st.Open, st.PaymentID, bal.Neg()
	return out, record(ctx, tx, SrcVendorBill, billID, audit.ActionPost, EventBillPosted, nil, out)
}
