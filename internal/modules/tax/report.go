package tax

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/dec"
)

// RegisterFilter selects a page of the tax register, newest first.
type RegisterFilter struct {
	Direction  string    // input, output; empty for both
	Kind       string    // tax, withholding; empty for both
	CodeID     uuid.UUID // one code
	PartyID    uuid.UUID // one party
	SourceType string    // one kind of document
	SourceID   uuid.UUID // one document
	From, To   *time.Time
	After      *Cursor
	Limit      int
}

// Register returns a page of the tax register (the purchase or sales tax register), ordered by
// (doc_date, id), newest first.
func (s *Service) Register(ctx context.Context, f RegisterFilter) (List[Entry], error) {
	var out List[Entry]
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, uuid.Nil)
		if err != nil {
			return err
		}
		var afterDate *time.Time
		var afterID *uuid.UUID
		if f.After != nil && f.After.Date != nil {
			afterDate, afterID = f.After.Date, &f.After.ID
		}
		limit := limitOf(f.Limit)
		rows, err := tx.Query(ctx, `SELECT `+entryCols+` FROM acct.tax_entries e JOIN acct.tax_codes c ON c.id = e.tax_code_id
			WHERE e.company_id = $1 AND ($2 = '' OR e.direction = $2) AND ($3 = '' OR e.kind = $3)
			  AND ($4::uuid IS NULL OR e.tax_code_id = $4) AND ($5::uuid IS NULL OR e.party_id = $5)
			  AND ($6 = '' OR e.source_type = $6) AND ($7::uuid IS NULL OR e.source_id = $7)
			  AND ($8::date IS NULL OR e.doc_date >= $8) AND ($9::date IS NULL OR e.doc_date <= $9)
			  AND ($10::date IS NULL OR (e.doc_date, e.id) < ($10::date, $11::uuid))
			ORDER BY e.doc_date DESC, e.id DESC LIMIT $12`,
			companyID, f.Direction, f.Kind, nullUUID(f.CodeID), nullUUID(f.PartyID), f.SourceType, nullUUID(f.SourceID), f.From, f.To,
			afterDate, afterID, limit+1)
		if err != nil {
			return err
		}
		items, err := collect(rows, scanEntry)
		out = page(items, limit, func(e Entry) Cursor { d := e.Date; return Cursor{Date: &d, ID: e.ID} })
		return err
	})
	return out, err
}

// SummaryRow is the total of one code in one direction over a period (the tax return summary).
type SummaryRow struct {
	Direction string      `json:"direction"`
	Kind      string      `json:"kind"`
	CodeID    uuid.UUID   `json:"tax_code_id"`
	Code      string      `json:"code"`
	Name      string      `json:"name"`
	Treatment string      `json:"treatment"`
	Base      dec.Decimal `json:"base"`
	Amount    dec.Decimal `json:"amount"`
	// Recoverable is the part of an input tax that can be claimed back.
	Recoverable dec.Decimal `json:"recoverable"`
}

// Summary is the tax return summary of a period: output tax, input tax and withholding per code,
// and what is payable (output tax − recoverable input tax).
type Summary struct {
	From    time.Time    `json:"from"`
	To      time.Time    `json:"to"`
	Rows    []SummaryRow `json:"rows"`
	Output  dec.Decimal  `json:"output_tax"`
	Input   dec.Decimal  `json:"input_tax_recoverable"`
	Payable dec.Decimal  `json:"net_payable"`
	// Withheld is withholding deducted from vendors (owed to the tax authority).
	Withheld dec.Decimal `json:"withholding_payable"`
}

// Summarise returns the tax return summary of the caller's company for a period (both days included).
func (s *Service) Summarise(ctx context.Context, from, to time.Time) (Summary, error) {
	out := Summary{From: dateOnly(from), To: dateOnly(to), Rows: []SummaryRow{}}
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, uuid.Nil)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT e.direction, e.kind, e.tax_code_id, c.code, c.name, e.treatment, sum(e.base), sum(e.amount),
				sum(CASE WHEN e.recoverable THEN e.amount ELSE 0 END)
			FROM acct.tax_entries e JOIN acct.tax_codes c ON c.id = e.tax_code_id
			WHERE e.company_id = $1 AND e.doc_date BETWEEN $2 AND $3
			GROUP BY e.direction, e.kind, e.tax_code_id, c.code, c.name, e.treatment
			ORDER BY e.direction DESC, e.kind, c.code, e.treatment`, companyID, out.From, out.To)
		if err != nil {
			return err
		}
		out.Rows, err = collect(rows, func(r pgx.Rows) (SummaryRow, error) {
			var x SummaryRow
			err := r.Scan(&x.Direction, &x.Kind, &x.CodeID, &x.Code, &x.Name, &x.Treatment, &x.Base, &x.Amount, &x.Recoverable)
			return x, err
		})
		if err != nil {
			return err
		}
		if out.Rows == nil {
			out.Rows = []SummaryRow{}
		}
		for _, x := range out.Rows {
			switch {
			case x.Kind == KindWithholding && x.Direction == DirectionInput:
				out.Withheld = out.Withheld.Add(x.Amount)
			case x.Kind == KindTax && x.Direction == DirectionOutput:
				out.Output = out.Output.Add(x.Amount)
			case x.Kind == KindTax && x.Direction == DirectionInput:
				out.Input = out.Input.Add(x.Recoverable)
			}
		}
		out.Payable = out.Output.Sub(out.Input)
		return nil
	})
	return out, err
}
