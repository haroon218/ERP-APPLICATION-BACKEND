package acct

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

var validSides = map[string]bool{SideAR: true, SideAP: true, SideLoan: true}

// partySides resolves the sides asked for (comma list, or "all"). With none it picks the party's
// usual view: ar and loan for a customer, ap for a vendor only.
func partySides(ctx context.Context, tx pgx.Tx, companyID, partyID uuid.UUID, want string, ledger bool) ([]string, error) {
	var customer, vendor bool
	err := tx.QueryRow(ctx, `SELECT is_customer, is_vendor FROM core.parties WHERE id = $1 AND company_id = $2`, partyID, companyID).Scan(&customer, &vendor)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apperr.NotFound("The party")
	}
	if err != nil {
		return nil, err
	}
	switch want = strings.TrimSpace(want); want {
	case "":
		switch {
		case customer && ledger:
			return []string{SideAR, SideLoan}, nil
		case customer:
			return []string{SideAR}, nil
		case vendor:
			return []string{SideAP}, nil
		}
		return []string{SideAR, SideAP, SideLoan}, nil
	case "all":
		return []string{SideAR, SideAP, SideLoan}, nil
	}
	var out []string
	for _, s := range strings.Split(want, ",") {
		s = strings.TrimSpace(s)
		if !validSides[s] {
			return nil, apperr.Validation("invalid_query", "side must be ar, ap, loan or all")
		}
		out = append(out, s)
	}
	return out, nil
}

// ledgerOpeningSQL sums a party's ledger up to a (doc_date, seq) position.
const ledgerOpeningSQL = `
SELECT coalesce(sum(debit - credit), 0) FROM acct.party_ledger
WHERE company_id = $1 AND party_id = $2 AND side = ANY($3) AND (doc_date, seq) <= ($4, $5)`

// ledgerPageSQL is one page of a party's ledger after a (doc_date, seq) position.
const ledgerPageSQL = `
SELECT id, doc_date, due_date, side, source_type, source_id, doc_no, coalesce(description, ''), debit, credit, seq
FROM acct.party_ledger
WHERE company_id = $1 AND party_id = $2 AND side = ANY($3)
  AND doc_date BETWEEN $4 AND $5 AND (doc_date, seq) > ($6, $7)
ORDER BY doc_date, seq
LIMIT $8`

// openItemsPageSQL is one page of a party's open items, oldest due first.
const openItemsPageSQL = `
SELECT id, side, source_type, source_id, doc_no, doc_date, due_date, amount, open_amount
FROM acct.open_items
WHERE company_id = $1 AND party_id = $2 AND side = ANY($3) AND open_amount <> 0
  AND (due_date, id) > ($4, $5)
ORDER BY due_date, id
LIMIT $6`

// LedgerRow is one row of a party's ledger (khata) with the running balance.
type LedgerRow struct {
	ID          uuid.UUID   `json:"id"`
	Date        Date        `json:"date"`
	DueDate     *Date       `json:"due_date,omitempty"`
	Side        string      `json:"side"`
	DocType     string      `json:"doc_type"`
	SourceID    uuid.UUID   `json:"source_id"`
	DocNo       string      `json:"doc_no"`
	Description string      `json:"description"`
	Debit       dec.Decimal `json:"debit"`
	Credit      dec.Decimal `json:"credit"`
	Balance     dec.Decimal `json:"balance"`
}

// LedgerCursor is the keyset position in a party ledger.
type LedgerCursor struct {
	Date string `json:"d"`
	Seq  int64  `json:"s"`
}

// LedgerFilter selects a party ledger page.
type LedgerFilter struct {
	CompanyID uuid.UUID
	PartyID   uuid.UUID
	Side      string // ar, ap, loan, a comma list or all; empty picks by party type
	From, To  time.Time
	After     *LedgerCursor
	Limit     int
}

// LedgerPage is one page of a party ledger. Balance is debit − credit (what the party owes us) unless
// the ledger is the ap side only, where it is credit − debit (what we owe the vendor).
type LedgerPage struct {
	Items          []LedgerRow `json:"items"`
	NextCursor     string      `json:"next_cursor,omitempty"`
	Sides          []string    `json:"sides"`
	BalanceMeaning string      `json:"balance_meaning"` // party_owes_us or we_owe_party
	OpeningBalance dec.Decimal `json:"opening_balance"` // balance before the first row of this page
	// next is the cursor of the last row when the page is full (filled by PartyLedger).
	next *LedgerCursor
}

// Next returns the keyset position after this page, or nil on the last page.
func (p LedgerPage) Next() *LedgerCursor { return p.next }

// PartyLedger returns a party's ledger in date order with the running balance, one page at a time.
func (s *Service) PartyLedger(ctx context.Context, f LedgerFilter) (LedgerPage, error) {
	var out LedgerPage
	if f.Limit <= 0 {
		f.Limit = 100
	}
	from, to := f.From, f.To
	if from.IsZero() {
		from = time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	if to.IsZero() {
		to = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		sides, err := partySides(ctx, tx, f.CompanyID, f.PartyID, f.Side, true)
		if err != nil {
			return err
		}
		out.Sides = sides
		sign := dec.I(1)
		out.BalanceMeaning = "party_owes_us"
		if len(sides) == 1 && sides[0] == SideAP {
			sign, out.BalanceMeaning = dec.I(-1), "we_owe_party"
		}
		// Start just before the range, or after the cursor row.
		afterDate, afterSeq := from.AddDate(0, 0, -1), int64(1<<62)
		if f.After != nil {
			d, err := ParseDate(f.After.Date)
			if err != nil {
				return apperr.Validation("invalid_cursor", "The cursor is not valid. Start again from the first page.")
			}
			afterDate, afterSeq = d.Time, f.After.Seq
		}
		var opening dec.Decimal
		if err := tx.QueryRow(ctx, ledgerOpeningSQL, f.CompanyID, f.PartyID, sides, afterDate, afterSeq).Scan(&opening); err != nil {
			return err
		}
		out.OpeningBalance = opening.Mul(sign)
		rows, err := tx.Query(ctx, ledgerPageSQL, f.CompanyID, f.PartyID, sides, from, to, afterDate, afterSeq, f.Limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		bal := opening
		var last LedgerCursor
		for rows.Next() {
			var r LedgerRow
			var d time.Time
			var due *time.Time
			if err := rows.Scan(&r.ID, &d, &due, &r.Side, &r.DocType, &r.SourceID, &r.DocNo, &r.Description, &r.Debit, &r.Credit, &last.Seq); err != nil {
				return err
			}
			r.Date = DateOf(d)
			if due != nil {
				dd := DateOf(*due)
				r.DueDate = &dd
			}
			bal = bal.Add(r.Debit).Sub(r.Credit)
			r.Balance = bal.Mul(sign)
			last.Date = d.Format(dateLayout)
			out.Items = append(out.Items, r)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(out.Items) == f.Limit {
			c := last
			out.next = &c
		}
		return nil
	})
	if out.Items == nil {
		out.Items = []LedgerRow{}
	}
	return out, err
}

// OpenItemView is an open item as the Receive Payment and Pay Vendor screens show it.
type OpenItemView struct {
	ID          uuid.UUID   `json:"id"`
	Side        string      `json:"side"`
	SourceType  string      `json:"source_type"`
	SourceID    uuid.UUID   `json:"source_id"`
	DocNo       string      `json:"doc_no"`
	DocDate     Date        `json:"doc_date"`
	DueDate     Date        `json:"due_date"`
	Amount      dec.Decimal `json:"amount"`
	OpenAmount  dec.Decimal `json:"open_amount"`
	DaysOverdue int         `json:"days_overdue"`
}

// OpenItemCursor is the keyset position in the open-item list (oldest due first).
type OpenItemCursor struct {
	Due string    `json:"due"`
	ID  uuid.UUID `json:"id"`
}

// OpenItemFilter selects a party's open items.
type OpenItemFilter struct {
	CompanyID uuid.UUID
	PartyID   uuid.UUID
	Side      string
	AsOf      time.Time // for days overdue; zero means today
	After     *OpenItemCursor
	Limit     int
}

// PartyOpenItems lists the unsettled documents and credits of a party, oldest due first.
func (s *Service) PartyOpenItems(ctx context.Context, f OpenItemFilter) ([]OpenItemView, error) {
	if f.Limit <= 0 {
		f.Limit = 200
	}
	asOf := f.AsOf
	if asOf.IsZero() {
		asOf = DateOf(time.Now()).Time
	}
	afterDue, afterID := time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC), uuid.Nil
	if f.After != nil {
		d, err := ParseDate(f.After.Due)
		if err != nil {
			return nil, apperr.Validation("invalid_cursor", "The cursor is not valid. Start again from the first page.")
		}
		afterDue, afterID = d.Time, f.After.ID
	}
	var out []OpenItemView
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		sides, err := partySides(ctx, tx, f.CompanyID, f.PartyID, f.Side, false)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, openItemsPageSQL, f.CompanyID, f.PartyID, sides, afterDue, afterID, f.Limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var o OpenItemView
			var d, due time.Time
			if err := rows.Scan(&o.ID, &o.Side, &o.SourceType, &o.SourceID, &o.DocNo, &d, &due, &o.Amount, &o.OpenAmount); err != nil {
				return err
			}
			o.DocDate, o.DueDate = DateOf(d), DateOf(due)
			if days := int(asOf.Sub(due).Hours() / 24); days > 0 && o.OpenAmount.IsPositive() {
				o.DaysOverdue = days
			}
			out = append(out, o)
		}
		return rows.Err()
	})
	if out == nil {
		out = []OpenItemView{}
	}
	return out, err
}
