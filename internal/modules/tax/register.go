package tax

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Account roles the tax postings use. Output tax goes to acct.RoleTaxPayable (2300).
const (
	RoleOutputTax     = acct.RoleTaxPayable // Sales Tax Payable
	RoleInputTax      = "input_tax"         // 1450 Input Tax Receivable
	RoleWHTPayable    = "wht_payable"       // 2310 Withholding Tax Payable (deducted from vendors)
	RoleWHTReceivable = "wht_receivable"    // 1460 Withholding Tax Receivable (deducted by customers)
)

// Entry is one row of the tax register: the tax of one document line for one code, or the
// withholding of one line. Returns and cancellations are negative entries.
type Entry struct {
	ID           uuid.UUID   `json:"id"`
	Date         time.Time   `json:"doc_date"`
	Direction    string      `json:"direction"` // output (sales), input (purchases)
	Kind         string      `json:"kind"`      // tax, withholding
	SourceType   string      `json:"source_type"`
	SourceID     uuid.UUID   `json:"source_id"`
	SourceLineID uuid.UUID   `json:"source_line_id"`
	DocNo        string      `json:"doc_no"`
	PartyID      uuid.UUID   `json:"party_id"`
	CodeID       uuid.UUID   `json:"tax_code_id"`
	Code         string      `json:"code"`
	Treatment    string      `json:"treatment"`
	Rate         dec.Decimal `json:"rate"`
	Recoverable  bool        `json:"recoverable"`
	Base         dec.Decimal `json:"base"`
	Amount       dec.Decimal `json:"amount"`
	JournalID    uuid.UUID   `json:"journal_id"`
	// AccountID overrides the role the entry posts to (uuid.Nil: the role). Not stored.
	AccountID uuid.UUID `json:"-"`
}

// Entries turns a calculated document into register entries: one per line and component, and one
// per line for withholding. lineIDs are the document line ids in the order of the lines (they may
// be shorter or uuid.Nil). direction is DirectionOutput or DirectionInput.
func (r Result) Entries(direction string, lineIDs []uuid.UUID) []Entry {
	var out []Entry
	for i, lr := range r.Lines {
		lineID := uuid.Nil
		if i < len(lineIDs) {
			lineID = lineIDs[i]
		}
		for _, t := range lr.Taxes {
			acc := t.PurchaseAccountID
			if direction == DirectionOutput {
				acc = t.SalesAccountID
			}
			out = append(out, Entry{
				Direction: direction, Kind: KindTax, SourceLineID: lineID, CodeID: t.CodeID, Code: t.Code, Treatment: t.Treatment,
				Rate: t.Rate, Recoverable: t.Recoverable, Base: dec.Money(t.Base), Amount: t.Amount, AccountID: acc,
			})
		}
		if r.WithholdingCode != nil && !lr.Withholding.IsZero() {
			w := r.WithholdingCode
			base := lr.Gross
			if w.Base == BaseNet {
				base = lr.Net
			}
			out = append(out, Entry{
				Direction: direction, Kind: KindWithholding, SourceLineID: lineID, CodeID: w.CodeID, Code: w.Code, Treatment: TreatmentStandard,
				Rate: w.Rate, Recoverable: true, Base: base, Amount: lr.Withholding, AccountID: w.AccountID,
			})
		}
	}
	return out
}

// Reversal returns entries that take back part of other entries: for each, the negative share of
// part units after done units were already taken back, out of whole (see Share). With done = 0 and
// part = whole it reverses them in full. lineIDs maps an original line to the line of the reversing
// document (missing: kept). The source, document number and party are cleared: the reversing
// document (the Doc given to Record) owns the entries.
func Reversal(entries []Entry, done, part, whole dec.Decimal, lineIDs map[uuid.UUID]uuid.UUID) []Entry {
	out := make([]Entry, 0, len(entries))
	for _, e := range entries {
		x := e
		x.ID, x.JournalID = uuid.Nil, uuid.Nil
		x.SourceType, x.SourceID, x.DocNo, x.PartyID = "", uuid.Nil, "", uuid.Nil
		x.Base = Share(e.Base, done, part, whole).Neg()
		x.Amount = Share(e.Amount, done, part, whole).Neg()
		if to, ok := lineIDs[e.SourceLineID]; ok {
			x.SourceLineID = to
		}
		out = append(out, x)
	}
	return out
}

// Sum adds up the amounts of entries: all tax, the recoverable and the non-recoverable part of it,
// and withholding.
func Sum(entries []Entry) (taxAmt, recoverable, nonRecoverable, withholding dec.Decimal) {
	for _, e := range entries {
		switch {
		case e.Kind == KindWithholding:
			withholding = withholding.Add(e.Amount)
		case e.Recoverable:
			taxAmt, recoverable = taxAmt.Add(e.Amount), recoverable.Add(e.Amount)
		default:
			taxAmt, nonRecoverable = taxAmt.Add(e.Amount), nonRecoverable.Add(e.Amount)
		}
	}
	return
}

// Doc is the document a set of register entries belongs to.
type Doc struct {
	CompanyID  uuid.UUID
	Date       time.Time
	SourceType string
	SourceID   uuid.UUID
	DocNo      string
	PartyID    uuid.UUID
	JournalID  uuid.UUID
}

// Record writes register entries for a posted document, in the caller's transaction (after the
// journal, whose id it stores). Entries are append-only.
func Record(ctx context.Context, tx pgx.Tx, d Doc, entries []Entry) error {
	if len(entries) == 0 {
		return nil
	}
	id, ok := tenancy.From(ctx)
	if !ok {
		return tenancy.ErrNoIdentity
	}
	n := len(entries)
	var (
		eids      = make([]uuid.UUID, n)
		dirs      = make([]string, n)
		kinds     = make([]string, n)
		lines     = make([]*uuid.UUID, n)
		codes     = make([]uuid.UUID, n)
		treat     = make([]string, n)
		rates     = make([]string, n)
		recov     = make([]bool, n)
		bases     = make([]string, n)
		amounts   = make([]string, n)
		srcTypes  = make([]string, n)
		srcIDs    = make([]uuid.UUID, n)
		docNos    = make([]*string, n)
		partyIDs  = make([]*uuid.UUID, n)
		journalID = nullUUID(d.JournalID)
	)
	for i, e := range entries {
		if e.Direction != DirectionInput && e.Direction != DirectionOutput {
			return apperr.Validation("bad_direction", "tax entry direction is input or output")
		}
		eids[i], dirs[i], kinds[i], lines[i], codes[i] = ids.New(), e.Direction, e.Kind, nullUUID(e.SourceLineID), e.CodeID
		treat[i], rates[i], recov[i] = e.Treatment, e.Rate.String(), e.Recoverable
		bases[i], amounts[i] = dec.Money(e.Base).String(), dec.Money(e.Amount).String()
		srcTypes[i], srcIDs[i], docNos[i], partyIDs[i] = d.SourceType, d.SourceID, nullStr(d.DocNo), nullUUID(d.PartyID)
		if e.SourceType != "" { // an entry may name its own source (a charge on a bill)
			srcTypes[i], srcIDs[i] = e.SourceType, e.SourceID
		}
		if e.DocNo != "" {
			docNos[i] = nullStr(e.DocNo)
		}
		if e.PartyID != uuid.Nil {
			partyIDs[i] = nullUUID(e.PartyID)
		}
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO acct.tax_entries (id, tenant_id, company_id, doc_date, direction, kind, source_type, source_id, source_line_id, doc_no, party_id,
			tax_code_id, treatment, rate, recoverable, base, amount, journal_id)
		SELECT e.id, $1, $2, $3, e.direction, e.kind, e.source_type, e.source_id, e.line_id, e.doc_no, e.party_id,
			e.code_id, e.treatment, e.rate, e.recoverable, e.base, e.amount, $4
		FROM unnest($5::uuid[], $6::text[], $7::text[], $8::uuid[], $9::uuid[], $10::text[], $11::numeric[], $12::boolean[], $13::numeric[], $14::numeric[],
			$15::text[], $16::uuid[], $17::text[], $18::uuid[])
			AS e(id, direction, kind, line_id, code_id, treatment, rate, recoverable, base, amount, source_type, source_id, doc_no, party_id)`,
		id.TenantID, d.CompanyID, dateOnly(d.Date), journalID, eids, dirs, kinds, lines, codes, treat, rates, recov, bases, amounts,
		srcTypes, srcIDs, docNos, partyIDs)
	return err
}

const entryCols = `e.id, e.doc_date, e.direction, e.kind, e.source_type, e.source_id, coalesce(e.source_line_id, '00000000-0000-0000-0000-000000000000'::uuid),
	coalesce(e.doc_no, ''), coalesce(e.party_id, '00000000-0000-0000-0000-000000000000'::uuid), e.tax_code_id, c.code, e.treatment, e.rate,
	e.recoverable, e.base, e.amount, coalesce(e.journal_id, '00000000-0000-0000-0000-000000000000'::uuid),
	coalesce(CASE WHEN e.direction = 'output' THEN c.sales_account_id ELSE c.purchase_account_id END, '00000000-0000-0000-0000-000000000000'::uuid)`

func scanEntry(r pgx.Rows) (Entry, error) {
	var e Entry
	err := r.Scan(&e.ID, &e.Date, &e.Direction, &e.Kind, &e.SourceType, &e.SourceID, &e.SourceLineID, &e.DocNo, &e.PartyID, &e.CodeID, &e.Code,
		&e.Treatment, &e.Rate, &e.Recoverable, &e.Base, &e.Amount, &e.JournalID, &e.AccountID)
	return e, err
}

// JournalEntries returns the register entries posted with a journal (in the order written), with
// the account each posts to. A document that is returned or cancelled reverses these.
func JournalEntries(ctx context.Context, tx pgx.Tx, journalID uuid.UUID) ([]Entry, error) {
	if journalID == uuid.Nil {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `SELECT `+entryCols+` FROM acct.tax_entries e JOIN acct.tax_codes c ON c.id = e.tax_code_id
		WHERE e.journal_id = $1 ORDER BY e.created_at, e.id`, journalID)
	if err != nil {
		return nil, err
	}
	return collect(rows, scanEntry)
}

// PostingLines returns the journal lines that book register entries, one per code and account
// (negative entries come out on the other side):
//
//	input tax, recoverable      Dr input_tax (or the code's purchase account)
//	input tax, not recoverable  nothing: the caller adds it to the cost of what was bought
//	output tax                  Cr tax_payable (or the code's sales account)
//	withholding on purchases    Cr wht_payable (we owe it to the tax authority)
//	withholding on sales        Dr wht_receivable (the customer paid it for us)
//
// The caller books the party side (AP/AR at the gross amount, less withholding) and the net amounts.
func PostingLines(entries []Entry) []acct.Line {
	type key struct {
		dir, kind string
		code      uuid.UUID
		account   uuid.UUID
	}
	var order []key
	sums := map[key]dec.Decimal{}
	names := map[key]string{}
	for _, e := range entries {
		if e.Kind == KindTax && e.Direction == DirectionInput && !e.Recoverable {
			continue
		}
		k := key{e.Direction, e.Kind, e.CodeID, e.AccountID}
		if _, ok := sums[k]; !ok {
			order = append(order, k)
			names[k] = e.Code
		}
		sums[k] = sums[k].Add(e.Amount)
	}
	out := make([]acct.Line, 0, len(order))
	for _, k := range order {
		amt := sums[k]
		if amt.IsZero() {
			continue
		}
		var l acct.Line
		switch {
		case k.kind == KindTax && k.dir == DirectionInput:
			l = acct.Dr(RoleInputTax, amt)
		case k.kind == KindTax:
			l = acct.Cr(RoleOutputTax, amt)
		case k.dir == DirectionInput:
			l = acct.Cr(RoleWHTPayable, amt)
		default:
			l = acct.Dr(RoleWHTReceivable, amt)
		}
		if k.account != uuid.Nil {
			l.Role, l.AccountID = "", k.account
		}
		out = append(out, l.WithMemo(names[k]))
	}
	return out
}
