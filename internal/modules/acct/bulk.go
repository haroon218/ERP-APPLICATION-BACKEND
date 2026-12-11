package acct

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Bulk writers for the party sub-ledger. Each writes any number of rows in one statement
// (INSERT … SELECT FROM unnest), for callers such as payroll that settle thousands of parties in
// one document. They behave like calling AddPartyEntry, AddOpenItem or ReduceOpenItem once per row,
// in order.

// AddPartyEntries appends ledger rows in the order given (their seq follows that order). Rows with
// neither a debit nor a credit are skipped, as AddPartyEntry does.
func AddPartyEntries(ctx context.Context, tx pgx.Tx, entries []PartyEntry) error {
	id, ok := tenancy.From(ctx)
	if !ok {
		return tenancy.ErrNoIdentity
	}
	var (
		rowIDs, companies, parties, sources, journals []uuid.UUID
		sides, srcTypes, docNos, debits, credits      []string
		dates                                         []time.Time
		dues                                          []*time.Time
		descs                                         []*string
	)
	for _, e := range entries {
		if e.Debit.IsZero() && e.Credit.IsZero() {
			continue
		}
		rowIDs = append(rowIDs, ids.New())
		companies, parties, sources, journals = append(companies, e.CompanyID), append(parties, e.PartyID), append(sources, e.SourceID), append(journals, e.JournalID)
		sides, srcTypes, docNos = append(sides, e.Side), append(srcTypes, e.SourceType), append(docNos, e.DocNo)
		debits, credits = append(debits, dec.Money(e.Debit).String()), append(credits, dec.Money(e.Credit).String())
		dates, dues, descs = append(dates, e.Date), append(dues, e.DueDate), append(descs, nullStr(e.Description))
	}
	if len(rowIDs) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO acct.party_ledger (id, tenant_id, company_id, party_id, side, doc_date, due_date, source_type, source_id, doc_no, description, debit, credit, journal_id)
		SELECT r.id, $1, r.company_id, r.party_id, r.side, r.doc_date, r.due_date, r.source_type, r.source_id, r.doc_no, r.description, r.debit, r.credit, r.journal_id
		FROM unnest($2::uuid[], $3::uuid[], $4::uuid[], $5::text[], $6::date[], $7::date[], $8::text[], $9::uuid[], $10::text[], $11::text[], $12::numeric[], $13::numeric[], $14::uuid[])
		     WITH ORDINALITY AS r(id, company_id, party_id, side, doc_date, due_date, source_type, source_id, doc_no, description, debit, credit, journal_id, n)
		ORDER BY r.n`,
		id.TenantID, rowIDs, companies, parties, sides, dates, dues, srcTypes, sources, docNos, descs, debits, credits, journals); err != nil {
		return fmt.Errorf("acct: party ledger: %w", err)
	}
	return nil
}

// AddOpenItems creates open items and returns their ids in the order given.
func AddOpenItems(ctx context.Context, tx pgx.Tx, items []OpenItem) ([]uuid.UUID, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return nil, tenancy.ErrNoIdentity
	}
	if len(items) == 0 {
		return nil, nil
	}
	n := len(items)
	var (
		rowIDs, companies, parties, sources = make([]uuid.UUID, n), make([]uuid.UUID, n), make([]uuid.UUID, n), make([]uuid.UUID, n)
		sides, srcTypes, docNos, amounts    = make([]string, n), make([]string, n), make([]string, n), make([]string, n)
		dates, dues                         = make([]time.Time, n), make([]time.Time, n)
		insts                               = make([]*int32, n)
	)
	for i, o := range items {
		rowIDs[i], companies[i], parties[i], sources[i] = ids.New(), o.CompanyID, o.PartyID, o.SourceID
		sides[i], srcTypes[i], docNos[i], amounts[i] = o.Side, o.SourceType, o.DocNo, dec.Money(o.Amount).String()
		dates[i], dues[i] = o.Date, o.DueDate
		if o.InstallmentNo > 0 {
			v := int32(o.InstallmentNo)
			insts[i] = &v
		}
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO acct.open_items (id, tenant_id, company_id, party_id, side, source_type, source_id, doc_no, doc_date, due_date, amount, open_amount, installment_no)
		SELECT r.id, $1, r.company_id, r.party_id, r.side, r.source_type, r.source_id, r.doc_no, r.doc_date, r.due_date, r.amount, r.amount, r.installment_no
		FROM unnest($2::uuid[], $3::uuid[], $4::uuid[], $5::text[], $6::text[], $7::uuid[], $8::text[], $9::date[], $10::date[], $11::numeric[], $12::int[])
		     WITH ORDINALITY AS r(id, company_id, party_id, side, source_type, source_id, doc_no, doc_date, due_date, amount, installment_no, n)
		ORDER BY r.n`,
		id.TenantID, rowIDs, companies, parties, sides, srcTypes, sources, docNos, dates, dues, amounts, insts); err != nil {
		return nil, fmt.Errorf("acct: open item: %w", err)
	}
	return rowIDs, nil
}

// ReduceOpenItems lowers the open amounts of many items in one statement. Amounts for the same item
// are added together first; as with ReduceOpenItem, no item may be reduced past zero. If any one
// would be (or does not exist), no item is changed and over_allocation is returned.
func ReduceOpenItems(ctx context.Context, tx pgx.Tx, allocs []Allocation) error {
	sum := map[uuid.UUID]dec.Decimal{}
	var order []uuid.UUID
	for _, a := range allocs {
		if _, seen := sum[a.OpenItemID]; !seen {
			order = append(order, a.OpenItemID)
			sum[a.OpenItemID] = dec.Zero
		}
		sum[a.OpenItemID] = sum[a.OpenItemID].Add(dec.Money(a.Amount))
	}
	if len(order) == 0 {
		return nil
	}
	amounts := make([]string, len(order))
	for i, oid := range order {
		amounts[i] = sum[oid].String()
	}
	// The guard is the same as ReduceOpenItem's. The bad CTE makes the statement all or nothing: if
	// any item is missing or would go past zero, no row is updated. The guard is repeated in the
	// UPDATE so a row changed by a concurrent transaction is re-checked on its latest version.
	// An UPDATE … FROM touches each target row at most once, which is why duplicate ids were summed.
	tag, err := tx.Exec(ctx, `
		WITH u AS (SELECT * FROM unnest($1::uuid[], $2::numeric[]) AS u(id, amount)),
		     bad AS (SELECT 1 FROM u LEFT JOIN acct.open_items o ON o.id = u.id
		             WHERE o.id IS NULL
		                OR NOT ((o.open_amount >= u.amount AND u.amount >= 0) OR (o.open_amount <= u.amount AND u.amount <= 0)))
		UPDATE acct.open_items o SET open_amount = o.open_amount - u.amount, updated_at = now()
		FROM u
		WHERE o.id = u.id AND NOT EXISTS (SELECT 1 FROM bad)
		  AND ((o.open_amount >= u.amount AND u.amount >= 0) OR (o.open_amount <= u.amount AND u.amount <= 0))`,
		order, amounts)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != int64(len(order)) {
		return apperr.Conflict("over_allocation", "the amount is more than what is still open on the bill")
	}
	return nil
}

// addAllocations records how a payment was split over open items, in one statement.
func addAllocations(ctx context.Context, tx pgx.Tx, tenantID, paymentID uuid.UUID, allocs []Allocation) error {
	if len(allocs) == 0 {
		return nil
	}
	rowIDs, items, amounts := make([]uuid.UUID, len(allocs)), make([]uuid.UUID, len(allocs)), make([]string, len(allocs))
	for i, a := range allocs {
		rowIDs[i], items[i], amounts[i] = ids.New(), a.OpenItemID, dec.Money(a.Amount).String()
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO acct.payment_allocations (id, tenant_id, payment_id, open_item_id, amount)
		SELECT a.id, $1, $2, a.open_item_id, a.amount
		FROM unnest($3::uuid[], $4::uuid[], $5::numeric[]) WITH ORDINALITY AS a(id, open_item_id, amount, n)
		ORDER BY a.n`,
		tenantID, paymentID, rowIDs, items, amounts)
	return err
}
