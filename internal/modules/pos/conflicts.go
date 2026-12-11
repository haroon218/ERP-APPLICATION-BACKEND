package pos

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Offline-sync conflict codes (docs/10 §8.3). A receipt rung up offline has already happened at the
// counter: goods and money changed hands. It is posted as it was rung up and every rule it broke is
// put in the review queue (pos.sync_conflicts) for a supervisor.
const (
	ConflictPriceChanged  = "PRICE_CHANGED"  // the price charged differs from the server's price
	ConflictItemBlocked   = "ITEM_BLOCKED"   // the item is no longer active
	ConflictNegativeStock = "NEGATIVE_STOCK" // the sale took stock below zero, or is held for stock
	ConflictCreditLimit   = "CREDIT_LIMIT"   // the customer went over the credit limit or is overdue
	ConflictDiscountLimit = "DISCOUNT_LIMIT" // a discount over what the cashier may give
	ConflictPeriodClosed  = "PERIOD_CLOSED"  // posted on the first open date; the offline date is kept
	ConflictShiftClosed   = "SHIFT_CLOSED"   // the shift was closed before the receipt arrived
)

// Conflict is one rule an offline receipt broke. In a sync result only the first block is set; the
// review queue fills the rest.
type Conflict struct {
	ID      uuid.UUID      `json:"id"`
	Code    string         `json:"code"`
	LineNo  int            `json:"line_no,omitempty"`
	ItemID  *uuid.UUID     `json:"item_id,omitempty"`
	Details map[string]any `json:"details"`

	SyncItemID     *uuid.UUID `json:"sync_item_id,omitempty"`
	TerminalID     *uuid.UUID `json:"terminal_id,omitempty"`
	ShiftID        *uuid.UUID `json:"shift_id,omitempty"`
	ClientUUID     *uuid.UUID `json:"client_uuid,omitempty"`
	InvoiceID      *uuid.UUID `json:"invoice_id,omitempty"`
	DocNo          string     `json:"doc_no,omitempty"`
	Held           bool       `json:"held,omitempty"` // the receipt is waiting and has not posted
	Status         string     `json:"status,omitempty"`
	Resolution     string     `json:"resolution,omitempty"`
	ResolutionNote string     `json:"resolution_note,omitempty"`
	ResolvedAt     *time.Time `json:"resolved_at,omitempty"`
	ResolvedBy     *uuid.UUID `json:"resolved_by,omitempty"`
	CreatedAt      *time.Time `json:"created_at,omitempty"`
}

func newConflict(code string, lineNo int, itemID uuid.UUID, details map[string]any) Conflict {
	if details == nil {
		details = map[string]any{}
	}
	return Conflict{ID: ids.New(), Code: code, LineNo: lineNo, ItemID: nullUUID(itemID), Details: details}
}

// heldError is a receipt that cannot be posted yet and waits in the review queue.
type heldError struct {
	conflict            Conflict
	shiftID, terminalID uuid.UUID
	cause               error
}

func (e *heldError) Error() string { return "held: " + e.cause.Error() }
func (e *heldError) Unwrap() error { return e.cause }

// offlinePerms are the sales rules an offline receipt may already have broken at the counter. The
// receipt posts with them granted; each break is flagged for review instead.
var offlinePerms = []string{sales.PermPriceOverride, sales.PermPriceBelowMin, sales.PermDiscountApply, sales.PermOverrideCredit, sales.PermSellOnCredit}

// withPerms returns ctx with the caller's identity holding extra permissions.
func withPerms(ctx context.Context, perms ...string) context.Context {
	id, ok := tenancy.From(ctx)
	if !ok || id.Permissions == nil || len(perms) == 0 {
		return ctx
	}
	p := make(map[string]bool, len(id.Permissions)+len(perms))
	for k, v := range id.Permissions {
		p[k] = v
	}
	for _, x := range perms {
		p[x] = true
	}
	id.Permissions = p
	return tenancy.WithIdentity(ctx, id)
}

func can(ctx context.Context, perm string) bool {
	id, ok := tenancy.From(ctx)
	return ok && id.Can(perm)
}

// checkOrOverride lets action through when the caller holds it. Otherwise it consumes a supervisor's
// override token approved for action, docID and amount (auth.CheckOrOverride, docs/15 "POS PIN
// override"); auth writes the audit row naming the cashier and the supervisor. override is nil when
// the caller's own permission was enough.
//
// With no token it fails with code and tells the register what to ask the supervisor to approve:
// fields override_action, override_amount and override_document_id (absent for no document).
func checkOrOverride(ctx context.Context, tx pgx.Tx, action, token string, docID uuid.UUID, amount dec.Decimal, code, detail string) (*auth.Override, error) {
	amount = dec.Money(amount)
	if strings.TrimSpace(token) == "" && !can(ctx, action) {
		e := apperr.Forbidden(code, "%s", detail)
		e.Fields = map[string]string{"override_action": action, "override_amount": amount.String()}
		if docID != uuid.Nil {
			e.Fields["override_document_id"] = docID.String()
		}
		return nil, e
	}
	return auth.CheckOrOverride(ctx, tx, action, token, docID, amount)
}

// approvalTokens hands out a receipt's supervisor approvals: overrides[action] when the register sent
// one for that action, else the single override_token, which serves one approval only. A receipt
// that needs two approvals (a price and a discount) sends them in overrides.
type approvalTokens struct {
	byAction map[string]string
	single   string
}

// take returns the token for action, or "" when the caller holds action itself.
func (t *approvalTokens) take(ctx context.Context, action string) string {
	if can(ctx, action) {
		return ""
	}
	if tok := strings.TrimSpace(t.byAction[action]); tok != "" {
		return tok
	}
	tok := strings.TrimSpace(t.single)
	t.single = ""
	return tok
}

// ---------------------------------------------------------------------------------------------
// Detection

// linePrice is a line whose entered price is not the price the server would charge.
type linePrice struct {
	lineNo   int
	itemID   uuid.UUID
	charged  dec.Decimal
	list     dec.Decimal
	minPrice *dec.Decimal // per base unit
	changed  bool
	belowMin bool
	value    dec.Decimal // what the line is worth at the entered price
}

// priceChanges checks every line that carries an entered price against the price the sales module
// would charge for it, worked out the same way (customer price list, then the unit's own price, then
// the item price × the unit factor), and against the item's minimum price. Lines the sales module
// will refuse for other reasons (unknown item or unit) are skipped and left to it.
func priceChanges(ctx context.Context, tx pgx.Tx, companyID, customerID uuid.UUID, date time.Time, lines []sales.SaleLine) ([]linePrice, error) {
	var out []linePrice
	var priceList *uuid.UUID
	listLoaded := false
	for i, l := range lines {
		if l.UnitPrice == nil || l.IsFree || (l.PriceBasis != "" && l.PriceBasis != "qty") {
			continue
		}
		item, err := inventory.GetItem(ctx, tx, l.ItemID)
		if err != nil || item.CompanyID != companyID {
			continue
		}
		uomID := l.UomID
		if uomID == uuid.Nil && l.Uom != "" {
			if uomID, err = inventory.UomID(ctx, tx, l.Uom); err != nil {
				continue
			}
		}
		if uomID == uuid.Nil {
			uomID = item.BaseUomID
		}
		factor, err := inventory.Factor(ctx, tx, item, uomID)
		if err != nil {
			continue
		}
		if !listLoaded && customerID != uuid.Nil {
			if err := tx.QueryRow(ctx, `SELECT price_list_id FROM core.customer_profiles WHERE party_id = $1`, customerID).Scan(&priceList); err != nil && err != pgx.ErrNoRows {
				return nil, err
			}
			listLoaded = true
		}
		list, found := dec.Zero, false
		if priceList != nil {
			err := tx.QueryRow(ctx, `
				SELECT price FROM inventory.price_list_items
				WHERE price_list_id = $1 AND item_id = $2 AND uom_id = $3 AND min_qty <= $4
				  AND (valid_from IS NULL OR valid_from <= $5) AND (valid_to IS NULL OR valid_to >= $5)
				ORDER BY min_qty DESC LIMIT 1`, *priceList, item.ID, uomID, l.Qty, date).Scan(&list)
			if err != nil && err != pgx.ErrNoRows {
				return nil, err
			}
			found = err == nil
		}
		if !found && uomID != item.BaseUomID {
			var p *dec.Decimal
			if err := tx.QueryRow(ctx, `SELECT sale_price FROM inventory.item_uoms WHERE item_id = $1 AND uom_id = $2`, item.ID, uomID).Scan(&p); err != nil && err != pgx.ErrNoRows {
				return nil, err
			}
			if p != nil && p.IsPositive() {
				list, found = *p, true
			}
		}
		if !found {
			list = dec.Cost(item.SalePrice.Mul(factor))
		}
		var minPrice *dec.Decimal
		if err := tx.QueryRow(ctx, `SELECT min_price FROM inventory.items WHERE id = $1`, item.ID).Scan(&minPrice); err != nil {
			return nil, err
		}
		charged := *l.UnitPrice
		lp := linePrice{lineNo: i + 1, itemID: item.ID, charged: charged, list: list, minPrice: minPrice,
			changed:  !dec.Cost(list).Equal(dec.Cost(charged)),
			belowMin: minPrice != nil && minPrice.IsPositive() && factor.IsPositive() && dec.Div(charged, factor).LessThan(*minPrice)}
		if !lp.changed && !lp.belowMin {
			continue
		}
		lp.value = dec.Money(charged.Mul(l.Qty))
		if l.Amount.IsPositive() {
			lp.value = dec.Money(l.Amount)
		}
		out = append(out, lp)
	}
	return out, nil
}

// blockedItems returns the lines whose item is no longer active.
func blockedItems(ctx context.Context, tx pgx.Tx, lines []sales.SaleLine) ([]Conflict, error) {
	itemIDs := make([]uuid.UUID, 0, len(lines))
	for _, l := range lines {
		itemIDs = append(itemIDs, l.ItemID)
	}
	rows, err := tx.Query(ctx, `SELECT id, status FROM inventory.items WHERE id = ANY($1) AND status <> 'active'`, itemIDs)
	if err != nil {
		return nil, err
	}
	status := map[uuid.UUID]string{}
	for rows.Next() {
		var id uuid.UUID
		var st string
		if err := rows.Scan(&id, &st); err != nil {
			rows.Close()
			return nil, err
		}
		status[id] = st
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []Conflict
	for i, l := range lines {
		if st, ok := status[l.ItemID]; ok {
			out = append(out, newConflict(ConflictItemBlocked, i+1, l.ItemID, map[string]any{"status": st}))
		}
	}
	return out, nil
}

// firstOpenDate returns date, or when it falls in a closed fiscal period the first day after the
// closed periods (moved reports that).
func firstOpenDate(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, date time.Time) (time.Time, bool, error) {
	moved := false
	for i := 0; i < 240; i++ {
		var end time.Time
		err := tx.QueryRow(ctx, `
			SELECT end_date FROM core.fiscal_periods
			WHERE company_id = $1 AND $2::date BETWEEN start_date AND end_date AND status = 'closed'
			ORDER BY end_date DESC LIMIT 1`, companyID, date).Scan(&end)
		if err == pgx.ErrNoRows {
			return date, moved, nil
		}
		if err != nil {
			return date, moved, err
		}
		date, moved = end.AddDate(0, 0, 1), true
	}
	return date, moved, apperr.Conflict("period_closed", "no open period after %s", date.Format("2006-01-02"))
}

// negativeStock returns the items this receipt took below zero in the warehouse.
func negativeStock(ctx context.Context, tx pgx.Tx, companyID, warehouseID, invoiceID uuid.UUID, lines []sales.SaleLine) ([]Conflict, error) {
	rows, err := tx.Query(ctx, `
		SELECT b.item_id, sum(b.qty) FROM inventory.stock_balances b
		WHERE b.company_id = $1 AND b.warehouse_id = $2 AND b.state = 'available'
		  AND b.item_id IN (SELECT m.item_id FROM inventory.stock_moves m WHERE m.source_id = $3 AND m.move_type = 'sale')
		GROUP BY b.item_id HAVING min(b.qty) < 0 ORDER BY b.item_id`, companyID, warehouseID, invoiceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Conflict
	for rows.Next() {
		var itemID uuid.UUID
		var bal dec.Decimal
		if err := rows.Scan(&itemID, &bal); err != nil {
			return nil, err
		}
		lineNo := 0
		for i, l := range lines {
			if l.ItemID == itemID {
				lineNo = i + 1
				break
			}
		}
		out = append(out, newConflict(ConflictNegativeStock, lineNo, itemID, map[string]any{"balance": bal.String()}))
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------------------------
// The review queue

// insertConflicts stores the conflicts of one receipt. An identical conflict that is still open
// (the same held receipt sent again) is not queued twice.
func insertConflicts(ctx context.Context, tx pgx.Tx, id tenancy.Identity, syncItemID uuid.UUID, terminalID, shiftID, clientUUID uuid.UUID, invoiceID *uuid.UUID, cs []Conflict) error {
	for _, c := range cs {
		details, err := json.Marshal(c.Details)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO pos.sync_conflicts (id, tenant_id, company_id, sync_item_id, terminal_id, shift_id, client_uuid, invoice_id, code, line_no, item_id, details)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
			ON CONFLICT DO NOTHING`,
			c.ID, id.TenantID, id.CompanyID, syncItemID, nullUUID(terminalID), nullUUID(shiftID), clientUUID, invoiceID, c.Code, c.LineNo, c.ItemID, details)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			continue
		}
		payload := map[string]any{"conflict_id": c.ID, "code": c.Code, "client_uuid": clientUUID, "invoice_id": invoiceID,
			"shift_id": shiftID, "line_no": c.LineNo, "details": c.Details}
		if err := events.Emit(ctx, tx, EventSyncConflict, SrcSyncConflict, c.ID, payload); err != nil {
			return err
		}
	}
	return nil
}

const conflictCols = `c.id, c.code, c.line_no, c.item_id, c.details, c.sync_item_id, c.terminal_id, c.shift_id, c.client_uuid, c.invoice_id,
	coalesce(i.doc_no, ''), c.status, coalesce(c.resolution, ''), coalesce(c.resolution_note, ''), c.resolved_at, c.resolved_by, c.created_at`

// The receipt number comes from sales.invoice_keys, so no invoice partition is read (ADR-0010).
const conflictFrom = ` FROM pos.sync_conflicts c LEFT JOIN sales.invoice_keys i ON i.id = c.invoice_id `

func scanConflict(row pgx.Row) (Conflict, error) {
	var c Conflict
	var details []byte
	err := row.Scan(&c.ID, &c.Code, &c.LineNo, &c.ItemID, &details, &c.SyncItemID, &c.TerminalID, &c.ShiftID, &c.ClientUUID, &c.InvoiceID,
		&c.DocNo, &c.Status, &c.Resolution, &c.ResolutionNote, &c.ResolvedAt, &c.ResolvedBy, &c.CreatedAt)
	if err != nil {
		return c, err
	}
	c.Held = c.InvoiceID == nil
	c.Details = map[string]any{}
	if len(details) > 0 {
		err = json.Unmarshal(details, &c.Details)
	}
	return c, err
}

func queryConflicts(ctx context.Context, tx pgx.Tx, where string, args ...any) ([]Conflict, error) {
	rows, err := tx.Query(ctx, `SELECT `+conflictCols+conflictFrom+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Conflict{}
	for rows.Next() {
		c, err := scanConflict(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// receiptConflicts returns the conflicts recorded for one register receipt id.
func receiptConflicts(ctx context.Context, tx pgx.Tx, companyID, clientUUID uuid.UUID) ([]Conflict, error) {
	return queryConflicts(ctx, tx, `WHERE c.company_id = $1 AND c.client_uuid = $2 ORDER BY c.created_at, c.code, c.line_no, c.id`, companyID, clientUUID)
}

// ConflictFilter selects review-queue entries. Status is "open" (default), "resolved" or "all".
type ConflictFilter struct {
	Status     string
	Code       string
	ShiftID    uuid.UUID
	TerminalID uuid.UUID
	After      *ConflictCursor
	Limit      int
}

// ConflictCursor is the keyset position of the last entry of a page.
type ConflictCursor struct {
	CreatedAt time.Time `json:"t"`
	ID        uuid.UUID `json:"id"`
}

// ListConflicts returns the review queue, oldest first, one page at a time (keyset by created_at, id).
func (s *Service) ListConflicts(ctx context.Context, f ConflictFilter) ([]Conflict, *ConflictCursor, error) {
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	switch f.Status {
	case "":
		f.Status = "open"
	case "open", "resolved", "all":
	default:
		return nil, nil, apperr.Validation("invalid_query", "status must be open, resolved or all")
	}
	var out []Conflict
	var next *ConflictCursor
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		var afterT *time.Time
		var afterID *uuid.UUID
		if f.After != nil {
			afterT, afterID = &f.After.CreatedAt, &f.After.ID
		}
		out, err = queryConflicts(ctx, tx, `
			WHERE c.company_id = $1 AND ($2 = 'all' OR c.status = $2) AND ($3 = '' OR c.code = $3)
			  AND ($4::uuid IS NULL OR c.shift_id = $4) AND ($5::uuid IS NULL OR c.terminal_id = $5)
			  AND ($6::timestamptz IS NULL OR (c.created_at, c.id) > ($6, $7))
			ORDER BY c.created_at, c.id LIMIT $8`,
			id.CompanyID, f.Status, f.Code, nullUUID(f.ShiftID), nullUUID(f.TerminalID), afterT, afterID, f.Limit+1)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	if len(out) > f.Limit {
		out = out[:f.Limit]
		last := out[len(out)-1]
		next = &ConflictCursor{CreatedAt: *last.CreatedAt, ID: last.ID}
	}
	return out, next, nil
}

// ResolveInput closes a review-queue entry.
//
//	accept:  the receipt stands as posted (corrections, if any, are separate documents: a return).
//	post:    a held receipt is posted now (after the stock was received or counted); every open
//	         conflict of that receipt is closed and new ones are queued if it still breaks rules.
//	dismiss: a held receipt is not posted (for example it was rung up twice); a note is required.
type ResolveInput struct {
	ConflictID uuid.UUID `json:"-"`
	Action     string    `json:"action"`
	Note       string    `json:"note"`
}

// ResolveResult is the closed entry, and the receipt when a held one was posted.
type ResolveResult struct {
	Conflict Conflict    `json:"conflict"`
	Receipt  *SaleResult `json:"receipt,omitempty"`
}

// ResolveConflict works one review-queue entry, with an audit row and an event.
func (s *Service) ResolveConflict(ctx context.Context, in ResolveInput) (ResolveResult, error) {
	var out ResolveResult
	in.Note = strings.TrimSpace(in.Note)
	switch in.Action {
	case "accept", "post":
	case "dismiss":
		if in.Note == "" {
			return out, apperr.Validation("note_required", "say why the held receipt is not posted")
		}
	default:
		return out, apperr.Validation("bad_action", "action must be accept, post or dismiss")
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		var lockedID uuid.UUID
		err = tx.QueryRow(ctx, `SELECT id FROM pos.sync_conflicts WHERE id = $1 AND company_id = $2 FOR UPDATE`, in.ConflictID, id.CompanyID).Scan(&lockedID)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("sync conflict")
		}
		if err != nil {
			return err
		}
		before, err := scanConflict(tx.QueryRow(ctx, `SELECT `+conflictCols+conflictFrom+`WHERE c.id = $1`, in.ConflictID))
		if err != nil {
			return err
		}
		if before.Status != "open" {
			return apperr.Conflict("conflict_resolved", "this entry was already resolved (%s)", before.Resolution)
		}
		resolution := map[string]string{"accept": "accepted", "post": "posted", "dismiss": "dismissed"}[in.Action]
		switch {
		case in.Action == "accept" && before.Held:
			return apperr.Conflict("receipt_held", "the receipt has not posted yet: post it or dismiss it")
		case in.Action != "accept" && !before.Held:
			return apperr.Conflict("receipt_posted", "the receipt is already posted: accept it, and correct it with a return if needed")
		}
		closed := []uuid.UUID{before.ID}
		var invoiceID *uuid.UUID
		if before.Held {
			// Every open entry of the held receipt is closed together.
			if err := tx.QueryRow(ctx, `
				SELECT array_agg(id) FROM pos.sync_conflicts
				WHERE company_id = $1 AND client_uuid = $2 AND status = 'open' AND invoice_id IS NULL`, id.CompanyID, deref(before.ClientUUID)).Scan(&closed); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				UPDATE pos.sync_conflicts SET status = 'resolved', resolution = $3, resolution_note = $4, resolved_at = now(), resolved_by = $5
				WHERE company_id = $1 AND id = ANY($2)`, id.CompanyID, closed, resolution, nullStr(in.Note), nullUUID(id.UserID)); err != nil {
				return err
			}
			if in.Action == "post" {
				res, err := s.postHeld(ctx, tx, id, before)
				if err != nil {
					return err
				}
				invoiceID = &res.ID
				out.Receipt = &res
				if _, err := tx.Exec(ctx, `UPDATE pos.sync_conflicts SET invoice_id = $3 WHERE company_id = $1 AND id = ANY($2)`, id.CompanyID, closed, res.ID); err != nil {
					return err
				}
			} else if _, err := tx.Exec(ctx, `UPDATE pos.sync_items SET status = 'dismissed' WHERE company_id = $1 AND client_uuid = $2 AND status = 'held'`,
				id.CompanyID, deref(before.ClientUUID)); err != nil {
				return err
			}
		} else if _, err := tx.Exec(ctx, `
			UPDATE pos.sync_conflicts SET status = 'resolved', resolution = $2, resolution_note = $3, resolved_at = now(), resolved_by = $4 WHERE id = $1`,
			before.ID, resolution, nullStr(in.Note), nullUUID(id.UserID)); err != nil {
			return err
		}
		if out.Conflict, err = scanConflict(tx.QueryRow(ctx, `SELECT `+conflictCols+conflictFrom+`WHERE c.id = $1`, before.ID)); err != nil {
			return err
		}
		after := map[string]any{"status": "resolved", "resolution": resolution, "note": in.Note, "closed_entries": closed, "invoice_id": invoiceID}
		if err := audit.Write(ctx, tx, SrcSyncConflict, before.ID, audit.ActionUpdate, before, after); err != nil {
			return err
		}
		return events.Emit(ctx, tx, EventConflictClosed, SrcSyncConflict, before.ID, map[string]any{
			"conflict_id": before.ID, "code": before.Code, "client_uuid": deref(before.ClientUUID), "resolution": resolution, "invoice_id": invoiceID,
		})
	})
	return out, err
}

// postHeld posts a held receipt from the payload the register sent, under the same offline rules.
func (s *Service) postHeld(ctx context.Context, tx pgx.Tx, id tenancy.Identity, c Conflict) (SaleResult, error) {
	var payload []byte
	if err := tx.QueryRow(ctx, `SELECT payload FROM pos.sync_items WHERE id = $1`, deref(c.SyncItemID)).Scan(&payload); err != nil {
		return SaleResult{}, err
	}
	var sale SaleInput
	if err := json.Unmarshal(payload, &sale); err != nil {
		return SaleResult{}, apperr.Validation("bad_payload", "the held receipt could not be read: %s", err.Error())
	}
	if sale.ShiftID == uuid.Nil && c.ShiftID != nil {
		sale.ShiftID = *c.ShiftID
	}
	res, err := s.sellTx(ctx, tx, sale, sellOpts{offline: true})
	var held *heldError
	if errors.As(err, &held) {
		return res, held.cause
	}
	if err != nil {
		return res, err
	}
	if _, err := tx.Exec(ctx, `UPDATE pos.sync_items SET status = 'resolved', invoice_id = $3 WHERE company_id = $1 AND client_uuid = $2 AND status = 'held'`,
		id.CompanyID, sale.ClientUUID, res.ID); err != nil {
		return res, err
	}
	if err := insertConflicts(ctx, tx, id, deref(c.SyncItemID), res.TerminalID, res.ShiftID, sale.ClientUUID, &res.ID, res.Conflicts); err != nil {
		return res, err
	}
	if res.Conflicts, err = receiptConflicts(ctx, tx, id.CompanyID, sale.ClientUUID); err != nil {
		return res, err
	}
	return res, nil
}

// reviseZ reissues the Z report of a closed shift after late receipts were added to it (docs/10
// §8.3 "shift already closed"). The count and the variance of the close stay as they were.
func (s *Service) reviseZ(ctx context.Context, shiftID uuid.UUID) error {
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		sh, err := lockShift(ctx, tx, id.CompanyID, shiftID, "FOR UPDATE")
		if err != nil || sh.Status != "closed" {
			return err
		}
		var raw []byte
		if err := tx.QueryRow(ctx, `SELECT z_report FROM pos.shifts WHERE id = $1`, sh.ID).Scan(&raw); err != nil {
			return err
		}
		var old Report
		if raw != nil {
			if err := json.Unmarshal(raw, &old); err != nil {
				return err
			}
		}
		rep, err := report(ctx, tx, sh, "z")
		if err != nil {
			return err
		}
		rep.CountedCash, rep.Variance = sh.CountedCash, sh.Variance
		rep.Revised, rep.Revision = true, old.Revision+1
		if err := tx.QueryRow(ctx, `
			SELECT count(*) FROM sales.invoices WHERE company_id = $1 AND shift_id = $2 AND status = 'posted' AND posted_at > $3`,
			id.CompanyID, sh.ID, sh.ClosedAt).Scan(&rep.LateReceipts); err != nil {
			return err
		}
		z, err := json.Marshal(rep)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE pos.shifts SET z_report = $2, version = version + 1 WHERE id = $1`, sh.ID, z); err != nil {
			return err
		}
		return audit.Write(ctx, tx, SrcShift, sh.ID, audit.ActionUpdate, map[string]any{"z_revision": old.Revision},
			map[string]any{"z_revision": rep.Revision, "late_receipts": rep.LateReceipts, "net_sales": rep.NetSales.String()})
	})
}
