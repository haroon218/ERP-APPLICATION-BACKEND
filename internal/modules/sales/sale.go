package sales

import (
	"context"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/tax"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// SaleLine is one line of a sale.
type SaleLine struct {
	ItemID uuid.UUID `json:"item_id"`
	// Serials are the serial numbers / IMEIs sold, one per base unit; required for a serial-tracked item.
	Serials []string `json:"serials"`
	// Qty is the quantity in the line's unit (UomID or Uom code; the item's base unit when both are empty).
	Qty   dec.Decimal `json:"qty"`
	UomID uuid.UUID   `json:"uom_id"`
	Uom   string      `json:"uom"`
	// UnitPrice is the price of one unit (of one PriceUom when PriceBasis is "qty2").
	// Nil takes the customer's price list, then the item's price.
	UnitPrice *dec.Decimal `json:"unit_price"`
	// Amount switches the line to "sell by amount": the quantity is amount ÷ price rounded to the
	// unit's precision, and the rounding difference goes to the Rounding account.
	Amount   dec.Decimal `json:"amount"`
	Discount dec.Decimal `json:"discount"`
	IsFree   bool        `json:"is_free"`
	// LotID picks a lot. Empty lets the system choose: earliest expiry first, then oldest.
	LotID uuid.UUID `json:"lot_id"`
	// FromState is the stock state sold from (default "available").
	FromState string `json:"from_state"`
	// PriceBasis is "qty" (default) or "qty2": price the second measure of a dual-unit item
	// (sets counted, priced by weight).
	PriceBasis string `json:"price_basis"`
	// Qty2 is the measured second quantity of a dual-unit item, in PriceUom (default: the item's
	// secondary unit). A difference from the expected quantity is logged as a weight variance.
	Qty2       dec.Decimal `json:"qty2"`
	PriceUomID uuid.UUID   `json:"price_uom_id"`
	PriceUom   string      `json:"price_uom"`
	// TaxGroupID is the output tax of the line. Nil resolves it (item, category, customer, company
	// default); the zero uuid means no tax.
	TaxGroupID *uuid.UUID `json:"tax_group_id"`
	// Modifiers are the menu choices for one unit of the item (inventory.modifier_options, R1). A
	// price-only option adds its price to the line's price; an option that sells an item becomes a
	// child line right after this one. Note is the cook's instruction, printed on receipt and ticket.
	Modifiers []uuid.UUID `json:"modifiers"`
	Note      string      `json:"note"`

	// Set by expandModifiers: what the chosen price-only options add per unit, the 1-based index of
	// the line a child line was chosen on, and the option that made it.
	modDelta    dec.Decimal
	parentIdx   int
	modOptionID uuid.UUID
	// A deal's part (R2, ADR-0039): its list value, which weighs its share of the deal's revenue.
	dealPart   bool
	dealWeight dec.Decimal

	// Set by the delivery → invoice flow: stock already left on the delivery at this cost.
	preCost        *dec.Decimal
	trustedPrice   bool // the price comes from an earlier document (approval note, sales order)
	preQty2        dec.Decimal
	deliveryLineID uuid.UUID
	// scheme: the discount or free goods were given by a trade scheme (X2), not by whoever sells.
	scheme bool
}

// SaleInput is a Quick Sale, a POS receipt or a full invoice.
type SaleInput struct {
	CompanyID     uuid.UUID  `json:"company_id"`
	Kind          string     `json:"kind"` // invoice, quick (default), pos
	CustomerID    uuid.UUID  `json:"customer_id"`
	WarehouseID   uuid.UUID  `json:"warehouse_id"`
	SalespersonID uuid.UUID  `json:"salesperson_id"`
	ShiftID       uuid.UUID  `json:"shift_id"`
	Date          time.Time  `json:"-"`
	DocDate       string     `json:"date"`
	DueDate       time.Time  `json:"-"`
	DueDateStr    string     `json:"due_date"`
	Lines         []SaleLine `json:"lines"`
	// PricesIncludeTax says the unit prices include output tax. Nil takes the company setting.
	PricesIncludeTax *bool `json:"prices_include_tax"`
	// Payments are the tenders taken now (the total includes tax). A sale without a customer must
	// be paid in full.
	Payments []Tender `json:"payments"`
	// OverrideCredit lets a sale through that the customer's credit policy would block.
	OverrideCredit bool `json:"override_credit"`
	// NoAutoApply keeps the customer's advances and credit notes untouched.
	NoAutoApply bool `json:"no_auto_apply"`
	// Installments splits what is left on credit into a payment plan.
	Installments *InstallmentInput `json:"installments"`
	// Prescription: doctor and patient, needed when the sale has prescription or controlled medicines (X5).
	Prescription *Prescription `json:"prescription"`
	// RouteID makes it a van sale on the route (X2, ADR-0049): the warehouse defaults to the route's
	// van and the salesperson to the route's.
	RouteID uuid.UUID `json:"route_id"`
	// ApplySchemes gives the customer's trade schemes: free goods (buy X get Y) as extra free lines,
	// other promotions as line discounts, on lines without a discount of their own.
	ApplySchemes bool   `json:"apply_schemes"`
	Notes        string `json:"notes"`
	// ClientUUID makes the sale idempotent (offline POS): the same id posts once.
	ClientUUID uuid.UUID  `json:"client_uuid"`
	OfflineAt  *time.Time `json:"offline_at"`
	// Defer, set by posting code only, takes the lines of the sale's journal and returns the ones to
	// post with the sale now; it keeps the others itself (the POS posting mode shift_close summarises
	// them in one journal at the close of the shift, ADR-0020). Nil posts every line.
	Defer func(lines []acct.Line) ([]acct.Line, error) `json:"-"`

	salesOrderID   uuid.UUID
	approvalNoteID uuid.UUID
}

// SaleLineResult is a posted line.
type SaleLineResult struct {
	ID        uuid.UUID   `json:"id"`
	ItemID    uuid.UUID   `json:"item_id"`
	LotID     uuid.UUID   `json:"lot_id"`
	Qty       dec.Decimal `json:"qty"`
	Qty2      dec.Decimal `json:"qty2"`
	UnitPrice dec.Decimal `json:"unit_price"`
	// LineTotal is the line without tax; profit is worked out on it.
	LineTotal  dec.Decimal `json:"line_total"`
	TaxGroupID uuid.UUID   `json:"tax_group_id"` // uuid.Nil: no tax
	TaxAmount  dec.Decimal `json:"tax_amount"`
	UnitCost   dec.Decimal `json:"unit_cost"`
	CostTotal  dec.Decimal `json:"cost_total"`
	Profit     dec.Decimal `json:"profit"`
	BelowCost  bool        `json:"below_cost"`
	// ParentLineID is the line a modifier child line was chosen on; Note the choices and instruction.
	ParentLineID uuid.UUID `json:"parent_line_id"`
	Note         string    `json:"note,omitempty"`
	// DealShare: a deal part's share of the deal's revenue (R2).
	DealShare *dec.Decimal `json:"deal_share,omitempty"`
}

// SaleResult is what a posted sale did. Total = Subtotal − Discount + Rounding + Tax.
type SaleResult struct {
	ID         uuid.UUID   `json:"id"`
	DocNo      string      `json:"doc_no"`
	Kind       string      `json:"kind"`
	Date       time.Time   `json:"doc_date"`
	CustomerID uuid.UUID   `json:"customer_id"`
	Subtotal   dec.Decimal `json:"subtotal"`
	Discount   dec.Decimal `json:"discount_total"`
	Rounding   dec.Decimal `json:"rounding"`
	Tax        dec.Decimal `json:"tax_total"`
	Taxes      []TaxTotal  `json:"taxes,omitempty"` // tax per code
	Total      dec.Decimal `json:"total"`
	Paid       dec.Decimal `json:"paid_amount"`
	Credit     dec.Decimal `json:"credit_amount"`
	CostTotal  dec.Decimal `json:"cost_total"`
	Profit     dec.Decimal `json:"profit"`
	DueDate    *time.Time  `json:"due_date"`
	BelowCost  bool        `json:"below_cost"`
	// PricesIncludeTax says how the unit prices read: with tax (true) or without.
	PricesIncludeTax bool             `json:"prices_include_tax"`
	Warnings         []string         `json:"warnings"`
	PartyBalance     dec.Decimal      `json:"party_balance"`
	JournalID        uuid.UUID        `json:"journal_id"`
	PaymentIDs       []uuid.UUID      `json:"payment_ids"`
	PlanID           uuid.UUID        `json:"installment_plan_id"`
	Lines            []SaleLineResult `json:"lines"`
	// Replayed is true when ClientUUID was already posted and the stored sale is returned.
	Replayed bool `json:"replayed"`
}

// CreateSale posts a sale in one transaction: stock out at cost, revenue, cost of goods sold, the
// customer's khata and open item, the tenders, and the use of advances the customer holds.
//
//	with a customer:  Dr AR / Cr Sales (+ Dr Sales Discounts, Cr Rounding) · Dr COGS / Cr Inventory
//	                  each tender: Dr Cash|Bank / Cr AR (acct.PostPayment)
//	walk-in:          Dr Cash|Bank / Cr Sales · Dr COGS / Cr Inventory (must be paid in full)
func (s *Service) CreateSale(ctx context.Context, in SaleInput) (SaleResult, error) {
	var out SaleResult
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = s.CreateSaleTx(ctx, tx, in)
		return err
	})
	return out, err
}

type compPrep struct {
	item inventory.Item
	per  dec.Decimal
}

type linePrep struct {
	in           SaleLine
	item         inventory.Item
	comps        []compPrep
	parentLineID uuid.UUID
}

type lineOut struct {
	res      SaleLineResult
	gross    dec.Decimal
	discount dec.Decimal
	rounding dec.Decimal
	item     inventory.Item
	posted   []inventory.Posted
}

type saleEnv struct {
	tenantID    uuid.UUID
	companyID   uuid.UUID
	invoiceID   uuid.UUID
	warehouseID uuid.UUID
	partyID     uuid.UUID
	priceListID uuid.UUID
	date        time.Time
	itemCats    map[uuid.UUID]uuid.UUID
	srcType     string // source written on stock moves
	srcID       uuid.UUID
	pharma      map[uuid.UUID]inventory.ItemPharma // drug details of the sale's items (X5): MRP
}

// CreateSaleTx is CreateSale inside the caller's transaction (used by POS, approval notes and the
// order flow).
func (s *Service) CreateSaleTx(ctx context.Context, tx pgx.Tx, in SaleInput) (SaleResult, error) {
	var out SaleResult
	who, ok := tenancy.From(ctx)
	if !ok {
		return out, tenancy.ErrNoIdentity
	}
	if in.CompanyID == uuid.Nil {
		in.CompanyID = who.CompanyID
	}
	if in.Kind == "" {
		in.Kind = "quick"
	}
	if in.Kind != "invoice" && in.Kind != "quick" && in.Kind != "pos" {
		return out, apperr.Validation("bad_kind", "sale kind must be invoice, quick or pos")
	}
	if len(in.Lines) == 0 {
		return out, apperr.Validation("no_lines", "add at least one item to the sale")
	}
	if in.Date.IsZero() && in.DocDate != "" {
		d, err := parseDate(in.DocDate)
		if err != nil {
			return out, err
		}
		in.Date = d
	}
	if in.DueDate.IsZero() && in.DueDateStr != "" {
		d, err := parseDate(in.DueDateStr)
		if err != nil {
			return out, err
		}
		in.DueDate = d
	}
	date := docDate(in.Date)

	if in.ClientUUID != uuid.Nil {
		var existing uuid.UUID
		err := tx.QueryRow(ctx, `SELECT id FROM sales.invoice_keys WHERE company_id = $1 AND client_uuid = $2`, in.CompanyID, in.ClientUUID).Scan(&existing)
		if err == nil {
			out, err = loadSaleResult(ctx, tx, existing)
			out.Replayed = true
			return out, err
		}
		if err != pgx.ErrNoRows {
			return out, err
		}
	}

	if in.RouteID != uuid.Nil {
		if err := routeDefaults(ctx, tx, &in); err != nil {
			return out, err
		}
	}
	branchID, err := checkWarehouse(ctx, tx, in.CompanyID, in.WarehouseID)
	if err != nil {
		return out, err
	}
	var cust *customer
	if in.CustomerID != uuid.Nil {
		c, err := loadCustomer(ctx, tx, in.CompanyID, in.CustomerID)
		if err != nil {
			return out, err
		}
		cust = &c
		if in.SalespersonID == uuid.Nil {
			in.SalespersonID = c.SalespersonID
		}
	}
	if in.Installments != nil && cust == nil {
		return out, apperr.Validation("customer_required", "an installment plan needs a customer")
	}
	saleAt := time.Now()
	if in.OfflineAt != nil {
		saleAt = *in.OfflineAt
	}
	if in.Lines, err = expandModifiers(ctx, tx, in.Lines, saleAt); err != nil {
		return out, err
	}

	// Phase 1: load items, resolve combos, lock every cost pool involved in a stable order.
	itemIDs := make([]uuid.UUID, 0, len(in.Lines))
	for _, l := range in.Lines {
		itemIDs = append(itemIDs, l.ItemID)
	}
	items, err := inventory.GetItems(ctx, tx, itemIDs)
	if err != nil {
		return out, err
	}
	env := saleEnv{tenantID: who.TenantID, companyID: in.CompanyID, invoiceID: ids.New(), warehouseID: in.WarehouseID,
		partyID: in.CustomerID, date: date, itemCats: map[uuid.UUID]uuid.UUID{}, srcType: SrcInvoice}
	env.srcID = env.invoiceID
	if cust != nil {
		env.priceListID = cust.PriceListID
	}
	var schemes []schemeUse
	if in.ApplySchemes {
		if in.Lines, schemes, err = applySchemes(ctx, tx, in, items, env, saleAt); err != nil {
			return out, err
		}
	}
	preps := make([]linePrep, len(in.Lines))
	lockIDs := []uuid.UUID{}
	for i, l := range in.Lines {
		it, found := items[l.ItemID]
		if !found || it.CompanyID != in.CompanyID {
			return out, apperr.Validation("item_not_found", "line %d: the item does not exist", i+1)
		}
		env.itemCats[it.ID] = it.CategoryID
		preps[i] = linePrep{in: l, item: it}
		switch {
		case it.Stocked():
			lockIDs = append(lockIDs, it.ID)
		case it.ItemType == "combo":
			if s.Combos == nil {
				return out, apperr.Validation("combo_no_recipe", "%s is a combo but no recipe source is configured", it.Name)
			}
			comps, ok, err := s.Combos(ctx, tx, it.ID)
			if err != nil {
				return out, err
			}
			if !ok || len(comps) == 0 {
				return out, apperr.Validation("combo_no_recipe", "%s is a combo without a recipe", it.Name)
			}
			for _, c := range comps {
				ci, err := inventory.GetItem(ctx, tx, c.ItemID)
				if err != nil {
					return out, err
				}
				if !ci.Stocked() || !c.Qty.IsPositive() {
					return out, apperr.Validation("bad_combo", "combo %s has a component that cannot be taken from stock", it.Name)
				}
				env.itemCats[ci.ID] = ci.CategoryID
				preps[i].comps = append(preps[i].comps, compPrep{item: ci, per: c.Qty})
				lockIDs = append(lockIDs, ci.ID)
			}
		}
	}
	if err := lockPools(ctx, tx, in.CompanyID, lockIDs); err != nil {
		return out, err
	}

	prefix, docType := "INV", "sales.invoice"
	if in.Kind == "pos" {
		prefix, docType = "POS", "sales.pos"
	}
	if env.pharma, err = checkPharmacy(ctx, tx, preps, in.Prescription); err != nil {
		return out, err
	}
	docNo, err := numbering.Next(ctx, tx, in.CompanyID, docType, prefix)
	if err != nil {
		return out, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO sales.invoices (id, tenant_id, company_id, branch_id, doc_no, doc_date, kind, status, customer_id, salesperson_id, warehouse_id,
			shift_id, price_list_id, sales_order_id, approval_note_id, notes, client_uuid, offline_at, created_by, updated_by, route_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'posted', $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $18, $19)`,
		env.invoiceID, who.TenantID, in.CompanyID, nullUUID(branchID), docNo, date, in.Kind, nullUUID(in.CustomerID), nullUUID(in.SalespersonID),
		in.WarehouseID, nullUUID(in.ShiftID), nullUUID(env.priceListID), nullUUID(in.salesOrderID), nullUUID(in.approvalNoteID),
		nullStr(in.Notes), nullUUID(in.ClientUUID), in.OfflineAt, userID(ctx), nullUUID(in.RouteID)); err != nil {
		return out, err
	}
	if err := recordSchemes(ctx, tx, who.TenantID, in, env.invoiceID, date, schemes); err != nil {
		return out, err
	}
	if err := savePrescription(ctx, tx, who.TenantID, in.CompanyID, env.invoiceID, date, in.Prescription, userID(ctx)); err != nil {
		return out, err
	}

	// Phase 2: post each line.
	lines := make([]lineOut, 0, len(preps))
	for i, p := range preps {
		if p.in.parentIdx > 0 {
			p.parentLineID = lines[p.in.parentIdx-1].res.ID
		}
		lo, err := s.postLine(ctx, tx, env, i+1, p)
		if err != nil {
			return out, err
		}
		lines = append(lines, lo)
	}

	// Phase 3: output tax on what each line comes to after its discount. A line priced with tax
	// keeps its unit price; its revenue, line total and profit become the amount without tax.
	dt, entries, err := taxSaleLines(ctx, tx, env, in.PricesIncludeTax, preps, lines)
	if err != nil {
		return out, err
	}

	if err := setDealShares(ctx, tx, preps, lines); err != nil {
		return out, err
	}

	// Phase 4: the journal, line by line.
	subtotal, discountTotal, rounding, taxTotal, costTotal, profit := dec.Zero, dec.Zero, dec.Zero, dec.Zero, dec.Zero, dec.Zero
	belowCost := false
	var jl []acct.Line // revenue and cost lines; the money side is added below
	for i, lo := range lines {
		p := preps[i]
		subtotal, discountTotal, rounding = subtotal.Add(lo.gross), discountTotal.Add(lo.discount), rounding.Add(lo.rounding)
		taxTotal = taxTotal.Add(lo.res.TaxAmount)
		costTotal, profit = costTotal.Add(lo.res.CostTotal), profit.Add(lo.res.Profit)
		belowCost = belowCost || lo.res.BelowCost
		jl = append(jl, acct.Cr(acct.RoleSales, lo.gross).WithItem(lo.item.ID, lo.item.CategoryID))
		if lo.discount.IsPositive() {
			jl = append(jl, acct.Dr(acct.RoleSalesDiscount, lo.discount).WithItem(lo.item.ID, lo.item.CategoryID))
		}
		if lo.res.CostTotal.IsPositive() && p.in.preCost == nil {
			jl = append(jl, acct.Dr(acct.RoleCOGS, lo.res.CostTotal).WithItem(lo.item.ID, lo.item.CategoryID))
			for _, pm := range lo.posted {
				jl = append(jl, acct.Cr(acct.RoleInventory, pm.Cost()).WithItem(pm.Move.ItemID, env.itemCats[pm.Move.ItemID]))
			}
		}
	}
	if !rounding.IsZero() {
		jl = append(jl, acct.Cr(acct.RoleRounding, rounding).WithMemo("Rounding on sale by amount"))
	}
	// Commission of the salesperson, accrued in the same journal.
	commissions, err := accrueSale(ctx, tx, in.CompanyID, in.SalespersonID, lines)
	if err != nil {
		return out, err
	}
	jl = append(jl, commissionJournal(commissions, "Commission on "+docNo)...)
	// Output tax: Cr Sales Tax Payable per code; the customer's debit below includes it.
	jl = append(jl, tax.PostingLines(entries)...)
	total := subtotal.Sub(discountTotal).Add(rounding).Add(taxTotal)
	if total.IsNegative() {
		return out, apperr.Validation("negative_total", "the sale total cannot be negative")
	}

	// Money side of the journal.
	type walkTender struct {
		t   Tender
		amt dec.Decimal
	}
	var walk []walkTender
	var money []acct.Line
	if cust != nil {
		money = append(money, acct.Dr(acct.RoleAR, total).WithParty(cust.ID))
	} else {
		left := total
		for _, t := range in.Payments {
			amt := dec.Money(t.Amount)
			if amt.IsNegative() {
				return out, apperr.Validation("bad_amount", "a payment amount cannot be negative")
			}
			if amt.IsZero() {
				amt = left
			}
			if amt.IsZero() {
				continue
			}
			role := t.Role
			if role == "" {
				if role, err = acct.MethodRole(t.Method); err != nil {
					return out, err
				}
			}
			money = append(money, acct.Dr(role, amt))
			walk = append(walk, walkTender{t, amt})
			left = left.Sub(amt)
		}
		if !left.IsZero() {
			return out, apperr.Validation("walkin_must_pay_in_full", "a sale without a customer must be paid in full: total %s, %s still unpaid. Choose a customer to sell on credit.", total.StringFixed(2), left.StringFixed(2))
		}
	}
	journalLines := append(money, jl...)
	if in.Defer != nil {
		if journalLines, err = in.Defer(journalLines); err != nil {
			return out, err
		}
	}
	journalID, err := acct.Post(ctx, tx, acct.Journal{
		CompanyID: in.CompanyID, Date: date, SourceType: SrcInvoice, SourceID: env.invoiceID, Memo: "Sale " + docNo,
		Lines: journalLines,
	})
	if err != nil {
		return out, err
	}
	if err := writeCommissions(ctx, tx, who.TenantID, in.CompanyID, env.invoiceID, date, date, SrcInvoice, env.invoiceID, docNo, journalID, commissions); err != nil {
		return out, err
	}
	if err := tax.Record(ctx, tx, tax.Doc{
		CompanyID: in.CompanyID, Date: date, SourceType: SrcInvoice, SourceID: env.invoiceID, DocNo: docNo, PartyID: in.CustomerID, JournalID: journalID,
	}, entries); err != nil {
		return out, err
	}

	paid := dec.Zero
	var paymentIDs []uuid.UUID
	var warnings []string
	var dueDate *time.Time
	var planID uuid.UUID
	addPayment := func(method string, amount dec.Decimal, reference string, paymentID uuid.UUID) error {
		_, err := tx.Exec(ctx, `INSERT INTO sales.invoice_payments (id, tenant_id, invoice_id, method, amount, reference, payment_id) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			ids.New(), who.TenantID, env.invoiceID, method, amount, nullStr(reference), nullUUID(paymentID))
		return err
	}
	if cust == nil {
		for _, w := range walk {
			m := w.t.Method
			if m == "" {
				m = "cash"
			}
			if err := addPayment(m, w.amt, w.t.Reference, uuid.Nil); err != nil {
				return out, err
			}
			paid = paid.Add(w.amt)
		}
	} else if total.IsPositive() {
		due := date.AddDate(0, 0, cust.CreditDays)
		if !in.DueDate.IsZero() {
			due = dateOnly(in.DueDate)
		}
		dueDate = &due
		openID, err := acct.AddOpenItem(ctx, tx, acct.OpenItem{
			CompanyID: in.CompanyID, PartyID: cust.ID, Side: acct.SideAR, SourceType: SrcInvoice, SourceID: env.invoiceID,
			DocNo: docNo, Date: date, DueDate: due, Amount: total,
		})
		if err != nil {
			return out, err
		}
		if err := acct.AddPartyEntry(ctx, tx, acct.PartyEntry{
			CompanyID: in.CompanyID, PartyID: cust.ID, Side: acct.SideAR, Date: date, DueDate: &due,
			SourceType: SrcInvoice, SourceID: env.invoiceID, DocNo: docNo, Description: "Sale", Debit: total, JournalID: journalID,
		}); err != nil {
			return out, err
		}
		remaining := total
		for _, t := range in.Payments {
			amt := dec.Money(t.Amount)
			if amt.IsNegative() {
				return out, apperr.Validation("bad_amount", "a payment amount cannot be negative")
			}
			if amt.IsZero() {
				amt = remaining
			}
			if amt.IsZero() {
				continue
			}
			// This invoice first; anything beyond it settles the customer's older bills, and what is
			// still left stays on the account as an advance.
			mine := minDec(amt, remaining)
			var allocs []acct.Allocation
			if mine.IsPositive() {
				allocs = append(allocs, acct.Allocation{OpenItemID: openID, Amount: mine})
			}
			if extra := amt.Sub(mine); extra.IsPositive() {
				others, err := acct.ListOpenItems(ctx, tx, in.CompanyID, cust.ID, acct.SideAR, true)
				if err != nil {
					return out, err
				}
				for _, o := range others {
					if o.ID == openID || !o.Open.IsPositive() || !extra.IsPositive() {
						continue
					}
					a := minDec(extra, o.Open)
					allocs = append(allocs, acct.Allocation{OpenItemID: o.ID, Amount: a})
					extra = extra.Sub(a)
				}
			}
			pin := acct.PaymentInput{
				CompanyID: in.CompanyID, Date: date, Direction: "in", PartyID: cust.ID, Method: t.Method, Amount: amt,
				Reference: t.Reference, SourceType: SrcInvoice, SourceID: env.invoiceID, Allocations: allocs, Role: t.Role,
			}
			// With no allocation at all (nothing is open) PostPayment allocates oldest-first, finds
			// nothing, and keeps the whole tender as an advance.
			res, err := acct.PostPayment(ctx, tx, pin)
			if err != nil {
				return out, err
			}
			m := t.Method
			if m == "" {
				m = "cash"
			}
			if mine.IsPositive() {
				if err := addPayment(m, mine, t.Reference, res.ID); err != nil {
					return out, err
				}
			}
			if err := link(ctx, tx, in.CompanyID, SrcPayment, res.ID, SrcInvoice, env.invoiceID, "payment"); err != nil {
				return out, err
			}
			paymentIDs = append(paymentIDs, res.ID)
			remaining, paid = remaining.Sub(mine), paid.Add(mine)
		}
		if remaining.IsPositive() && !in.NoAutoApply {
			cn, err := applyCreditNotes(ctx, tx, in.CompanyID, cust.ID, openID, remaining)
			if err != nil {
				return out, err
			}
			if cn.IsPositive() {
				if err := addPayment("credit_note", cn, "", uuid.Nil); err != nil {
					return out, err
				}
				remaining, paid = remaining.Sub(cn), paid.Add(cn)
			}
		}
		if remaining.IsPositive() && !in.NoAutoApply {
			adv, err := acct.ApplyAdvances(ctx, tx, in.CompanyID, cust.ID, acct.SideAR, openID, remaining, date, SrcInvoice, env.invoiceID)
			if err != nil {
				return out, err
			}
			if adv.IsPositive() {
				if err := addPayment("advance", adv, "", uuid.Nil); err != nil {
					return out, err
				}
				remaining, paid = remaining.Sub(adv), paid.Add(adv)
			}
		}
		if remaining.IsPositive() {
			if err := require(ctx, PermSellOnCredit, "sell on credit"); err != nil {
				return out, err
			}
			// A credit hold stops orders; a sale on the spot is blocked instead, except the invoice
			// of an order, which passed the check or was released (X2, ADR-0049).
			chk := *cust
			if chk.CreditPolicy == "hold" {
				chk.CreditPolicy = "block"
				if in.salesOrderID != uuid.Nil {
					chk.CreditPolicy = "warn"
				}
			}
			w, err := checkCredit(ctx, tx, in.CompanyID, chk, date, openID, dec.Zero, in.OverrideCredit)
			if err != nil {
				return out, err
			}
			warnings = append(warnings, w...)
			if in.Installments != nil {
				plan := *in.Installments
				plan.CompanyID, plan.InvoiceID = in.CompanyID, env.invoiceID
				pr, err := s.createPlanTx(ctx, tx, plan)
				if err != nil {
					return out, err
				}
				planID = pr.ID
				last := pr.Installments[len(pr.Installments)-1].DueDate
				dueDate = &last
			}
		}
	}
	if belowCost {
		warnings = append(warnings, "below_cost")
	}

	if _, err := tx.Exec(ctx, `
		UPDATE sales.invoices SET subtotal = $2, discount_total = $3, rounding = $4, total = $5, paid_amount = $6, credit_amount = $7,
			cost_total = $8, profit = $9, due_date = $10, below_cost = $11, journal_id = $12, tax_total = $14, prices_include_tax = $15
		WHERE id = $1 AND doc_date = $13`, env.invoiceID, subtotal, discountTotal, rounding, total, paid, total.Sub(paid), costTotal, profit, dueDate, belowCost,
		nullUUID(journalID), date, taxTotal, dt.inclusive); err != nil {
		return out, err
	}

	// Daily summary, in item order so two sales with the same items cannot deadlock on it.
	type agg struct{ qty, rev, cost, profit dec.Decimal }
	sums := map[uuid.UUID]*agg{}
	var order []uuid.UUID
	for _, lo := range lines {
		a := sums[lo.item.ID]
		if a == nil {
			a = &agg{}
			sums[lo.item.ID] = a
			order = append(order, lo.item.ID)
		}
		a.qty, a.rev = a.qty.Add(lo.res.Qty), a.rev.Add(lo.res.LineTotal)
		a.cost, a.profit = a.cost.Add(lo.res.CostTotal), a.profit.Add(lo.res.Profit)
	}
	sort.Slice(order, func(a, b int) bool { return order[a].String() < order[b].String() })
	for _, itemID := range order {
		a := sums[itemID]
		if err := addDailySummary(ctx, tx, who.TenantID, in.CompanyID, date, branchID, itemID, in.CustomerID, in.SalespersonID, a.qty, a.rev, a.cost, a.profit); err != nil {
			return out, err
		}
	}
	if in.salesOrderID != uuid.Nil {
		if err := link(ctx, tx, in.CompanyID, SrcSalesOrder, in.salesOrderID, SrcInvoice, env.invoiceID, "invoiced"); err != nil {
			return out, err
		}
	}
	if in.approvalNoteID != uuid.Nil {
		if err := link(ctx, tx, in.CompanyID, SrcApprovalNote, in.approvalNoteID, SrcInvoice, env.invoiceID, "kept"); err != nil {
			return out, err
		}
	}

	out = SaleResult{
		ID: env.invoiceID, DocNo: docNo, Kind: in.Kind, Date: date, CustomerID: in.CustomerID,
		Subtotal: subtotal, Discount: discountTotal, Rounding: rounding, Tax: taxTotal, Taxes: codeTotals(entries), Total: total, Paid: paid,
		Credit: total.Sub(paid), CostTotal: costTotal, Profit: profit, DueDate: dueDate, BelowCost: belowCost, PricesIncludeTax: dt.inclusive,
		Warnings: warnings, JournalID: journalID, PaymentIDs: paymentIDs, PlanID: planID,
	}
	for _, lo := range lines {
		out.Lines = append(out.Lines, lo.res)
	}
	if cust != nil {
		if out.PartyBalance, err = acct.PartyBalance(ctx, tx, in.CompanyID, cust.ID, acct.SideAR); err != nil {
			return out, err
		}
	}
	err = s.emit(ctx, tx, "sales.invoice.posted", map[string]any{
		"invoice_id": env.invoiceID, "company_id": in.CompanyID, "doc_no": docNo, "kind": in.Kind,
		"customer_id": in.CustomerID, "total": total.String(), "tax_total": taxTotal.String(), "profit": profit.String(),
	})
	return out, err
}

// taxSaleLines works out the output tax of posted lines and returns the register entries. A line
// under a tax group is updated: its group and tax, and, when its price included tax, its line
// total, profit and below-cost flag on the amount without tax, and lo.gross lowered by the tax so
// the revenue credit is net. Lines without a group are left exactly as posted.
func taxSaleLines(ctx context.Context, tx pgx.Tx, env saleEnv, docInclusive *bool, preps []linePrep, lines []lineOut) (docTax, []tax.Entry, error) {
	tls := make([]taxLine, len(lines))
	lineIDs := make([]uuid.UUID, len(lines))
	for i, lo := range lines {
		tls[i] = taxLine{itemID: lo.item.ID, categoryID: lo.item.CategoryID, groupID: preps[i].in.TaxGroupID, amount: lo.res.LineTotal}
		lineIDs[i] = lo.res.ID
	}
	dt, err := calcSalesTax(ctx, tx, env.companyID, env.partyID, env.date, docInclusive, tls)
	if err != nil || !dt.taxed() {
		return dt, nil, err
	}
	var upd, groups []uuid.UUID
	var taxes, totals, profits []string
	var below []bool
	for i := range lines {
		if dt.groups[i] == uuid.Nil {
			continue
		}
		lo := &lines[i]
		net, t := dt.line(i)
		lo.gross = lo.gross.Sub(lo.res.LineTotal.Sub(net)) // the tax inside an inclusive price
		lo.res.LineTotal, lo.res.TaxGroupID, lo.res.TaxAmount = net, dt.groups[i], t
		lo.res.Profit = net.Sub(lo.res.CostTotal)
		lo.res.BelowCost = !preps[i].in.IsFree && net.LessThan(lo.res.CostTotal)
		upd, groups = append(upd, lo.res.ID), append(groups, dt.groups[i])
		taxes, totals, profits = append(taxes, t.String()), append(totals, net.String()), append(profits, lo.res.Profit.String())
		below = append(below, lo.res.BelowCost)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE sales.invoice_lines l SET tax_group_id = u.g, tax_amount = u.t, line_total = u.n, profit = u.p, below_cost = u.b
		FROM unnest($2::uuid[], $3::uuid[], $4::numeric[], $5::numeric[], $6::numeric[], $7::boolean[]) AS u(id, g, t, n, p, b)
		WHERE l.id = u.id AND l.doc_date = $1`, env.date, upd, groups, taxes, totals, profits, below); err != nil {
		return dt, nil, err
	}
	return dt, dt.entries(lineIDs), nil
}

// postLine prices one line, takes its stock (or its components' stock) and stores it.
func (s *Service) postLine(ctx context.Context, tx pgx.Tx, env saleEnv, lineNo int, p linePrep) (lineOut, error) {
	l, item := p.in, p.item
	lo := lineOut{item: item}
	lineID := ids.New()
	fromState := l.FromState
	if fromState == "" {
		fromState = inventory.StateAvailable
	}
	basis := l.PriceBasis
	if basis == "" {
		basis = "qty"
	}
	if basis != "qty" && basis != "qty2" {
		return lo, apperr.Validation("bad_price_basis", "line %d: price basis must be qty or qty2", lineNo)
	}
	if basis == "qty2" && !item.Dual() {
		return lo, apperr.Validation("bad_price_basis", "line %d: %s is not tracked in two units", lineNo, item.Name)
	}
	if l.Discount.IsNegative() || l.Amount.IsNegative() || l.Qty.IsNegative() || l.Qty2.IsNegative() {
		return lo, apperr.Validation("bad_line", "line %d: quantities and amounts cannot be negative", lineNo)
	}
	uomID, err := resolveUom(ctx, tx, item, l.UomID, l.Uom)
	if err != nil {
		return lo, err
	}
	avg := dec.Zero
	if item.Dual() {
		if avg, err = inventory.LotAvg(ctx, tx, item, l.LotID); err != nil {
			return lo, err
		}
	}
	one, err := inventory.ToBase(ctx, tx, item, avg, dec.I(1), uomID)
	if err != nil {
		return lo, err
	}

	// Price.
	price := dec.Zero
	priceUomID := uuid.Nil
	if basis == "qty2" {
		if priceUomID, err = resolveUom(ctx, tx, inventory.Item{BaseUomID: item.SecondaryUomID}, l.PriceUomID, l.PriceUom); err != nil {
			return lo, err
		}
	}
	switch {
	case l.IsFree:
	case l.UnitPrice != nil:
		price = *l.UnitPrice
	case basis == "qty2":
		return lo, apperr.Validation("price_required", "line %d: a price per second unit is required", lineNo)
	default:
		if price, err = defaultPrice(ctx, tx, item, uomID, one.Factor, l.Qty, env.priceListID, env.date); err != nil {
			return lo, err
		}
	}
	if price.IsNegative() {
		return lo, apperr.Validation("bad_price", "line %d: the price cannot be negative", lineNo)
	}
	if !l.IsFree && basis == "qty" {
		if err := checkMRP(env.pharma, item, price, one.Factor, lineNo); err != nil {
			return lo, err
		}
	}
	if !l.trustedPrice {
		if err := checkPricePermissions(ctx, tx, item, l, basis, price, uomID, one.Factor, env); err != nil {
			return lo, err
		}
	}
	// Price-only menu choices (R1) add to the price after the price check: they are not a price change.
	if !l.IsFree && l.modDelta.IsPositive() {
		if l.Amount.IsPositive() {
			return lo, apperr.Validation("bad_amount_line", "line %d: a line with menu choices cannot be sold by amount", lineNo)
		}
		price = price.Add(l.modDelta)
	}

	// Quantity. "Sell by amount" derives it from the amount (ADR-0005).
	entered := l.Qty
	amountMode := l.Amount.IsPositive()
	if amountMode {
		if l.IsFree || basis == "qty2" || !price.IsPositive() || l.Discount.IsPositive() {
			return lo, apperr.Validation("bad_amount_line", "line %d: selling by amount needs a price and cannot be combined with a discount, a free line or a second-unit price", lineNo)
		}
		if entered, err = inventory.RoundQty(ctx, tx, dec.Div(l.Amount, price), uomID); err != nil {
			return lo, err
		}
	}
	if !entered.IsPositive() {
		return lo, apperr.Validation("bad_qty", "line %d: quantity must be greater than zero", lineNo)
	}
	conv, err := inventory.ToBase(ctx, tx, item, avg, entered, uomID)
	if err != nil {
		return lo, err
	}
	if !conv.Qty.IsPositive() {
		return lo, apperr.Validation("bad_qty", "line %d: quantity is too small for the item's unit", lineNo)
	}

	// The measured second quantity, in the item's secondary unit.
	var actual2 *dec.Decimal
	if item.Dual() && l.Qty2.IsPositive() {
		q2uom := priceUomID
		if q2uom == uuid.Nil {
			if q2uom, err = resolveUom(ctx, tx, inventory.Item{BaseUomID: item.SecondaryUomID}, l.PriceUomID, l.PriceUom); err != nil {
				return lo, err
			}
		}
		a, err := secondaryQty(ctx, tx, item, l.Qty2, q2uom)
		if err != nil {
			return lo, err
		}
		actual2 = &a
	}

	// Stock.
	cost, qty2, expected2 := dec.Zero, dec.Zero, dec.Zero
	lotID := l.LotID
	type compRow struct {
		itemID          uuid.UUID
		qty, qty2, cost dec.Decimal
	}
	var compRows []compRow
	var serialID uuid.UUID // the unit sold, when the line sold one serial
	switch {
	case l.preCost != nil:
		cost, qty2 = dec.Money(*l.preCost), l.preQty2
	case item.Stocked():
		moves, exp, err := s.buildMoves(ctx, tx, env, item, lotID, fromState, conv, actual2, lineID)
		if err != nil {
			return lo, err
		}
		expected2 = exp
		posted, err := inventory.Post(ctx, tx, env.companyID, moves)
		if err != nil {
			return lo, err
		}
		lo.posted = posted
		lots := map[uuid.UUID]bool{}
		for _, pm := range posted {
			cost, qty2 = cost.Add(pm.Cost()), qty2.Add(pm.Move.Qty2.Neg())
			lots[pm.Move.LotID] = true
		}
		if lotID == uuid.Nil && len(lots) == 1 && len(posted) > 0 {
			lotID = posted[0].Move.LotID
		}
		if fromState == inventory.StateAvailable {
			if serialID, err = inventory.IssueSerials(ctx, tx, env.companyID, item, conv.Qty, l.Serials, env.invoiceID, env.date); err != nil {
				return lo, err
			}
		}
	case len(p.comps) > 0:
		for _, c := range p.comps {
			cconv := inventory.Conv{Qty: dec.Qty(c.per.Mul(conv.Qty)), Factor: dec.I(1)}
			moves, _, err := s.buildMoves(ctx, tx, env, c.item, uuid.Nil, fromState, cconv, nil, lineID)
			if err != nil {
				return lo, err
			}
			posted, err := inventory.Post(ctx, tx, env.companyID, moves)
			if err != nil {
				return lo, err
			}
			row := compRow{itemID: c.item.ID, qty: cconv.Qty}
			for _, pm := range posted {
				row.cost, row.qty2 = row.cost.Add(pm.Cost()), row.qty2.Add(pm.Move.Qty2.Neg())
			}
			cost = cost.Add(row.cost)
			compRows = append(compRows, row)
			lo.posted = append(lo.posted, posted...)
		}
	}

	// Amounts.
	gross, pricedQty := dec.Zero, entered
	switch {
	case l.IsFree:
	case basis == "qty2":
		pricedQty = l.Qty2
		if !pricedQty.IsPositive() {
			if pricedQty, err = inventory.SecondaryIn(ctx, tx, item, qty2, priceUomID); err != nil {
				return lo, err
			}
		}
		gross = money2(pricedQty.Mul(price))
	default:
		gross = money2(entered.Mul(price))
	}
	if amountMode {
		lo.rounding = dec.Money(l.Amount).Sub(gross)
	}
	discount := dec.Zero
	if !l.IsFree {
		discount = dec.Money(l.Discount)
	}
	if discount.GreaterThan(gross) {
		return lo, apperr.Validation("bad_discount", "line %d: the discount is more than the line amount", lineNo)
	}
	lineTotal := gross.Sub(discount)
	below := !l.IsFree && lineTotal.LessThan(cost)
	unitCost := dec.Cost(dec.Div(cost, conv.Qty))

	if _, err := tx.Exec(ctx, `
		INSERT INTO sales.invoice_lines (id, tenant_id, company_id, invoice_id, doc_date, line_no, item_id, lot_id, entered_qty, entered_uom_id, uom_factor,
			qty, qty2, price_uom_id, price_basis, priced_qty, unit_price, discount, line_total, unit_cost, cost_total, profit, is_free, below_cost,
			from_state, delivery_line_id, serial_id, parent_line_id, modifier_option_id, note)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27, $28, $29, $30)`,
		lineID, env.tenantID, env.companyID, env.invoiceID, env.date, lineNo, item.ID, nullUUID(lotID), entered, uomID, dec.Cost(conv.Factor),
		conv.Qty, qty2, nullUUID(priceUomID), basis, pricedQty, dec.Cost(price), discount, lineTotal, unitCost, cost, lineTotal.Sub(cost),
		l.IsFree, below, fromState, nullUUID(l.deliveryLineID), nullUUID(serialID), nullUUID(p.parentLineID), nullUUID(l.modOptionID), nullStr(l.Note)); err != nil {
		return lo, err
	}
	for _, c := range compRows {
		if _, err := tx.Exec(ctx, `INSERT INTO sales.invoice_line_components (id, tenant_id, invoice_line_id, invoice_doc_date, item_id, qty, qty2, cost) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			ids.New(), env.tenantID, lineID, env.date, c.itemID, c.qty, c.qty2, c.cost); err != nil {
			return lo, err
		}
	}
	// A measured weight that differs from the expected one is logged; it carries no value because
	// cost follows the base quantity (docs/07 dual-unit items).
	if actual2 != nil && l.Qty2.IsPositive() && !actual2.Equal(expected2) && l.preCost == nil {
		if _, err := tx.Exec(ctx, `
			INSERT INTO inventory.weight_variances (id, tenant_id, company_id, doc_date, item_id, lot_id, source_type, source_id, source_line_id, expected_qty2, actual_qty2, diff_qty2, value)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, 0)`,
			ids.New(), env.tenantID, env.companyID, env.date, item.ID, lotID, SrcInvoice, env.invoiceID, lineID, expected2, *actual2, actual2.Sub(expected2)); err != nil {
			return lo, err
		}
	}

	lo.gross, lo.discount = gross, discount
	lo.res = SaleLineResult{ID: lineID, ItemID: item.ID, LotID: lotID, Qty: conv.Qty, Qty2: qty2, UnitPrice: price,
		LineTotal: lineTotal, UnitCost: unitCost, CostTotal: cost, Profit: lineTotal.Sub(cost), BelowCost: below,
		ParentLineID: p.parentLineID, Note: l.Note}
	return lo, nil
}

// checkPricePermissions enforces the price rules a cashier may not break on their own: a free line or
// a discount needs sales.discount.apply, a price other than the list price needs sales.price.override,
// and a price under the item's minimum needs sales.price.below_min.
func checkPricePermissions(ctx context.Context, tx pgx.Tx, item inventory.Item, l SaleLine, basis string, price dec.Decimal, uomID uuid.UUID, factor dec.Decimal, env saleEnv) error {
	if (l.IsFree || l.Discount.IsPositive()) && !l.scheme {
		if err := require(ctx, PermDiscountApply, "give a discount or a free item"); err != nil {
			return err
		}
	}
	if l.IsFree || basis != "qty" {
		return nil
	}
	if l.UnitPrice != nil {
		list, err := defaultPrice(ctx, tx, item, uomID, factor, l.Qty, env.priceListID, env.date)
		if err != nil {
			return err
		}
		if !dec.Cost(list).Equal(dec.Cost(price)) {
			if err := require(ctx, PermPriceOverride, "change the price"); err != nil {
				return err
			}
		}
	}
	var minPrice *dec.Decimal
	if err := tx.QueryRow(ctx, `SELECT min_price FROM inventory.items WHERE id = $1`, item.ID).Scan(&minPrice); err != nil {
		return err
	}
	if minPrice != nil && minPrice.IsPositive() && factor.IsPositive() && dec.Div(price, factor).LessThan(*minPrice) {
		return require(ctx, PermPriceBelowMin, "sell below the minimum price of "+item.Name)
	}
	return nil
}

// buildMoves chooses the lots for an outgoing quantity and builds the stock moves.
// It returns the moves and the expected second quantity (base quantity × lot average).
// actual2, when given, replaces the expected second quantity and is spread over the lots.
func (s *Service) buildMoves(ctx context.Context, tx pgx.Tx, env saleEnv, item inventory.Item, lotID uuid.UUID, state string, conv inventory.Conv, actual2 *dec.Decimal, lineID uuid.UUID) ([]inventory.Move, dec.Decimal, error) {
	var allocs []inventory.LotAlloc
	// Goods on the shelf never leave from a batch past its date, even before the nightly job marks
	// it expired (pharmacy rule); goods already with a customer (on approval) may still be settled.
	pick := inventory.LotPick{}
	if state == "" || state == inventory.StateAvailable {
		pick.AsOf = env.date
	}
	if lotID != uuid.Nil {
		if !pick.AsOf.IsZero() {
			var lotNo, status string
			var expired bool
			if err := tx.QueryRow(ctx, `SELECT lot_no, status, coalesce(expiry_date < $2::date, false) FROM inventory.lots WHERE id = $1`,
				lotID, env.date.Format("2006-01-02")).Scan(&lotNo, &status, &expired); err != nil {
				return nil, dec.Zero, err
			}
			if expired || status == inventory.LotExpired {
				return nil, dec.Zero, apperr.Conflict("lot_expired", "batch %s of %s is past its expiry date: it cannot be sold", lotNo, item.Name)
			}
			if status != inventory.LotOK {
				return nil, dec.Zero, apperr.Conflict("lot_not_available", "batch %s of %s is %s: it cannot be sold", lotNo, item.Name, status)
			}
		}
		allocs = []inventory.LotAlloc{{LotID: lotID, Qty: conv.Qty}}
	} else {
		var err error
		if allocs, err = inventory.AllocateLotsWith(ctx, tx, env.companyID, item, env.warehouseID, state, conv.Qty, pick); err != nil {
			return nil, dec.Zero, err
		}
	}
	q2 := make([]dec.Decimal, len(allocs))
	expected := dec.Zero
	if item.Dual() {
		for i, a := range allocs {
			avg, err := inventory.LotAvg(ctx, tx, item, a.LotID)
			if err != nil {
				return nil, dec.Zero, err
			}
			q2[i] = dec.Qty(a.Qty.Mul(avg))
			// The last units of a balance take whatever second quantity is left on it.
			var bq, bq2 dec.Decimal
			err = tx.QueryRow(ctx, `
				SELECT qty, qty2 FROM inventory.stock_balances
				WHERE company_id = $1 AND item_id = $2 AND lot_id = $3 AND warehouse_id = $4 AND bin_id = $5 AND state = $6`,
				env.companyID, item.ID, a.LotID, env.warehouseID, uuid.Nil, state).Scan(&bq, &bq2)
			if err != nil && err != pgx.ErrNoRows {
				return nil, dec.Zero, err
			}
			if err == nil && bq.Equal(a.Qty) {
				q2[i] = bq2
			}
			expected = expected.Add(q2[i])
		}
		use := actual2
		if use == nil && conv.ViaSecondary {
			use = &conv.Qty2 // sold by the second unit: the entered count is what leaves
		}
		if use != nil {
			left := *use
			for i, a := range allocs {
				if i == len(allocs)-1 {
					q2[i] = left
					break
				}
				q2[i] = dec.Qty(use.Mul(a.Qty).Div(conv.Qty))
				left = left.Sub(q2[i])
			}
		}
	}
	moves := make([]inventory.Move, len(allocs))
	for i, a := range allocs {
		moves[i] = inventory.Move{
			Date: env.date, ItemID: item.ID, LotID: a.LotID, WarehouseID: env.warehouseID, State: state,
			Qty: a.Qty.Neg(), Qty2: q2[i].Neg(), MoveType: "sale", SourceType: env.srcType, SourceID: env.srcID,
			SourceLineID: lineID, PartyID: env.partyID,
		}
	}
	return moves, expected, nil
}

// checkCredit applies the customer's credit policy after a sale has been booked: the balance may
// not go over the credit limit and no earlier bill may be overdue. With the "block" policy the sale
// fails unless override is set; with "warn" the codes are returned as warnings.
// extra is exposure not yet in the ledger (a sales order that has not been invoiced).
func checkCredit(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, c customer, date time.Time, exceptOpenItem uuid.UUID, extra dec.Decimal, override bool) ([]string, error) {
	bal, err := acct.PartyBalance(ctx, tx, companyID, c.ID, acct.SideAR)
	if err != nil {
		return nil, err
	}
	bal = bal.Add(extra)
	var overdue dec.Decimal
	if err := tx.QueryRow(ctx, `
		SELECT coalesce(sum(open_amount), 0) FROM acct.open_items
		WHERE company_id = $1 AND party_id = $2 AND side = 'ar' AND open_amount > 0 AND due_date < $3 AND id <> $4`,
		companyID, c.ID, date, exceptOpenItem).Scan(&overdue); err != nil {
		return nil, err
	}
	var problems []*apperr.Error
	if c.CreditLimit.IsPositive() && bal.GreaterThan(c.CreditLimit) {
		problems = append(problems, apperr.Conflict("credit_limit_exceeded", "%s would owe %s, over the credit limit of %s", c.Name, bal.StringFixed(2), c.CreditLimit.StringFixed(2)))
	}
	if overdue.IsPositive() {
		problems = append(problems, apperr.Conflict("credit_overdue", "%s has %s overdue", c.Name, overdue.StringFixed(2)))
	}
	if len(problems) == 0 {
		return nil, nil
	}
	if c.CreditPolicy == "block" {
		if !override {
			return nil, problems[0]
		}
		if who, _ := tenancy.From(ctx); !who.Can(PermOverrideCredit) {
			return nil, apperr.Forbidden("forbidden", "You do not have the permission to override a credit block.")
		}
	}
	var warnings []string
	for _, p := range problems {
		warnings = append(warnings, p.Code)
	}
	return warnings, nil
}

func addDailySummary(ctx context.Context, tx pgx.Tx, tenant, companyID uuid.UUID, date time.Time, branchID, itemID, customerID, salespersonID uuid.UUID, qty, revenue, cost, profit dec.Decimal) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO sales.daily_sales_summary AS s (tenant_id, company_id, sale_date, branch_id, item_id, customer_id, salesperson_id, sale_hour, qty, revenue, cost, profit)
		VALUES ($1, $2, $3, $4, $5, $6, $7, extract(hour from now())::int, $8, $9, $10, $11)
		ON CONFLICT (tenant_id, company_id, sale_date, branch_id, item_id, customer_id, salesperson_id, sale_hour)
		DO UPDATE SET qty = s.qty + EXCLUDED.qty, revenue = s.revenue + EXCLUDED.revenue, cost = s.cost + EXCLUDED.cost, profit = s.profit + EXCLUDED.profit`,
		tenant, companyID, date, branchID, itemID, customerID, salespersonID, qty, revenue, cost, profit)
	return err
}

// InvoiceLine is a stored invoice line.
type InvoiceLine struct {
	ID             uuid.UUID   `json:"id"`
	LineNo         int         `json:"line_no"`
	ItemID         uuid.UUID   `json:"item_id"`
	ItemName       string      `json:"item_name"`
	LotID          uuid.UUID   `json:"lot_id"`
	LotNo          string      `json:"lot_no,omitempty"`
	EnteredQty     dec.Decimal `json:"entered_qty"`
	EnteredUomID   uuid.UUID   `json:"entered_uom_id"`
	UomCode        string      `json:"uom_code,omitempty"` // the unit entered_qty is in
	Qty            dec.Decimal `json:"qty"`                // base units, like returned_qty
	BaseUomCode    string      `json:"base_uom_code,omitempty"`
	Qty2           dec.Decimal `json:"qty2"`
	PriceBasis     string      `json:"price_basis"`
	PricedQty      dec.Decimal `json:"priced_qty"`
	UnitPrice      dec.Decimal `json:"unit_price"`
	Discount       dec.Decimal `json:"discount"`
	LineTotal      dec.Decimal `json:"line_total"` // without tax
	TaxGroupID     uuid.UUID   `json:"tax_group_id"`
	TaxAmount      dec.Decimal `json:"tax_amount"`
	UnitCost       dec.Decimal `json:"unit_cost"`
	CostTotal      dec.Decimal `json:"cost_total"`
	Profit         dec.Decimal `json:"profit"`
	IsFree         bool        `json:"is_free"`
	BelowCost      bool        `json:"below_cost"`
	ReturnedQty    dec.Decimal `json:"returned_qty"`
	ReturnedAmount dec.Decimal `json:"returned_amount"`
	ReturnedCost   dec.Decimal `json:"returned_cost"`
	// ParentLineID: the line this menu choice was made on; Note: choices and instruction (R1).
	ParentLineID uuid.UUID    `json:"parent_line_id"`
	Note         string       `json:"note,omitempty"`
	DealShare    *dec.Decimal `json:"deal_share,omitempty"`
}

// Invoice is a stored sale with its lines.
type Invoice struct {
	// Prescription of a pharmacy sale (X5), when one was given.
	Prescription *Prescription `json:"prescription,omitempty"`
	// Notes is the note typed with the sale: at the till, the job or reference number (phase P).
	Notes      string    `json:"notes,omitempty"`
	ID         uuid.UUID `json:"id"`
	DocNo      string    `json:"doc_no"`
	Date       time.Time `json:"doc_date"`
	Kind       string    `json:"kind"`
	Status     string    `json:"status"`
	CustomerID uuid.UUID `json:"customer_id"`
	// CustomerName is empty for a walk-in sale.
	CustomerName  string      `json:"customer_name,omitempty"`
	Warehouse     uuid.UUID   `json:"warehouse_id"`
	WarehouseName string      `json:"warehouse_name"`
	Subtotal      dec.Decimal `json:"subtotal"`
	Discount      dec.Decimal `json:"discount_total"`
	Rounding      dec.Decimal `json:"rounding"`
	Tax           dec.Decimal `json:"tax_total"`
	Taxes         []TaxTotal  `json:"taxes,omitempty"`
	Total         dec.Decimal `json:"total"`
	Paid          dec.Decimal `json:"paid_amount"`
	Credit        dec.Decimal `json:"credit_amount"`
	// Open is what the customer still owes on the sale, after payments and returns.
	Open      dec.Decimal `json:"open_amount"`
	CostTotal dec.Decimal `json:"cost_total"`
	Profit    dec.Decimal `json:"profit"`
	DueDate   *time.Time  `json:"due_date"`
	BelowCost bool        `json:"below_cost"`
	JournalID uuid.UUID   `json:"journal_id"`
	// PricesIncludeTax says the unit prices include tax.
	PricesIncludeTax bool          `json:"prices_include_tax"`
	Lines            []InvoiceLine `json:"lines"`
}

const zeroUUID = `'00000000-0000-0000-0000-000000000000'::uuid`

// invoiceOpenSQL is what is still owed on invoice v: its open items after payments and returns.
const invoiceOpenSQL = `coalesce((SELECT sum(o.open_amount) FROM acct.open_items o
	WHERE o.tenant_id = v.tenant_id AND o.source_type = '` + SrcInvoice + `' AND o.source_id = v.id), 0)`

func getInvoiceTx(ctx context.Context, tx pgx.Tx, invoiceID uuid.UUID) (Invoice, error) {
	var inv Invoice
	date, err := invoiceDate(ctx, tx, invoiceID)
	if err != nil {
		return inv, err
	}
	err = tx.QueryRow(ctx, `
		SELECT v.id, v.doc_no, v.doc_date, v.kind, v.status, coalesce(v.customer_id, `+zeroUUID+`), coalesce(p.name, ''), v.warehouse_id, w.name,
			v.subtotal, v.discount_total, v.rounding, v.total, v.paid_amount, v.credit_amount, `+invoiceOpenSQL+`, v.cost_total, v.profit, v.due_date,
			v.below_cost, coalesce(v.journal_id, `+zeroUUID+`), v.tax_total, v.prices_include_tax, coalesce(v.notes, '')
		FROM sales.invoices v JOIN core.warehouses w ON w.id = v.warehouse_id LEFT JOIN core.parties p ON p.id = v.customer_id
		WHERE v.id = $1 AND v.doc_date = $2`, invoiceID, date).
		Scan(&inv.ID, &inv.DocNo, &inv.Date, &inv.Kind, &inv.Status, &inv.CustomerID, &inv.CustomerName, &inv.Warehouse, &inv.WarehouseName,
			&inv.Subtotal, &inv.Discount, &inv.Rounding, &inv.Total, &inv.Paid, &inv.Credit, &inv.Open, &inv.CostTotal, &inv.Profit, &inv.DueDate,
			&inv.BelowCost, &inv.JournalID, &inv.Tax, &inv.PricesIncludeTax, &inv.Notes)
	if err == pgx.ErrNoRows {
		return inv, apperr.NotFound("invoice")
	}
	if err != nil {
		return inv, err
	}
	rows, err := tx.Query(ctx, `
		SELECT l.id, l.line_no, l.item_id, i.name, coalesce(l.lot_id, `+zeroUUID+`), coalesce(lt.lot_no, ''), l.entered_qty, l.entered_uom_id,
			coalesce(eu.code, ''), l.qty, coalesce(bu.code, ''), l.qty2, l.price_basis,
			l.priced_qty, l.unit_price, l.discount, l.line_total, coalesce(l.tax_group_id, `+zeroUUID+`), l.tax_amount, l.unit_cost, l.cost_total,
			l.profit, l.is_free, l.below_cost, l.returned_qty, l.returned_amount, l.returned_cost,
			coalesce(l.parent_line_id, `+zeroUUID+`), coalesce(l.note, ''), l.deal_share
		FROM sales.invoice_lines l JOIN inventory.items i ON i.id = l.item_id
		LEFT JOIN inventory.lots lt ON lt.id = l.lot_id
		LEFT JOIN inventory.uoms eu ON eu.id = l.entered_uom_id
		LEFT JOIN inventory.uoms bu ON bu.id = i.base_uom_id
		WHERE l.invoice_id = $1 AND l.doc_date = $2 ORDER BY l.line_no`, invoiceID, date)
	if err != nil {
		return inv, err
	}
	defer rows.Close()
	taxed := false
	for rows.Next() {
		var l InvoiceLine
		if err := rows.Scan(&l.ID, &l.LineNo, &l.ItemID, &l.ItemName, &l.LotID, &l.LotNo, &l.EnteredQty, &l.EnteredUomID, &l.UomCode, &l.Qty, &l.BaseUomCode, &l.Qty2, &l.PriceBasis,
			&l.PricedQty, &l.UnitPrice, &l.Discount, &l.LineTotal, &l.TaxGroupID, &l.TaxAmount, &l.UnitCost, &l.CostTotal,
			&l.Profit, &l.IsFree, &l.BelowCost, &l.ReturnedQty, &l.ReturnedAmount, &l.ReturnedCost, &l.ParentLineID, &l.Note, &l.DealShare); err != nil {
			return inv, err
		}
		taxed = taxed || l.TaxGroupID != uuid.Nil
		inv.Lines = append(inv.Lines, l)
	}
	if err := rows.Err(); err != nil {
		return inv, err
	}
	rows.Close()
	if taxed {
		entries, err := tax.JournalEntries(ctx, tx, inv.JournalID)
		if err != nil {
			return inv, err
		}
		inv.Taxes = codeTotals(entries)
	}
	inv.Prescription, err = PrescriptionOf(ctx, tx, inv.ID)
	return inv, err
}

// GetInvoice returns a sale with its lines.
func (s *Service) GetInvoice(ctx context.Context, invoiceID uuid.UUID) (Invoice, error) {
	var inv Invoice
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		inv, err = getInvoiceTx(ctx, tx, invoiceID)
		return err
	})
	return inv, err
}

func loadSaleResult(ctx context.Context, tx pgx.Tx, invoiceID uuid.UUID) (SaleResult, error) {
	inv, err := getInvoiceTx(ctx, tx, invoiceID)
	if err != nil {
		return SaleResult{}, err
	}
	out := SaleResult{ID: inv.ID, DocNo: inv.DocNo, Kind: inv.Kind, Date: inv.Date, CustomerID: inv.CustomerID, Subtotal: inv.Subtotal,
		Discount: inv.Discount, Rounding: inv.Rounding, Tax: inv.Tax, Taxes: inv.Taxes, Total: inv.Total, Paid: inv.Paid, Credit: inv.Credit,
		CostTotal: inv.CostTotal, Profit: inv.Profit, DueDate: inv.DueDate, BelowCost: inv.BelowCost, PricesIncludeTax: inv.PricesIncludeTax,
		JournalID: inv.JournalID}
	for _, l := range inv.Lines {
		out.Lines = append(out.Lines, SaleLineResult{ID: l.ID, ItemID: l.ItemID, LotID: l.LotID, Qty: l.Qty, Qty2: l.Qty2, UnitPrice: l.UnitPrice,
			LineTotal: l.LineTotal, TaxGroupID: l.TaxGroupID, TaxAmount: l.TaxAmount, UnitCost: l.UnitCost, CostTotal: l.CostTotal, Profit: l.Profit,
			BelowCost: l.BelowCost})
	}
	return out, nil
}

// AsAgreed marks a line whose price and choices were agreed elsewhere (an order from a delivery platform): it is sold
// at its price, without asking for the menu's choices or a right to change prices.
func (l SaleLine) AsAgreed() SaleLine {
	l.trustedPrice = true
	return l
}
