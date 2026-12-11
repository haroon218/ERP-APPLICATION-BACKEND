package tax

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// PreviewLine is a line to calculate before a document is saved.
type PreviewLine struct {
	ItemID uuid.UUID `json:"item_id"`
	// TaxGroupID set on the line: null resolves it, the nil UUID means no tax.
	TaxGroupID *uuid.UUID  `json:"tax_group_id"`
	Amount     dec.Decimal `json:"amount"` // after discounts; including tax when prices include tax
}

// PreviewInput is a document to calculate: what a sales or purchase screen shows while it is typed.
type PreviewInput struct {
	Side              string        `json:"side"` // sales, purchase
	Date              time.Time     `json:"-"`
	PartyID           uuid.UUID     `json:"party_id"`
	PricesIncludeTax  *bool         `json:"prices_include_tax"`  // null: the company setting
	WithholdingCodeID *uuid.UUID    `json:"withholding_code_id"` // null: the party's; nil UUID: none
	Lines             []PreviewLine `json:"lines"`
}

// Preview is a calculated document with how each line's tax was found.
type Preview struct {
	Result
	Inclusive bool       `json:"prices_include_tax"`
	Resolved  []Resolved `json:"resolved"`
}

// PreviewTx resolves and calculates a document without saving anything.
func PreviewTx(ctx context.Context, tx pgx.Tx, in PreviewInput) (Preview, error) {
	_, companyID, err := scope(ctx, uuid.Nil)
	if err != nil {
		return Preview{}, err
	}
	if len(in.Lines) == 0 {
		return Preview{}, apperr.Validation("lines_required", "add at least one line")
	}
	date := in.Date
	if date.IsZero() {
		date = time.Now().UTC()
	}
	r, err := NewResolver(ctx, tx, companyID, in.Side, date)
	if err != nil {
		return Preview{}, err
	}
	out := Preview{Inclusive: r.Inclusive(in.PricesIncludeTax), Resolved: make([]Resolved, len(in.Lines))}
	inputs := make([]LineInput, len(in.Lines))
	for i, l := range in.Lines {
		ref := LineRef{ItemID: l.ItemID, PartyID: in.PartyID, GroupID: l.TaxGroupID}
		if l.ItemID != uuid.Nil {
			var cat *uuid.UUID
			err := tx.QueryRow(ctx, `SELECT category_id FROM inventory.items WHERE id = $1 AND company_id = $2`, l.ItemID, companyID).Scan(&cat)
			if err == pgx.ErrNoRows {
				return Preview{}, apperr.NotFound("item")
			}
			if err != nil {
				return Preview{}, err
			}
			ref.CategoryID = deref(cat)
		}
		if out.Resolved[i], err = r.Line(ctx, ref); err != nil {
			return Preview{}, err
		}
		inputs[i] = out.Resolved[i].Input(l.Amount, false)
	}
	wh, err := r.Withholding(ctx, in.PartyID, in.WithholdingCodeID)
	if err != nil {
		return Preview{}, err
	}
	out.Result = Calc(inputs, r.Mode(out.Inclusive, wh))
	return out, nil
}

// Preview calculates a document without saving anything.
func (s *Service) Preview(ctx context.Context, in PreviewInput) (Preview, error) {
	var out Preview
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = PreviewTx(ctx, tx, in)
		return err
	})
	return out, err
}
