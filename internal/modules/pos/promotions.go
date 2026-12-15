package pos

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Promotions at the till (X1, ADR-0047): the till asks for a quote as the cart changes and puts each
// line's promotion into its discount; the sale works the quote out again, lets that much of each line's
// discount through without a discount right, and records what every promotion gave.

func minDec(a, b dec.Decimal) dec.Decimal {
	if a.LessThan(b) {
		return a
	}
	return b
}

// QuoteLine is a cart line the till asks about.
type QuoteLine struct {
	ItemID    uuid.UUID   `json:"item_id"`
	Qty       dec.Decimal `json:"qty"`
	UnitPrice dec.Decimal `json:"unit_price"`
}

// QuoteInput is the cart.
type QuoteInput struct {
	Lines []QuoteLine `json:"lines"`
	// CustomerID counts the promotions limited to the customer's group (X2); empty: a walk-in.
	CustomerID uuid.UUID `json:"customer_id"`
}

// Quote is what the promotions give each line, in the cart's order, and in all.
type Quote struct {
	Lines []inventory.LinePromo `json:"lines"`
	Total dec.Decimal           `json:"total"`
}

// QuotePromotions answers what the promotions running now give the cart.
func (s *Service) QuotePromotions(ctx context.Context, in QuoteInput) (Quote, error) {
	if len(in.Lines) > 500 {
		return Quote{}, apperr.Validation("too_many_lines", "a cart has at most 500 lines")
	}
	out := Quote{Total: dec.Zero}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		lines := make([]inventory.PromoLine, len(in.Lines))
		for i, l := range in.Lines {
			lines[i] = inventory.PromoLine{ItemID: l.ItemID, Qty: l.Qty, Gross: dec.Money(l.Qty.Mul(l.UnitPrice))}
		}
		var err error
		out.Lines, err = inventory.QuotePromotions(ctx, tx, id.CompanyID, in.CustomerID, time.Now(), lines)
		for _, l := range out.Lines {
			out.Total = out.Total.Add(l.Discount)
		}
		return err
	})
	return out, err
}

// recordPromotions works out the receipt's promotions at the moment it was rung up, records the part
// of each line's discount a promotion paid for, and returns that part per line.
func recordPromotions(ctx context.Context, tx pgx.Tx, id tenancy.Identity, in SaleInput, res sales.SaleResult) ([]dec.Decimal, error) {
	allow := make([]dec.Decimal, len(in.Lines))
	lines := make([]inventory.PromoLine, len(in.Lines))
	discounted := false
	for i, l := range in.Lines {
		allow[i] = dec.Zero
		// Weighed lines and lines sold by amount get no promotion (the till quotes them at zero).
		if i >= len(res.Lines) || l.IsFree || l.PriceBasis == "qty2" || l.Amount.IsPositive() {
			continue
		}
		discounted = discounted || l.Discount.IsPositive()
		r := res.Lines[i]
		qty := l.Qty
		if !qty.IsPositive() {
			qty = r.Qty
		}
		lines[i] = inventory.PromoLine{ItemID: r.ItemID, Qty: qty, Gross: dec.Money(qty.Mul(r.UnitPrice))}
	}
	if !discounted {
		return allow, nil
	}
	at := time.Now()
	if in.OfflineAt != nil {
		at = *in.OfflineAt
	}
	quote, err := inventory.QuotePromotions(ctx, tx, id.CompanyID, in.CustomerID, at, lines)
	if err != nil {
		return nil, err
	}
	for i, q := range quote {
		if !q.Discount.IsPositive() || i >= len(in.Lines) {
			continue
		}
		used := minDec(dec.Money(in.Lines[i].Discount), q.Discount)
		allow[i] = used
		if _, err := tx.Exec(ctx, `
			INSERT INTO pos.promotion_uses (id, tenant_id, company_id, promotion_id, invoice_id, line_no, item_id, qty, discount)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			ids.New(), id.TenantID, id.CompanyID, q.PromotionID, res.ID, i+1, lines[i].ItemID, lines[i].Qty, used); err != nil {
			return nil, err
		}
	}
	return allow, nil
}
