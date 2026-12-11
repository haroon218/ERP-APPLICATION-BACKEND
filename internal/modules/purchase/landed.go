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

// chargePlan is one charge spread over the lines of a bill.
type chargePlan struct {
	Charge  ChargeInput
	ID      uuid.UUID
	DocNo   string
	Method  string
	Basis   []dec.Decimal
	Amounts []dec.Decimal // per line, sums to the charge
	Stock   []dec.Decimal // part of Amounts that goes into stock value
	Cogs    []dec.Decimal // part of Amounts for units already issued
	Payee   vendor        // who is owed; zero when paid on the spot
	Journal uuid.UUID
	// Tax on the charge (a freight invoice with sales tax). Cost is what is spread over the lines:
	// the charge without tax plus the tax that cannot be claimed back. Gross is what the payee is owed.
	GroupID     uuid.UUID
	Net         dec.Decimal
	Tax         dec.Decimal
	Recoverable dec.Decimal
	Cost        dec.Decimal
	Gross       dec.Decimal
	Entries     []tax.Entry
}

func (p chargePlan) total(xs []dec.Decimal) dec.Decimal {
	sum := dec.Zero
	for _, x := range xs {
		sum = sum.Add(x)
	}
	return sum
}

// planCharges validates the charges, works out the tax on each, and spreads each over the lines with
// the largest-remainder method, so the shares always sum to the charge exactly. billVendor is owed
// any charge that names neither another vendor nor a payment method.
func planCharges(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, rz *tax.Resolver, billVendor vendor, lines []allocLine, charges []ChargeInput) ([]chargePlan, error) {
	plans := make([]chargePlan, 0, len(charges))
	for _, c := range charges {
		c.Amount = dec.Money(c.Amount)
		if !c.Amount.IsPositive() {
			return nil, apperr.Validation("bad_charge", "a charge amount must be greater than zero")
		}
		if c.ChargeType == "" {
			c.ChargeType = "freight"
		}
		method := c.AllocMethod
		if method == "" {
			method = "value"
		}
		basis, err := allocBasis(ctx, tx, method, lines)
		if err != nil {
			return nil, err
		}
		p := chargePlan{Charge: c, ID: ids.New(), Method: method, Basis: basis, Net: c.Amount, Cost: c.Amount, Gross: c.Amount}
		switch {
		case c.PayMethod != "":
			if _, err := acct.MethodRole(c.PayMethod); err != nil {
				return nil, err
			}
			if c.VendorID != uuid.Nil {
				if _, err := loadVendor(ctx, tx, companyID, c.VendorID); err != nil {
					return nil, err
				}
			}
		case c.VendorID != uuid.Nil && c.VendorID != billVendor.ID:
			if p.Payee, err = loadVendor(ctx, tx, companyID, c.VendorID); err != nil {
				return nil, err
			}
		default:
			p.Payee = billVendor
		}
		if p.DocNo, err = numbering.Next(ctx, tx, companyID, "inventory.landed_cost", "LC"); err != nil {
			return nil, err
		}
		if c.TaxGroupID != uuid.Nil {
			payee := p.Payee.ID
			if payee == uuid.Nil {
				payee = c.VendorID
			}
			group := c.TaxGroupID
			rv, err := rz.Line(ctx, tax.LineRef{PartyID: payee, GroupID: &group})
			if err != nil {
				return nil, err
			}
			calc := tax.Calc([]tax.LineInput{rv.Input(c.Amount, c.TaxIncluded)}, rz.Mode(false, nil))
			p.GroupID, p.Net, p.Tax, p.Recoverable, p.Gross = group, calc.Net, calc.Tax, calc.Recoverable, calc.Gross
			p.Cost = calc.Net.Add(calc.NonRecoverable)
			p.Entries = calc.Entries(tax.DirectionInput, nil)
			for i := range p.Entries {
				p.Entries[i].SourceType, p.Entries[i].SourceID, p.Entries[i].DocNo, p.Entries[i].PartyID = SrcLandedCost, p.ID, p.DocNo, payee
			}
		}
		p.Amounts = dec.Allocate(p.Cost, basis)
		p.Stock = append([]dec.Decimal(nil), p.Amounts...)
		p.Cogs = make([]dec.Decimal, len(lines))
		plans = append(plans, p)
	}
	return plans, nil
}

// creditLine is the credit side of a charge (with its tax): the payee's payable, or the money account.
func (p chargePlan) creditLine() (acct.Line, error) {
	if p.Charge.PayMethod != "" {
		role, err := acct.MethodRole(p.Charge.PayMethod)
		if err != nil {
			return acct.Line{}, err
		}
		return acct.Cr(role, p.Gross).WithMemo(p.Charge.ChargeType), nil
	}
	return acct.Cr(acct.RoleAP, p.Gross).WithParty(p.Payee.ID).WithMemo(p.Charge.ChargeType), nil
}

// saveCharge stores the landed cost document of a plan (and the tax register entries of its tax) and
// links it to its bill. It runs after the journal that books the charge.
func saveCharge(ctx context.Context, tx pgx.Tx, id tenancy.Identity, companyID, billID uuid.UUID, date time.Time, lines []allocLine, p chargePlan) error {
	var payee *uuid.UUID
	if p.Payee.ID != uuid.Nil {
		payee = &p.Payee.ID
	} else {
		payee = nullUUID(p.Charge.VendorID)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO inventory.landed_costs (id, tenant_id, company_id, doc_no, doc_date, source_type, source_id, method, vendor_id, pay_method,
			total, stock_amount, cogs_amount, status, journal_id, created_by, tax_group_id, tax_amount, tax_recoverable)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, 'posted', $14, $15, $16, $17, $18)`,
		p.ID, id.TenantID, companyID, p.DocNo, date, SrcVendorBill, billID, p.Method, payee, nullStr(p.Charge.PayMethod),
		p.Net, p.total(p.Stock), p.total(p.Cogs), nullUUID(p.Journal), nullUUID(id.UserID), nullUUID(p.GroupID), p.Tax, p.Recoverable); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO inventory.landed_cost_lines (id, tenant_id, landed_cost_id, line_no, charge_type, amount) VALUES ($1, $2, $3, 1, $4, $5)`,
		ids.New(), id.TenantID, p.ID, p.Charge.ChargeType, p.Net); err != nil {
		return err
	}
	for i, l := range lines {
		if _, err := tx.Exec(ctx, `
			INSERT INTO inventory.landed_cost_allocations (id, tenant_id, landed_cost_id, target_line_id, item_id, lot_id, basis, amount, stock_amount, cogs_amount)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
			ids.New(), id.TenantID, p.ID, l.LineID, l.Item.ID, l.LotID, dec.Qty(p.Basis[i]), p.Amounts[i], p.Stock[i], p.Cogs[i]); err != nil {
			return err
		}
	}
	if err := tax.Record(ctx, tx, tax.Doc{CompanyID: companyID, Date: date, SourceType: SrcLandedCost, SourceID: p.ID, DocNo: p.DocNo, JournalID: p.Journal}, p.Entries); err != nil {
		return err
	}
	return link(ctx, tx, companyID, SrcLandedCost, p.ID, SrcVendorBill, billID, "landed_cost")
}

// bookChargePayable records what is owed to the payee of a charge: an open item and a ledger row.
// A charge that is part of the purchase vendor's own bill is skipped (the bill carries it).
func bookChargePayable(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, date time.Time, p chargePlan) error {
	if p.Payee.ID == uuid.Nil {
		return nil
	}
	due := date.AddDate(0, 0, p.Payee.CreditDays)
	if _, err := acct.AddOpenItem(ctx, tx, acct.OpenItem{
		CompanyID: companyID, PartyID: p.Payee.ID, Side: acct.SideAP, SourceType: SrcLandedCost, SourceID: p.ID,
		DocNo: p.DocNo, Date: date, DueDate: due, Amount: p.Gross,
	}); err != nil {
		return err
	}
	return acct.AddPartyEntry(ctx, tx, acct.PartyEntry{
		CompanyID: companyID, PartyID: p.Payee.ID, Side: acct.SideAP, Date: date, DueDate: &due, SourceType: SrcLandedCost, SourceID: p.ID,
		DocNo: p.DocNo, Description: "Landed cost: " + p.Charge.ChargeType, Credit: p.Gross, JournalID: p.Journal,
	})
}

// LandedCostInput adds charges to a bill that is already posted.
type LandedCostInput struct {
	CompanyID uuid.UUID     `json:"company_id"`
	BillID    uuid.UUID     `json:"vendor_bill_id"`
	Date      time.Time     `json:"-"`
	Charges   []ChargeInput `json:"charges"`
}

// LandedCost is a posted landed cost document.
type LandedCost struct {
	ID          uuid.UUID   `json:"id"`
	DocNo       string      `json:"doc_no"`
	ChargeType  string      `json:"charge_type"`
	Method      string      `json:"alloc_method"`
	Total       dec.Decimal `json:"total"` // the charge without tax
	Tax         dec.Decimal `json:"tax_amount"`
	StockAmount dec.Decimal `json:"stock_amount"`
	CogsAmount  dec.Decimal `json:"cogs_amount"`
	JournalID   uuid.UUID   `json:"journal_id"`
}

// AddLandedCost spreads charges over the lines of a posted bill (docs/07 §12). For the units of a
// line that are still in stock the share raises the stock value (a revalue move, quantity zero);
// the share of units already sold or used goes to cost of goods sold, so no value is ever left in
// an empty pool.
//
//	Dr Inventory (stock share) · Dr COGS (issued share) · Dr Input Tax / Cr AP of the payee, or Cash/Bank
//
// A charge with a tax group (ChargeInput.TaxGroupID) is spread without its recoverable tax; tax that
// cannot be claimed back is spread with it. The payee is owed the charge with its tax.
func (s *Service) AddLandedCost(ctx context.Context, in LandedCostInput) ([]LandedCost, error) {
	var out []LandedCost
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = AddLandedCostTx(ctx, tx, in)
		return err
	})
	return out, err
}

// AddLandedCostTx is AddLandedCost inside the caller's transaction.
func AddLandedCostTx(ctx context.Context, tx pgx.Tx, in LandedCostInput) ([]LandedCost, error) {
	id, companyID, err := scope(ctx, in.CompanyID)
	if err != nil {
		return nil, err
	}
	if len(in.Charges) == 0 {
		return nil, apperr.Validation("charges_required", "add at least one charge")
	}
	date := orToday(in.Date)
	b, err := loadBill(ctx, tx, companyID, in.BillID, true)
	if err != nil {
		return nil, err
	}
	if b.Status != "posted" {
		return nil, apperr.Conflict("wrong_status", "charges can only be added to a posted bill; bill %s is %s", b.DocNo, b.Status)
	}
	v, err := loadVendor(ctx, tx, companyID, b.VendorID)
	if err != nil {
		return nil, err
	}
	blines, err := loadBillLines(ctx, tx, b.ID)
	if err != nil {
		return nil, err
	}
	var lines []allocLine
	for _, l := range blines {
		left := l.Qty.Sub(l.ReturnedQty)
		if !left.IsPositive() {
			continue
		}
		item, err := inventory.GetItem(ctx, tx, l.ItemID)
		if err != nil {
			return nil, err
		}
		total := l.LineTotal
		if !left.Equal(l.Qty) {
			total = dec.Money(l.LineTotal.Mul(left).Div(l.Qty))
		}
		lines = append(lines, allocLine{LineID: l.ID, Item: item, LotID: l.LotID, WarehouseID: l.WarehouseID, Qty: left, LineTotal: total})
	}
	if len(lines) == 0 {
		return nil, apperr.Conflict("nothing_to_cost", "everything on bill %s was returned", b.DocNo)
	}
	rz, err := tax.NewResolver(ctx, tx, companyID, tax.Purchase, date)
	if err != nil {
		return nil, err
	}
	plans, err := planCharges(ctx, tx, companyID, rz, v, lines, in.Charges)
	if err != nil {
		return nil, err
	}

	// How much of each line is still in stock. Each charge is split with the same proportions.
	pools := newPoolTracker(companyID)
	inStock := make([]dec.Decimal, len(lines))
	for i, l := range lines {
		ps, err := pools.pool(ctx, tx, l.Item, l.LotID)
		if err != nil {
			return nil, err
		}
		inStock[i] = l.Qty
		if ps.Qty.LessThan(inStock[i]) {
			inStock[i] = ps.Qty
		}
		if inStock[i].IsNegative() {
			inStock[i] = dec.Zero
		}
		ps.Qty = ps.Qty.Sub(inStock[i])
	}

	out := make([]LandedCost, 0, len(plans))
	for pi := range plans {
		p := &plans[pi]
		var moves []inventory.Move
		var jl []acct.Line
		for i, l := range lines {
			amt := p.Amounts[i]
			stock := amt
			switch {
			case inStock[i].IsZero():
				stock = dec.Zero
			case !inStock[i].Equal(l.Qty):
				stock = dec.Money(amt.Mul(inStock[i]).Div(l.Qty))
			}
			p.Stock[i], p.Cogs[i] = stock, amt.Sub(stock)
			if stock.IsPositive() {
				val := stock
				moves = append(moves, inventory.Move{
					Date: date, ItemID: l.Item.ID, LotID: l.LotID, WarehouseID: l.WarehouseID, Value: &val,
					MoveType: "revalue", SourceType: SrcLandedCost, SourceID: p.ID, SourceLineID: l.LineID, PartyID: b.VendorID,
				})
				jl = append(jl, acct.Dr(acct.RoleInventory, stock).WithItem(l.Item.ID, l.Item.CategoryID))
			}
			if p.Cogs[i].IsPositive() {
				jl = append(jl, acct.Dr(acct.RoleCOGS, p.Cogs[i]).WithItem(l.Item.ID, l.Item.CategoryID).WithMemo("Landed cost on goods already sold"))
			}
			if _, err := tx.Exec(ctx, `UPDATE purchase.vendor_bill_lines SET landed_cost = landed_cost + $2 WHERE id = $1`, l.LineID, amt); err != nil {
				return nil, err
			}
		}
		if _, err := inventory.Post(ctx, tx, companyID, moves); err != nil {
			return nil, err
		}
		cr, err := p.creditLine()
		if err != nil {
			return nil, err
		}
		if p.Journal, err = acct.Post(ctx, tx, acct.Journal{
			CompanyID: companyID, Date: date, SourceType: SrcLandedCost, SourceID: p.ID,
			Memo: "Landed cost " + p.DocNo + " on " + b.DocNo, Lines: append(append(jl, tax.PostingLines(p.Entries)...), cr),
		}); err != nil {
			return nil, err
		}
		if err := saveCharge(ctx, tx, id, companyID, b.ID, date, lines, *p); err != nil {
			return nil, err
		}
		if err := bookChargePayable(ctx, tx, companyID, date, *p); err != nil {
			return nil, err
		}
		lc := LandedCost{
			ID: p.ID, DocNo: p.DocNo, ChargeType: p.Charge.ChargeType, Method: p.Method, Total: p.Net, Tax: p.Tax,
			StockAmount: p.total(p.Stock), CogsAmount: p.total(p.Cogs), JournalID: p.Journal,
		}
		if err := record(ctx, tx, SrcLandedCost, p.ID, audit.ActionPost, EventLandedCostPosted, nil,
			map[string]any{"landed_cost": lc, "vendor_bill_id": b.ID, "pay_method": p.Charge.PayMethod, "vendor_id": p.Payee.ID}); err != nil {
			return nil, err
		}
		out = append(out, lc)
	}
	return out, nil
}
