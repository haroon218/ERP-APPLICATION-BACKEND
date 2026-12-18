package projects

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// Entry kinds.
const (
	KindMaterial         = "material"          // stock issued to the site: Dr Project Materials / Cr Inventory
	KindSubcontract      = "subcontract"       // a subcontractor's bill: Dr Project Subcontractors / Cr Payable + Cr Retention Payable
	KindLabor            = "labor"             // a timesheet: Dr Project Labour / Cr Labour Charged to Projects
	KindExpense          = "expense"           // another cost paid in cash or from the bank: Dr Project Other Costs / Cr Cash or Bank
	KindBill             = "bill"              // a progress bill by BOQ quantity: Dr Receivable + Dr Retention Receivable / Cr Project Revenue
	KindRetentionRelease = "retention_release" // retention now due to a subcontractor: Dr Retention Payable / Cr Payable
	KindRetentionBill    = "retention_bill"    // retention now due from the customer: Dr Receivable / Cr Retention Receivable
	// KindTimeBill bills the customer everything billable on the project that is not billed yet
	// (timesheet hours at their bill rate, costs billed on): Dr Receivable / Cr Project Revenue.
	KindTimeBill = "time_bill"
)

// prefixes of the document numbers, and the journal source type, per kind.
var prefixes = map[string]string{
	KindMaterial: "PMI", KindSubcontract: "PSB", KindLabor: "PTS", KindExpense: "PEX",
	KindBill: "PPB", KindRetentionRelease: "PRR", KindRetentionBill: "PRB", KindTimeBill: "PTB",
}

// EntryLineInput is one line: an item and quantity (material), a BOQ line and the quantity done
// (bill), or a worker with hours and an hourly rate (labor).
type EntryLineInput struct {
	ItemID    uuid.UUID   `json:"item_id"`
	LotID     uuid.UUID   `json:"lot_id"`
	BoqLineID uuid.UUID   `json:"boq_line_id"`
	Worker    string      `json:"worker"`
	Qty       dec.Decimal `json:"qty"`
	Rate      dec.Decimal `json:"rate"`
	// BillRate (labor) is what the customer pays for an hour; zero = not billable.
	BillRate dec.Decimal `json:"bill_rate"`
}

// EntryInput records something that happened on a project.
type EntryInput struct {
	CompanyID   uuid.UUID    `json:"-"`
	ProjectID   uuid.UUID    `json:"-"`
	Kind        string       `json:"kind"`
	Date        time.Time    `json:"date"`
	PartyID     uuid.UUID    `json:"party_id"`     // subcontractor (subcontract, retention_release)
	WarehouseID uuid.UUID    `json:"warehouse_id"` // material: default the project's warehouse
	Description string       `json:"description"`
	Amount      dec.Decimal  `json:"amount"`    // subcontract, expense, retention_release, retention_bill
	Retention   *dec.Decimal `json:"retention"` // subcontract, bill: default the project's percentage
	PaidFrom    string       `json:"paid_from"` // expense: cash (default) or bank
	// Billable (expense) bills the cost on to the customer, at BillAmount when given.
	Billable   bool             `json:"billable"`
	BillAmount dec.Decimal      `json:"bill_amount"`
	Lines      []EntryLineInput `json:"lines"`
}

// EntryLine is a stored line.
type EntryLine struct {
	ItemID    *uuid.UUID  `json:"item_id,omitempty"`
	BoqLineID *uuid.UUID  `json:"boq_line_id,omitempty"`
	Text      string      `json:"text"` // item, BOQ description or worker
	Qty       dec.Decimal `json:"qty"`
	Rate      dec.Decimal `json:"rate"`
	BillRate  dec.Decimal `json:"bill_rate"`
	Amount    dec.Decimal `json:"amount"`
}

// Entry is a posted project entry.
type Entry struct {
	ID          uuid.UUID   `json:"id"`
	ProjectID   uuid.UUID   `json:"project_id"`
	ProjectCode string      `json:"project_code"`
	Kind        string      `json:"kind"`
	DocNo       string      `json:"doc_no"`
	Date        time.Time   `json:"date"`
	PartyID     *uuid.UUID  `json:"party_id"`
	PartyName   string      `json:"party_name"`
	Description string      `json:"description"`
	Amount      dec.Decimal `json:"amount"`
	Retention   dec.Decimal `json:"retention"`
	Hours       dec.Decimal `json:"hours"`
	// BillableAmount is what the customer will be billed for this entry; Billed says a bill took it.
	BillableAmount dec.Decimal `json:"billable_amount"`
	Billed         bool        `json:"billed"`
	JournalID      *uuid.UUID  `json:"journal_id"`
	Lines          []EntryLine `json:"lines,omitempty"`
}

type storedLine struct {
	item, lot, boq uuid.UUID
	worker         string
	qty, rate, amt dec.Decimal
	billRate       dec.Decimal
}

// AddEntry posts an entry on an open project: stock, journal, party ledger and the entry itself
// commit together.
func (s *Service) AddEntry(ctx context.Context, in EntryInput) (Entry, error) {
	var out Entry
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		eid, err := addEntryTx(ctx, tx, in)
		if err != nil {
			return err
		}
		out, err = getEntryTx(ctx, tx, in.CompanyID, eid)
		return err
	})
	return out, err
}

func addEntryTx(ctx context.Context, tx pgx.Tx, in EntryInput) (uuid.UUID, error) {
	id, _ := tenancy.From(ctx)
	prefix, ok := prefixes[in.Kind]
	if !ok {
		return uuid.Nil, apperr.Validation("bad_kind", "unknown kind of project entry %q", in.Kind)
	}
	if in.Date.IsZero() {
		in.Date = time.Now().UTC()
	}
	var (
		status           string
		customer, siteWh *uuid.UUID
		pct              dec.Decimal
	)
	// The project row is locked: retention balances and BOQ quantities are checked against it.
	err := tx.QueryRow(ctx, `SELECT status, customer_id, warehouse_id, retention_pct FROM projects.projects WHERE id = $1 AND company_id = $2 FOR UPDATE`,
		in.ProjectID, in.CompanyID).Scan(&status, &customer, &siteWh, &pct)
	if err == pgx.ErrNoRows {
		return uuid.Nil, apperr.NotFound("project")
	}
	if err != nil {
		return uuid.Nil, err
	}
	if status != "open" {
		return uuid.Nil, apperr.Conflict("project_closed", "the project is closed; reopen it to add to it")
	}

	eid := ids.New()
	src := "projects." + in.Kind
	docNo, err := numbering.Next(ctx, tx, in.CompanyID, src, prefix)
	if err != nil {
		return uuid.Nil, err
	}
	var (
		lines             []storedLine
		jl                []acct.Line
		amount, retention = dec.Money(in.Amount), dec.Zero
		hours, billable   = dec.Zero, dec.Zero
		party             = in.PartyID
		side              string      // party ledger side, when the entry changes what a party owes or is owed
		owed              dec.Decimal // by how much
	)
	needAmount := func() error {
		if !amount.IsPositive() {
			return apperr.Validation("amount_required", "give the amount")
		}
		return nil
	}
	needParty := func(what string) error {
		if party == uuid.Nil {
			return apperr.Validation("party_required", "choose the %s", what)
		}
		_, err := partyName(ctx, tx, in.CompanyID, party, what)
		return err
	}
	// held is the retention still held on this project for the party (subcontractor) or by the customer.
	held := func(releaseKind string, billKinds ...string) (dec.Decimal, error) {
		var h dec.Decimal
		err := tx.QueryRow(ctx, `
			SELECT coalesce(sum(retention) FILTER (WHERE kind = ANY($2)), 0) - coalesce(sum(amount) FILTER (WHERE kind = $3), 0)
			FROM projects.entries WHERE project_id = $1 AND ($4::uuid IS NULL OR party_id = $4)`,
			in.ProjectID, billKinds, releaseKind, nullUUID(party)).Scan(&h)
		return h, err
	}
	withheld := func() error {
		retention = dec.Money(amount.Mul(pct).Div(hundred))
		if in.Retention != nil {
			retention = dec.Money(*in.Retention)
		}
		if retention.IsNegative() || retention.GreaterThan(amount) {
			return apperr.Validation("bad_retention", "retention is between zero and the amount")
		}
		return nil
	}

	switch in.Kind {
	case KindMaterial:
		wh := in.WarehouseID
		if wh == uuid.Nil && siteWh != nil {
			wh = *siteWh
		}
		if wh == uuid.Nil {
			return uuid.Nil, apperr.Validation("warehouse_required", "choose the warehouse the material leaves")
		}
		if len(in.Lines) == 0 {
			return uuid.Nil, apperr.Validation("no_lines", "add the material issued")
		}
		var moves []inventory.Move
		for _, l := range in.Lines {
			if !l.Qty.IsPositive() {
				return uuid.Nil, apperr.Validation("bad_qty", "every material needs a quantity")
			}
			it, err := inventory.GetItem(ctx, tx, l.ItemID)
			if err != nil {
				return uuid.Nil, err
			}
			// ponytail: base unit only and no second quantity; dual-unit items when a site needs them.
			allocs := []inventory.LotAlloc{{LotID: l.LotID, Qty: l.Qty}}
			if it.Tracking == "lot" && l.LotID == uuid.Nil {
				if allocs, err = inventory.AllocateLotsWith(ctx, tx, in.CompanyID, it, wh, inventory.StateAvailable, l.Qty, inventory.LotPick{AsOf: in.Date}); err != nil {
					return uuid.Nil, err
				}
			}
			for _, a := range allocs {
				lineID := ids.New()
				moves = append(moves, inventory.Move{Date: in.Date, ItemID: it.ID, LotID: a.LotID, WarehouseID: wh, State: inventory.StateAvailable,
					Qty: a.Qty.Neg(), MoveType: "consume", SourceType: src, SourceID: eid, SourceLineID: lineID})
				lines = append(lines, storedLine{item: it.ID, lot: a.LotID, qty: a.Qty})
				jl = append(jl, acct.Line{CategoryID: it.CategoryID, ItemID: it.ID})
			}
		}
		posted, err := inventory.Post(ctx, tx, in.CompanyID, moves)
		if err != nil {
			return uuid.Nil, err
		}
		amount = dec.Zero
		tagged := jl
		jl = nil
		for i, p := range posted {
			lines[i].rate, lines[i].amt = p.UnitCost, p.Cost()
			amount = amount.Add(p.Cost())
			jl = append(jl, acct.Dr(acct.RoleProjectMaterial, p.Cost()).WithItem(tagged[i].ItemID, tagged[i].CategoryID),
				acct.Cr(acct.RoleInventory, p.Cost()).WithItem(tagged[i].ItemID, tagged[i].CategoryID))
		}

	case KindSubcontract:
		if err := needParty("subcontractor"); err != nil {
			return uuid.Nil, err
		}
		if err := needAmount(); err != nil {
			return uuid.Nil, err
		}
		if err := withheld(); err != nil {
			return uuid.Nil, err
		}
		side, owed = acct.SideAP, amount.Sub(retention)
		jl = []acct.Line{acct.Dr(acct.RoleProjectSubcontract, amount), acct.Cr(acct.RoleAP, owed).WithParty(party),
			acct.Cr(acct.RoleRetentionPayable, retention).WithParty(party)}

	case KindRetentionRelease:
		if err := needParty("subcontractor"); err != nil {
			return uuid.Nil, err
		}
		if err := needAmount(); err != nil {
			return uuid.Nil, err
		}
		h, err := held(KindRetentionRelease, KindSubcontract)
		if err != nil {
			return uuid.Nil, err
		}
		if amount.GreaterThan(h) {
			return uuid.Nil, apperr.Conflict("over_retention", "only %s is held back from this subcontractor on the project", h.StringFixed(2))
		}
		side, owed = acct.SideAP, amount
		jl = []acct.Line{acct.Dr(acct.RoleRetentionPayable, amount).WithParty(party), acct.Cr(acct.RoleAP, amount).WithParty(party)}

	case KindLabor:
		if len(in.Lines) == 0 {
			return uuid.Nil, apperr.Validation("no_lines", "add the hours worked")
		}
		amount = dec.Zero
		for _, l := range in.Lines {
			if l.Worker == "" || !l.Qty.IsPositive() || l.Rate.IsNegative() || l.BillRate.IsNegative() {
				return uuid.Nil, apperr.Validation("bad_timesheet_line", "every line needs who worked, the hours and the rate per hour")
			}
			a := dec.Money(l.Qty.Mul(l.Rate))
			lines = append(lines, storedLine{worker: l.Worker, qty: l.Qty, rate: l.Rate, amt: a, billRate: dec.Money(l.BillRate)})
			amount, hours = amount.Add(a), hours.Add(l.Qty)
			billable = billable.Add(dec.Money(l.Qty.Mul(l.BillRate)))
		}
		party = uuid.Nil
		jl = []acct.Line{acct.Dr(acct.RoleProjectLabor, amount), acct.Cr(acct.RoleLaborApplied, amount)}

	case KindExpense:
		if err := needAmount(); err != nil {
			return uuid.Nil, err
		}
		if in.Description == "" {
			return uuid.Nil, apperr.Validation("description_required", "say what the money was spent on")
		}
		// ponytail: the default cash or bank account; a choice of account when a company pays site
		// costs from more than one.
		role := acct.RoleCash
		switch in.PaidFrom {
		case "", "cash":
		case "bank":
			role = acct.RoleBank
		default:
			return uuid.Nil, apperr.Validation("bad_paid_from", "a cost is paid from cash or bank")
		}
		if party != uuid.Nil {
			if _, err := partyName(ctx, tx, in.CompanyID, party, "vendor"); err != nil {
				return uuid.Nil, err
			}
		}
		if in.Billable {
			if billable = dec.Money(in.BillAmount); !billable.IsPositive() {
				billable = amount
			}
		}
		jl = []acct.Line{acct.Dr(acct.RoleProjectOther, amount), acct.Cr(role, amount)}

	case KindTimeBill:
		if customer == nil {
			return uuid.Nil, apperr.Validation("customer_required", "the project has no customer to bill")
		}
		party = *customer
		// The project row is locked, so nothing billable can be added or billed twice meanwhile.
		if err := tx.QueryRow(ctx, `
			SELECT coalesce(sum(billable_amount), 0) FROM projects.entries
			WHERE project_id = $1 AND billable_amount > 0 AND billed_by IS NULL AND doc_date <= $2`, in.ProjectID, in.Date).Scan(&amount); err != nil {
			return uuid.Nil, err
		}
		if !amount.IsPositive() {
			return uuid.Nil, apperr.Conflict("nothing_to_bill", "there is no time or cost to bill on this project up to that date")
		}
		if err := withheld(); err != nil {
			return uuid.Nil, err
		}
		side, owed = acct.SideAR, amount.Sub(retention)
		jl = []acct.Line{acct.Dr(acct.RoleAR, owed).WithParty(party), acct.Dr(acct.RoleRetentionReceivable, retention).WithParty(party),
			acct.Cr(acct.RoleProjectRevenue, amount)}

	case KindBill:
		if customer == nil {
			return uuid.Nil, apperr.Validation("customer_required", "the project has no customer to bill")
		}
		party = *customer
		if len(in.Lines) == 0 {
			return uuid.Nil, apperr.Validation("no_lines", "add the work done")
		}
		amount = dec.Zero
		for _, l := range in.Lines {
			if !l.Qty.IsPositive() {
				return uuid.Nil, apperr.Validation("bad_qty", "every line needs the quantity done")
			}
			var (
				desc string
				rate dec.Decimal
			)
			err := tx.QueryRow(ctx, `
				UPDATE projects.boq_lines SET billed_qty = billed_qty + $3 WHERE id = $1 AND project_id = $2 AND billed_qty + $3 <= qty
				RETURNING description, rate`, l.BoqLineID, in.ProjectID, dec.Qty(l.Qty)).Scan(&desc, &rate)
			if err == pgx.ErrNoRows {
				return uuid.Nil, apperr.Conflict("over_boq", "a line is billed beyond its quantity in the bill of quantities (or is not on this project)")
			}
			if err != nil {
				return uuid.Nil, err
			}
			a := dec.Money(l.Qty.Mul(rate))
			lines = append(lines, storedLine{boq: l.BoqLineID, qty: l.Qty, rate: rate, amt: a})
			amount = amount.Add(a)
		}
		if err := withheld(); err != nil {
			return uuid.Nil, err
		}
		side, owed = acct.SideAR, amount.Sub(retention)
		// ponytail: no sales tax on a progress bill; route it through the tax module when a
		// contractor has to charge it.
		jl = []acct.Line{acct.Dr(acct.RoleAR, owed).WithParty(party), acct.Dr(acct.RoleRetentionReceivable, retention).WithParty(party),
			acct.Cr(acct.RoleProjectRevenue, amount)}

	case KindRetentionBill:
		if customer == nil {
			return uuid.Nil, apperr.Validation("customer_required", "the project has no customer to bill")
		}
		if err := needAmount(); err != nil {
			return uuid.Nil, err
		}
		party = uuid.Nil
		h, err := held(KindRetentionBill, KindBill, KindTimeBill)
		if err != nil {
			return uuid.Nil, err
		}
		if amount.GreaterThan(h) {
			return uuid.Nil, apperr.Conflict("over_retention", "the customer holds only %s on the project", h.StringFixed(2))
		}
		party = *customer
		side, owed = acct.SideAR, amount
		jl = []acct.Line{acct.Dr(acct.RoleAR, amount).WithParty(party), acct.Cr(acct.RoleRetentionReceivable, amount).WithParty(party)}
	}

	memo := docNo
	if in.Description != "" {
		memo += " " + in.Description
	}
	journalID, err := acct.Post(ctx, tx, acct.Journal{CompanyID: in.CompanyID, Date: in.Date, SourceType: src, SourceID: eid, Memo: memo, Lines: jl})
	if err != nil {
		return uuid.Nil, err
	}
	if side != "" && owed.IsPositive() {
		openID, err := acct.AddOpenItem(ctx, tx, acct.OpenItem{CompanyID: in.CompanyID, PartyID: party, Side: side, SourceType: src, SourceID: eid,
			DocNo: docNo, Date: in.Date, DueDate: in.Date, Amount: owed})
		if err != nil {
			return uuid.Nil, err
		}
		pe := acct.PartyEntry{CompanyID: in.CompanyID, PartyID: party, Side: side, Date: in.Date, DueDate: &in.Date, SourceType: src, SourceID: eid,
			DocNo: docNo, Description: "Project " + in.Kind, JournalID: journalID}
		if side == acct.SideAR {
			pe.Debit = owed
		} else {
			pe.Credit = owed
		}
		if err := acct.AddPartyEntry(ctx, tx, pe); err != nil {
			return uuid.Nil, err
		}
		// Money the customer paid ahead (a retainer, a mobilisation advance) pays the bill first.
		if side == acct.SideAR {
			if _, err := acct.ApplyAdvances(ctx, tx, in.CompanyID, party, side, openID, owed, in.Date, src, eid); err != nil {
				return uuid.Nil, err
			}
		}
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO projects.entries (id, tenant_id, company_id, project_id, kind, doc_no, doc_date, party_id, description, amount, retention, hours, journal_id, created_by, billable_amount)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)`,
		eid, id.TenantID, in.CompanyID, in.ProjectID, in.Kind, docNo, in.Date, nullUUID(party), nullStr(in.Description), amount, retention, hours,
		nullUUID(journalID), nullUUID(id.UserID), billable); err != nil {
		return uuid.Nil, err
	}
	if in.Kind == KindTimeBill {
		if _, err := tx.Exec(ctx, `
			UPDATE projects.entries SET billed_by = $2
			WHERE project_id = $1 AND billable_amount > 0 AND billed_by IS NULL AND doc_date <= $3 AND id <> $2`, in.ProjectID, eid, in.Date); err != nil {
			return uuid.Nil, err
		}
	}
	for i, l := range lines {
		if _, err := tx.Exec(ctx, `
			INSERT INTO projects.entry_lines (id, tenant_id, entry_id, line_no, item_id, lot_id, boq_line_id, worker, qty, rate, amount, bill_rate)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
			ids.New(), id.TenantID, eid, i+1, nullUUID(l.item), nullUUID(l.lot), nullUUID(l.boq), nullStr(l.worker), dec.Qty(l.qty), dec.Cost(l.rate), l.amt, l.billRate); err != nil {
			return uuid.Nil, err
		}
	}
	return eid, audit.Write(ctx, tx, "projects.entry", eid, audit.ActionPost, nil,
		map[string]any{"doc_no": docNo, "kind": in.Kind, "project_id": in.ProjectID, "amount": amount, "retention": retention})
}

const entrySQL = `
	SELECT e.id, e.project_id, p.code, e.kind, e.doc_no, e.doc_date, e.party_id, coalesce(c.name, ''), coalesce(e.description, ''),
	       e.amount, e.retention, e.hours, e.journal_id, e.billable_amount, e.billed_by IS NOT NULL
	FROM projects.entries e
	JOIN projects.projects p ON p.id = e.project_id
	LEFT JOIN core.parties c ON c.id = e.party_id`

func scanEntry(r pgx.Row) (Entry, error) {
	var e Entry
	err := r.Scan(&e.ID, &e.ProjectID, &e.ProjectCode, &e.Kind, &e.DocNo, &e.Date, &e.PartyID, &e.PartyName, &e.Description,
		&e.Amount, &e.Retention, &e.Hours, &e.JournalID, &e.BillableAmount, &e.Billed)
	return e, err
}

func getEntryTx(ctx context.Context, tx pgx.Tx, companyID, entryID uuid.UUID) (Entry, error) {
	e, err := scanEntry(tx.QueryRow(ctx, entrySQL+` WHERE e.id = $1 AND e.company_id = $2`, entryID, companyID))
	if err == pgx.ErrNoRows {
		return e, apperr.NotFound("project entry")
	}
	if err != nil {
		return e, err
	}
	rows, err := tx.Query(ctx, `
		SELECT l.item_id, l.boq_line_id, coalesce(i.name, b.description, l.worker, ''), l.qty, l.rate, l.amount, l.bill_rate
		FROM projects.entry_lines l
		LEFT JOIN inventory.items i ON i.id = l.item_id
		LEFT JOIN projects.boq_lines b ON b.id = l.boq_line_id
		WHERE l.entry_id = $1 ORDER BY l.line_no`, entryID)
	if err != nil {
		return e, err
	}
	e.Lines, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (EntryLine, error) {
		var l EntryLine
		err := r.Scan(&l.ItemID, &l.BoqLineID, &l.Text, &l.Qty, &l.Rate, &l.Amount, &l.BillRate)
		return l, err
	})
	return e, err
}

// GetEntry returns an entry with its lines.
func (s *Service) GetEntry(ctx context.Context, companyID, entryID uuid.UUID) (Entry, error) {
	var out Entry
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = getEntryTx(ctx, tx, companyID, entryID)
		return err
	})
	return out, err
}

// EntryFilter lists entries, newest first. Cursor is the id of the last entry of the previous page.
type EntryFilter struct {
	CompanyID uuid.UUID
	ProjectID uuid.UUID
	Kind      string
	Cursor    uuid.UUID
	Limit     int
}

// ListEntries returns a page of entries (keyset on the id, which is a UUIDv7: newest first) and the
// cursor of the next page, uuid.Nil on the last one.
func (s *Service) ListEntries(ctx context.Context, f EntryFilter) ([]Entry, uuid.UUID, error) {
	out, next := []Entry{}, uuid.Nil
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, entrySQL+`
			WHERE e.company_id = $1 AND ($2::uuid IS NULL OR e.project_id = $2) AND ($3 = '' OR e.kind = $3) AND ($4::uuid IS NULL OR e.id < $4)
			ORDER BY e.id DESC LIMIT $5`, f.CompanyID, nullUUID(f.ProjectID), f.Kind, nullUUID(f.Cursor), f.Limit+1)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Entry, error) { return scanEntry(r) })
		if err != nil {
			return err
		}
		if len(out) > f.Limit {
			out = out[:f.Limit]
			next = out[f.Limit-1].ID
		}
		return nil
	})
	return out, next, err
}
