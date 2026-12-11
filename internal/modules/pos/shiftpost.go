package pos

import (
	"context"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Posting modes (docs/11 §5, ADR-0020).
//
//	per_sale     every receipt posts its whole journal (the default).
//	shift_close  every receipt posts its stock, cost, tax, stored-value and customer lines at once;
//	             its revenue, discount, rounding and counter-money lines wait in pos.shift_postings and
//	             are posted as one summary journal when the shift closes. A POS clearing account
//	             (role pos_clearing) balances each receipt's journal until then and is back to zero
//	             once the shift is closed.
//
// Stock and cost always post per receipt, so the stock value equals the Inventory account at every
// moment (invariant I3), and tax stays on the receipt's journal so the tax register, returns and
// voids keep working on the receipt.
//
// The mode is a company setting (core.companies.settings: "posting_mode", or "pos": {"posting_mode"})
// with values per_sale, shift_close or per_shift (a synonym of shift_close). A shift keeps the mode
// it was opened with.
const (
	PostingPerSale    = "per_sale"
	PostingShiftClose = "shift_close"
)

// deferredRoles are the account roles of the lines a shift_close receipt leaves for the summary.
// Only lines without a party or an explicit account are deferred.
var deferredRoles = map[string]bool{
	acct.RoleSales: true, acct.RoleSalesDiscount: true, acct.RoleRounding: true,
	acct.RoleCash: true, acct.RoleBank: true, acct.RoleCardClearing: true,
}

// companyPostingMode reads the company's POS posting mode.
func companyPostingMode(ctx context.Context, tx pgx.Tx, companyID uuid.UUID) (string, error) {
	var mode string
	err := tx.QueryRow(ctx, `
		SELECT coalesce(settings -> 'pos' ->> 'posting_mode', settings ->> 'pos.posting_mode', settings ->> 'posting_mode', '')
		FROM core.companies WHERE id = $1`, companyID).Scan(&mode)
	if err != nil {
		return "", err
	}
	switch mode {
	case PostingShiftClose, "per_shift":
		return PostingShiftClose, nil
	}
	return PostingPerSale, nil
}

// deferral splits a receipt's journal for a shift_close shift. fn is given to the sales module as
// SaleInput.Defer; it may run more than once (a named customer's receipt is priced in a savepoint
// first), and each run starts afresh.
type deferral struct {
	lines []acct.Line
}

func (d *deferral) fn(lines []acct.Line) ([]acct.Line, error) {
	d.lines = nil
	keep := make([]acct.Line, 0, len(lines))
	net := dec.Zero // debit − credit of the deferred lines
	for _, l := range lines {
		if deferredRoles[l.Role] && l.PartyID == uuid.Nil && l.AccountID == uuid.Nil && l.AccountCode == "" {
			d.lines = append(d.lines, l)
			net = net.Add(l.Debit).Sub(l.Credit)
			continue
		}
		keep = append(keep, l)
	}
	if len(d.lines) == 0 {
		return lines, nil
	}
	// The kept lines lack what the deferred ones would have brought: the clearing account takes it.
	net = dec.Money(net)
	switch {
	case net.IsPositive():
		keep = append(keep, acct.Dr(acct.RolePOSClearing, net).WithMemo("Awaiting shift summary"))
	case net.IsNegative():
		keep = append(keep, acct.Cr(acct.RolePOSClearing, net.Neg()).WithMemo("Awaiting shift summary"))
	}
	return keep, nil
}

// writeShiftPostings stores the deferred lines of one source document. sign −1 stores them reversed
// (a void).
func writeShiftPostings(ctx context.Context, tx pgx.Tx, sh Shift, sourceType string, sourceID uuid.UUID, lines []acct.Line, sign int) error {
	id, ok := tenancy.From(ctx)
	if !ok {
		return tenancy.ErrNoIdentity
	}
	for _, l := range lines {
		dr, cr := dec.Money(l.Debit), dec.Money(l.Credit)
		if sign < 0 {
			dr, cr = cr, dr
		}
		if dr.IsNegative() || cr.IsNegative() {
			dr, cr = cr.Neg(), dr.Neg()
		}
		if dr.IsZero() && cr.IsZero() {
			continue
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO pos.shift_postings (id, tenant_id, company_id, shift_id, source_type, source_id, role, category_id, debit, credit)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
			ids.New(), id.TenantID, sh.CompanyID, sh.ID, sourceType, sourceID, l.Role, nullUUID(l.CategoryID), dr, cr); err != nil {
			return err
		}
	}
	return nil
}

// reverseShiftPostings appends the deferred lines of a voided receipt, reversed.
func reverseShiftPostings(ctx context.Context, tx pgx.Tx, sh Shift, sourceID uuid.UUID) error {
	rows, err := tx.Query(ctx, `
		SELECT source_type, role, category_id, sum(debit), sum(credit) FROM pos.shift_postings
		WHERE shift_id = $1 AND source_id = $2 GROUP BY source_type, role, category_id ORDER BY role, category_id`, sh.ID, sourceID)
	if err != nil {
		return err
	}
	type row struct {
		src  string
		line acct.Line
	}
	var rs []row
	for rows.Next() {
		var r row
		var cat *uuid.UUID
		if err := rows.Scan(&r.src, &r.line.Role, &cat, &r.line.Debit, &r.line.Credit); err != nil {
			rows.Close()
			return err
		}
		r.line.CategoryID = deref(cat)
		rs = append(rs, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range rs {
		if err := writeShiftPostings(ctx, tx, sh, r.src, sourceID, []acct.Line{r.line}, -1); err != nil {
			return err
		}
	}
	return nil
}

// postShiftSummary posts the summary journal of a shift_close shift: the deferred lines summed by
// role and item category, and the clearing account back to zero. It returns uuid.Nil when nothing
// was deferred.
func postShiftSummary(ctx context.Context, tx pgx.Tx, sh Shift, terminalCode string) (uuid.UUID, error) {
	rows, err := tx.Query(ctx, `
		SELECT role, category_id, sum(debit) - sum(credit) FROM pos.shift_postings
		WHERE shift_id = $1 GROUP BY role, category_id ORDER BY role, category_id`, sh.ID)
	if err != nil {
		return uuid.Nil, err
	}
	var lines []acct.Line
	net := dec.Zero
	for rows.Next() {
		var role string
		var cat *uuid.UUID
		var amt dec.Decimal
		if err := rows.Scan(&role, &cat, &amt); err != nil {
			rows.Close()
			return uuid.Nil, err
		}
		l := acct.Line{Role: role, CategoryID: deref(cat)}
		if amt.IsNegative() {
			l.Credit = amt.Neg()
		} else {
			l.Debit = amt
		}
		net = net.Add(amt)
		lines = append(lines, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return uuid.Nil, err
	}
	switch {
	case net.IsPositive():
		lines = append(lines, acct.Cr(acct.RolePOSClearing, net))
	case net.IsNegative():
		lines = append(lines, acct.Dr(acct.RolePOSClearing, net.Neg()))
	}
	date, _, err := firstOpenDate(ctx, tx, sh.CompanyID, sh.BusinessDate)
	if err != nil {
		return uuid.Nil, err
	}
	return acct.Post(ctx, tx, acct.Journal{
		CompanyID: sh.CompanyID, Date: date, SourceType: SrcShift, SourceID: sh.ID,
		Memo:  "Sales summary of shift " + terminalCode + "-" + strconv.Itoa(sh.ShiftNo) + " (" + sh.BusinessDate.Format(time.DateOnly) + ")",
		Lines: lines,
	})
}
