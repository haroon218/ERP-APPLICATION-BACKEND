// Package sales is the selling module: Quick Sale / POS receipt / invoice (one posting path), sales
// returns, customer credit (khata, due list, installments, late fees, write-offs), cash loans,
// goods on approval and the advanced chain quotation → sales order → delivery → invoice.
//
// Every command runs in one database transaction: the document, its stock moves (inventory.Post),
// its journal (acct.Post) and its party ledger rows commit together or not at all.
package sales

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Source types written on stock moves, journals, ledger rows, open items and document links.
const (
	SrcInvoice      = "sales.invoice"
	SrcReturn       = "sales.sales_return"
	SrcLoan         = "sales.loan"
	SrcApprovalNote = "sales.approval_note"
	SrcDelivery     = "sales.delivery"
	SrcSalesOrder   = "sales.sales_order"
	SrcQuotation    = "sales.quotation"
	SrcInstallment  = "sales.installment"
	SrcWriteOff     = "sales.write_off"
	SrcPayment      = "acct.payment"
)

// Permissions checked inside the use cases (docs/15). The HTTP layer checks the document
// permissions (sales.quick_sale.post, sales.invoice.post, ...) before calling them.
const (
	PermProfitView      = "sales.profit.view"
	PermPriceOverride   = "sales.price.override"
	PermPriceBelowMin   = "sales.price.below_min"
	PermDiscountApply   = "sales.discount.apply"
	PermSellOnCredit    = "sales.credit.sell_on_credit"
	PermOverrideCredit  = "sales.credit.override_limit"
	PermBadDebtWriteOff = "sales.bad_debt.write_off"
)

func require(ctx context.Context, perm, what string) error {
	who, ok := tenancy.From(ctx)
	if !ok {
		return tenancy.ErrNoIdentity
	}
	if !who.Can(perm) {
		return apperr.Forbidden("forbidden", "You do not have the permission %q needed to %s.", perm, what)
	}
	return nil
}

// Component is one part of a virtual combo: Qty of ItemID (in its base unit) per one combo.
type Component struct {
	ItemID uuid.UUID
	Qty    dec.Decimal
}

// ComboResolver returns the components of a virtual combo item (an item of type "combo", which has
// no stock of its own). ok is false when the item has no recipe. The manufacturing module provides
// the real resolver; the sales module only depends on this function type.
type ComboResolver func(ctx context.Context, tx pgx.Tx, itemID uuid.UUID) (components []Component, ok bool, err error)

// EventSink is an optional extra hook that receives every domain event inside the posting
// transaction, after it has been written to the outbox. Stock and ledgers never depend on it.
type EventSink func(ctx context.Context, tx pgx.Tx, event string, payload map[string]any) error

// Service exposes the sales use cases. Each method runs in its own transaction; when the context
// already carries a transaction (tenancy.WithTx) the method joins it.
type Service struct {
	Pool *pgxpool.Pool
	// Combos resolves virtual combos (Mount wires the manufacturing module's recipes). Nil means
	// combos cannot be sold.
	Combos ComboResolver
	// Events is optional; every event always goes to the outbox (events.Emit) and the audit log.
	Events EventSink
}

// eventMeta maps each domain event to the audited entity, the payload key holding its id and the
// audit action.
var eventMeta = map[string]struct{ entity, idKey, action string }{
	"sales.invoice.posted":       {SrcInvoice, "invoice_id", audit.ActionPost},
	"sales.invoice.cancelled":    {SrcInvoice, "invoice_id", audit.ActionCancel},
	"sales.return.posted":        {SrcReturn, "return_id", audit.ActionPost},
	"sales.payment.received":     {SrcPayment, "payment_id", audit.ActionPost},
	"sales.bad_debt.written_off": {SrcWriteOff, "write_off_id", audit.ActionPost},
	"sales.loan.posted":          {SrcLoan, "loan_id", audit.ActionPost},
	"sales.loan.repaid":          {SrcPayment, "payment_id", audit.ActionPost},
	"sales.approval.issued":      {SrcApprovalNote, "approval_note_id", audit.ActionPost},
	"sales.approval.settled":     {SrcApprovalNote, "approval_note_id", audit.ActionUpdate},
	"sales.order.confirmed":      {SrcSalesOrder, "sales_order_id", audit.ActionCreate},
	"sales.order.cancelled":      {SrcSalesOrder, "sales_order_id", audit.ActionCancel},
	"sales.order.released":       {SrcSalesOrder, "sales_order_id", audit.ActionApprove},
	"sales.delivery.posted":      {SrcDelivery, "delivery_id", audit.ActionPost},
	"sales.quotation.created":    {SrcQuotation, "quotation_id", audit.ActionCreate},
	"sales.installments.planned": {"sales.installment_plan", "plan_id", audit.ActionCreate},
	"sales.late_fee.charged":     {SrcInstallment, "installment_id", audit.ActionPost},
	"sales.reminder.logged":      {"sales.reminder", "reminder_id", audit.ActionCreate},

	"sales.commission_rule.created":     {SrcCommissionRule, "rule_id", audit.ActionCreate},
	"sales.commission_rule.deactivated": {SrcCommissionRule, "rule_id", audit.ActionUpdate},
}

// emit records a business command inside its transaction: one audit row and one outbox event.
func (s *Service) emit(ctx context.Context, tx pgx.Tx, event string, payload map[string]any) error {
	meta, ok := eventMeta[event]
	if !ok {
		return fmt.Errorf("sales: unknown event %q", event)
	}
	id, _ := payload[meta.idKey].(uuid.UUID)
	if err := audit.Write(ctx, tx, meta.entity, id, meta.action, nil, payload); err != nil {
		return err
	}
	if err := events.Emit(ctx, tx, event, meta.entity, id, payload); err != nil {
		return err
	}
	if s.Events == nil {
		return nil
	}
	return s.Events(ctx, tx, event, payload)
}

// Tender is money taken at the time of sale. Method alone (Amount zero) pays everything still open.
type Tender struct {
	Method    string      `json:"method"` // cash, bank, card, cheque, wallet
	Amount    dec.Decimal `json:"amount"`
	Reference string      `json:"reference"`
	// Role, set by posting code only, is the account role the tender debits instead of its method's
	// (a POS receipt paid from stored value or with the credit of an exchange, ADR-0020).
	Role string `json:"-"`
}

// refundRole is the account role a refund is paid from: the method's money account, the stored
// value liability for a store-credit voucher, or the POS clearing account for the credit of a
// return used in an exchange in the same cart (ADR-0020).
func refundRole(method string) (string, error) {
	switch method {
	case RefundStoreCredit:
		return acct.RoleStoredValue, nil
	case RefundExchange:
		return acct.RolePOSClearing, nil
	case RefundCOD:
		return acct.RoleRiderCash, nil
	}
	return acct.MethodRole(method)
}

// Refund methods that do not pay money out: a store-credit voucher is issued (the POS records the
// voucher), or the credit pays for a new sale in the same cart (a POS exchange).
const (
	RefundStoreCredit = "store_credit"
	RefundExchange    = "exchange"
	// RefundCOD undoes cash on delivery that was never collected.
	RefundCOD = "cod"
)

// customer is the part of a customer the posting code needs.
type customer struct {
	ID            uuid.UUID
	Name          string
	CreditLimit   dec.Decimal
	CreditDays    int
	CreditPolicy  string
	PriceListID   uuid.UUID
	SalespersonID uuid.UUID
}

func loadCustomer(ctx context.Context, tx pgx.Tx, companyID, partyID uuid.UUID) (customer, error) {
	c := customer{ID: partyID, CreditPolicy: "warn"}
	var isCustomer bool
	var limit *dec.Decimal
	var days *int
	var policy *string
	var priceList, salesperson *uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT p.name, p.is_customer, cp.credit_limit, cp.credit_days, cp.credit_policy, cp.price_list_id, cp.salesperson_id
		FROM core.parties p LEFT JOIN core.customer_profiles cp ON cp.party_id = p.id
		WHERE p.id = $1 AND p.company_id = $2`, partyID, companyID).
		Scan(&c.Name, &isCustomer, &limit, &days, &policy, &priceList, &salesperson)
	if err == pgx.ErrNoRows {
		return c, apperr.NotFound("customer")
	}
	if err != nil {
		return c, err
	}
	if !isCustomer {
		return c, apperr.Validation("not_a_customer", "%s is not set up as a customer", c.Name)
	}
	if limit != nil {
		c.CreditLimit = *limit
	}
	if days != nil {
		c.CreditDays = *days
	}
	if policy != nil {
		c.CreditPolicy = *policy
	}
	if priceList != nil {
		c.PriceListID = *priceList
	}
	if salesperson != nil {
		c.SalespersonID = *salesperson
	}
	return c, nil
}

// loadParty checks that a party of this company exists and returns its name.
func loadParty(ctx context.Context, tx pgx.Tx, companyID, partyID uuid.UUID) (string, error) {
	var name string
	err := tx.QueryRow(ctx, `SELECT name FROM core.parties WHERE id = $1 AND company_id = $2`, partyID, companyID).Scan(&name)
	if err == pgx.ErrNoRows {
		return "", apperr.NotFound("party")
	}
	return name, err
}

// checkWarehouse returns the branch of a warehouse of this company.
func checkWarehouse(ctx context.Context, tx pgx.Tx, companyID, warehouseID uuid.UUID) (uuid.UUID, error) {
	var branch *uuid.UUID
	err := tx.QueryRow(ctx, `SELECT branch_id FROM core.warehouses WHERE id = $1 AND company_id = $2`, warehouseID, companyID).Scan(&branch)
	if err == pgx.ErrNoRows {
		return uuid.Nil, apperr.Validation("warehouse_not_found", "the warehouse does not exist")
	}
	if err != nil {
		return uuid.Nil, err
	}
	if branch == nil {
		return uuid.Nil, nil
	}
	return *branch, nil
}

func link(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, fromType string, fromID uuid.UUID, toType string, toID uuid.UUID, relation string) error {
	id, ok := tenancy.From(ctx)
	if !ok {
		return tenancy.ErrNoIdentity
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO core.document_links (id, tenant_id, company_id, from_type, from_id, to_type, to_id, relation)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, ids.New(), id.TenantID, companyID, fromType, fromID, toType, toID, relation)
	return err
}

// resolveUom returns the unit of a line: an explicit id, a code, or the item's base unit.
func resolveUom(ctx context.Context, tx pgx.Tx, item inventory.Item, uomID uuid.UUID, code string) (uuid.UUID, error) {
	if uomID != uuid.Nil {
		return uomID, nil
	}
	if code != "" {
		return inventory.UomID(ctx, tx, code)
	}
	return item.BaseUomID, nil
}

// secondaryQty converts a quantity given in uomID into the item's secondary unit
// (2.530 kg → 2,530 g for an item whose second measure is grams).
func secondaryQty(ctx context.Context, tx pgx.Tx, item inventory.Item, qty dec.Decimal, uomID uuid.UUID) (dec.Decimal, error) {
	if uomID == uuid.Nil || uomID == item.SecondaryUomID {
		return dec.Qty(qty), nil
	}
	var cat, secCat uuid.UUID
	var f, secF dec.Decimal
	if err := tx.QueryRow(ctx, `SELECT category_id, factor_to_ref FROM inventory.uoms WHERE id = $1`, uomID).Scan(&cat, &f); err != nil {
		if err == pgx.ErrNoRows {
			return dec.Zero, apperr.Validation("uom_not_found", "unit does not exist")
		}
		return dec.Zero, err
	}
	if err := tx.QueryRow(ctx, `SELECT category_id, factor_to_ref FROM inventory.uoms WHERE id = $1`, item.SecondaryUomID).Scan(&secCat, &secF); err != nil {
		return dec.Zero, err
	}
	if cat != secCat || secF.IsZero() {
		return dec.Zero, apperr.Validation("uom_not_convertible", "unit cannot be used for the second measure of item %s", item.Name)
	}
	return dec.Qty(qty.Mul(f).Div(secF)), nil
}

// defaultPrice finds the price of one entered unit: the customer's price list, then the price set
// on the item's alternate unit, then the item's sale price times the unit factor.
func defaultPrice(ctx context.Context, tx pgx.Tx, item inventory.Item, uomID uuid.UUID, factor, qty dec.Decimal, priceListID uuid.UUID, date time.Time) (dec.Decimal, error) {
	if priceListID != uuid.Nil {
		var p dec.Decimal
		err := tx.QueryRow(ctx, `
			SELECT price FROM inventory.price_list_items
			WHERE price_list_id = $1 AND item_id = $2 AND uom_id = $3 AND min_qty <= $4
			  AND (valid_from IS NULL OR valid_from <= $5) AND (valid_to IS NULL OR valid_to >= $5)
			ORDER BY min_qty DESC LIMIT 1`, priceListID, item.ID, uomID, qty, date).Scan(&p)
		if err == nil {
			return p, nil
		}
		if err != pgx.ErrNoRows {
			return dec.Zero, err
		}
	}
	if uomID != item.BaseUomID {
		var p *dec.Decimal
		err := tx.QueryRow(ctx, `SELECT sale_price FROM inventory.item_uoms WHERE item_id = $1 AND uom_id = $2`, item.ID, uomID).Scan(&p)
		if err != nil && err != pgx.ErrNoRows {
			return dec.Zero, err
		}
		if p != nil && p.IsPositive() {
			return *p, nil
		}
	}
	return dec.Cost(item.SalePrice.Mul(factor)), nil
}

// lockPools locks the cost pools of the items in a stable order before a document posts stock in
// several steps, so two documents that touch the same items in a different order cannot deadlock.
func lockPools(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, itemIDs []uuid.UUID) error {
	if len(itemIDs) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `
		SELECT id FROM inventory.cost_pools WHERE company_id = $1 AND item_id = ANY($2)
		ORDER BY item_id, lot_id FOR UPDATE`, companyID, itemIDs)
	return err
}

// money2 rounds an amount to the 2 decimals shown on documents (ADR-0005).
func money2(d dec.Decimal) dec.Decimal { return d.Round(2) }

func minDec(a, b dec.Decimal) dec.Decimal {
	if a.LessThan(b) {
		return a
	}
	return b
}

func userID(ctx context.Context) *uuid.UUID {
	id, _ := tenancy.From(ctx)
	return nullUUID(id.UserID)
}

func tenantID(ctx context.Context) (uuid.UUID, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return uuid.Nil, tenancy.ErrNoIdentity
	}
	return id.TenantID, nil
}

func nullUUID(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}

func nullStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func nullDate(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func dateOnly(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// docDate returns the date of a document: the given one, or today.
func docDate(t time.Time) time.Time {
	if t.IsZero() {
		return dateOnly(time.Now().UTC())
	}
	return dateOnly(t)
}

func parseDate(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	if len(s) >= 10 {
		if t, err := time.Parse("2006-01-02", s[:10]); err == nil {
			return t, nil
		}
	}
	return time.Time{}, apperr.Validation("bad_date", "date %q must be YYYY-MM-DD", s)
}

// applyCreditNotes uses credits left on the customer's account by earlier sales returns against a
// new bill. Both sides sit in Accounts Receivable, so only the open items change. Returns what was used.
func applyCreditNotes(ctx context.Context, tx pgx.Tx, companyID, partyID, billOpenItemID uuid.UUID, billOpen dec.Decimal) (dec.Decimal, error) {
	open, err := acct.ListOpenItems(ctx, tx, companyID, partyID, acct.SideAR, true)
	if err != nil {
		return dec.Zero, err
	}
	applied := dec.Zero
	for _, o := range open {
		if !o.Open.IsNegative() || o.SourceType == SrcPayment || !billOpen.Sub(applied).IsPositive() {
			continue
		}
		amt := minDec(o.Open.Neg(), billOpen.Sub(applied))
		if err := acct.ReduceOpenItem(ctx, tx, o.ID, amt.Neg()); err != nil {
			return dec.Zero, err
		}
		applied = applied.Add(amt)
	}
	if applied.IsPositive() {
		if err := acct.ReduceOpenItem(ctx, tx, billOpenItemID, applied); err != nil {
			return dec.Zero, err
		}
	}
	return applied, nil
}

// addMonths adds n calendar months, keeping the day of month but never running past the end of a
// month (31 Jan + 1 month = 28/29 Feb, not 3 Mar).
func addMonths(t time.Time, n int) time.Time {
	first := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, n, 0)
	last := first.AddDate(0, 1, -1).Day()
	day := t.Day()
	if day > last {
		day = last
	}
	return time.Date(first.Year(), first.Month(), day, 0, 0, 0, 0, time.UTC)
}

// invoiceDate returns the date of an invoice from the key registry (sales.invoice_keys, ADR-0010).
// The invoice tables are partitioned by date, so lookups that also give the date read one partition.
func invoiceDate(ctx context.Context, tx pgx.Tx, invoiceID uuid.UUID) (time.Time, error) {
	var d time.Time
	err := tx.QueryRow(ctx, `SELECT doc_date FROM sales.invoice_keys WHERE id = $1`, invoiceID).Scan(&d)
	if err == pgx.ErrNoRows {
		return d, apperr.NotFound("invoice")
	}
	return d, err
}
