package inventory

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/dec"
)

// Promotions on a whole bill (X1, ADR-0047). The till asks for a quote as the cart changes and shows
// what each line gets; the sale works the same quote out again and lets that much of each line's
// discount through without a discount right or a supervisor, like a coupon.
//
//   - A line gets the best of the line promotions that cover it (percent, fixed, buy X get Y);
//     promotions do not stack.
//   - Mix and match then groups the units of the lines no line promotion took: most expensive first,
//     every full set of MixQty units costs MixPrice. The set's saving is spread over its units by price.
//   - A promotion counts only on its dates, weekdays and hours (the company's time zone).

// PromoLine is one line of a bill as the promotions see it. Gross is the line before any discount.
type PromoLine struct {
	ItemID     uuid.UUID
	CategoryID uuid.UUID
	Qty        dec.Decimal
	Gross      dec.Decimal
}

// LinePromo is what a promotion gives one line; a zero Discount means none.
type LinePromo struct {
	PromotionID uuid.UUID   `json:"promotion_id,omitempty"`
	Name        string      `json:"name,omitempty"`
	Discount    dec.Decimal `json:"discount"`
}

// openAt reports whether the promotion's weekdays and hours include the local time.
func (p Promotion) openAt(local time.Time) bool {
	r := p.Rule
	if r.Days != 0 && r.Days != 127 {
		wd := int(local.Weekday()+6) % 7 // Monday = 0
		if r.Days&(1<<wd) == 0 {
			return false
		}
	}
	from, to := strings.TrimSpace(r.FromTime), strings.TrimSpace(r.ToTime)
	if from == "" || to == "" {
		return true
	}
	now := local.Format("15:04")
	if from < to {
		return now >= from && now < to
	}
	return now >= from || now < to // runs past midnight
}

// EvaluatePromotions works out the promotions of a bill. promos are the ones valid on the local date,
// highest priority first; the answer has one entry per line.
func EvaluatePromotions(promos []Promotion, lines []PromoLine, local time.Time) []LinePromo {
	out := make([]LinePromo, len(lines))
	var mixes []Promotion
	for _, p := range promos {
		if !p.Active || !p.openAt(local) {
			continue
		}
		if p.Kind == "mix_match" {
			mixes = append(mixes, p)
			continue
		}
		for i, l := range lines {
			if !l.Qty.IsPositive() || !l.Gross.IsPositive() || !p.Applies(l.ItemID, l.CategoryID) {
				continue
			}
			r := p.Apply(l.Qty, dec.Div(l.Gross, l.Qty))
			r.Discount = r.Discount.Round(2) // money the till shows
			if r.Discount.GreaterThan(out[i].Discount) {
				if r.Discount.GreaterThan(l.Gross) {
					r.Discount = l.Gross
				}
				out[i] = LinePromo{PromotionID: p.ID, Name: p.Name, Discount: r.Discount}
			}
		}
	}
	taken := make([]bool, len(lines))
	for i := range out {
		taken[i] = out[i].Discount.IsPositive()
	}
	for _, p := range mixes {
		type unit struct {
			line  int
			price dec.Decimal
		}
		var units []unit
		for i, l := range lines {
			if taken[i] || !l.Qty.IsPositive() || !l.Gross.IsPositive() || !l.Qty.Equal(l.Qty.Floor()) || l.Qty.GreaterThan(dec.I(1000)) ||
				!p.Applies(l.ItemID, l.CategoryID) {
				continue
			}
			price := dec.Div(l.Gross, l.Qty)
			for k := int64(0); k < l.Qty.IntPart(); k++ {
				units = append(units, unit{i, price})
			}
		}
		n := int(p.Rule.MixQty.IntPart())
		if n < 2 || len(units) < n {
			continue
		}
		sort.SliceStable(units, func(a, b int) bool { return units[a].price.GreaterThan(units[b].price) })
		saved := make([]dec.Decimal, len(lines))
		for start := 0; start+n <= len(units); start += n {
			set := units[start : start+n]
			sum := dec.Zero
			for _, u := range set {
				sum = sum.Add(u.price)
			}
			off := sum.Sub(p.Rule.MixPrice).Round(2)
			if !off.IsPositive() {
				continue
			}
			left := off
			for k, u := range set {
				share := left
				if k < len(set)-1 {
					share = dec.Div(off.Mul(u.price), sum).Round(2) // money the till shows
				}
				saved[u.line] = saved[u.line].Add(share)
				left = left.Sub(share)
			}
		}
		for i, s := range saved {
			if s.IsPositive() {
				out[i] = LinePromo{PromotionID: p.ID, Name: p.Name, Discount: dec.Money(s)}
				taken[i] = true
			}
		}
	}
	return out
}

// QuotePromotions works out the promotions of a bill at a moment, in the company's time zone. The
// lines' categories are looked up here.
func QuotePromotions(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, at time.Time, lines []PromoLine) ([]LinePromo, error) {
	var tz string
	if err := tx.QueryRow(ctx, `SELECT timezone FROM core.companies WHERE id = $1`, companyID).Scan(&tz); err != nil {
		return nil, err
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		loc = time.UTC
	}
	local := at.In(loc)
	day := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
	promos, err := loadPromotions(ctx, tx, companyID, &day)
	if err != nil || len(promos) == 0 {
		return make([]LinePromo, len(lines)), err
	}
	var itemIDs []uuid.UUID
	for _, l := range lines {
		itemIDs = append(itemIDs, l.ItemID)
	}
	rows, err := tx.Query(ctx, `SELECT id, category_id FROM inventory.items WHERE id = ANY($1)`, itemIDs)
	if err != nil {
		return nil, err
	}
	cats := map[uuid.UUID]uuid.UUID{}
	for rows.Next() {
		var id uuid.UUID
		var cat *uuid.UUID
		if err := rows.Scan(&id, &cat); err != nil {
			rows.Close()
			return nil, err
		}
		if cat != nil {
			cats[id] = *cat
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range lines {
		lines[i].CategoryID = cats[lines[i].ItemID]
	}
	return EvaluatePromotions(promos, lines, local), nil
}
