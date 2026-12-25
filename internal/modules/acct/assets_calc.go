package acct

import (
	"time"

	"github.com/erp/erp/internal/shared/dec"
)

// Depreciation methods.
const (
	MethodNone     = "none"             // land: keeps its value
	MethodStraight = "straight_line"    // the same amount every month over the life
	MethodReducing = "reducing_balance" // a yearly percentage of the book value at the start of the financial year
)

// monthCharge is the depreciation of one asset for one calendar month.
type monthCharge struct {
	Month  time.Time // first day of the month
	Amount dec.Decimal
}

// assetPlan is what the depreciation of an asset is worked out from.
type assetPlan struct {
	Method           string
	LifeMonths       int
	YearlyRate       dec.Decimal
	Cost, Salvage    dec.Decimal
	InService        time.Time   // first day of use, the first day charged
	OpeningDate      time.Time   // opening balance only: what is charged here starts from this day
	OpeningAccum     dec.Decimal // depreciation before OpeningDate
	FiscalStartMonth int         // 1..12
}

// monthIdx numbers calendar months; daysIn is the length of the month of t.
func monthIdx(t time.Time) int { return t.Year()*12 + int(t.Month()) - 1 }

func idxMonth(i int) time.Time {
	return time.Date(i/12, time.Month(i%12+1), 1, 0, 0, 0, 0, time.UTC)
}

func monthEnd(t time.Time) time.Time { return monthStart(t).AddDate(0, 1, -1) }

func daysIn(t time.Time) int { return monthEnd(t).Day() }

func frac(days, of int) dec.Decimal { return dec.Div(dec.I(int64(days)), dec.I(int64(of))) }

// position is a day as a number of months: the month index plus the part of the month before the day.
func position(t time.Time) dec.Decimal {
	return dec.I(int64(monthIdx(t))).Add(frac(t.Day()-1, daysIn(t)))
}

// start is the first day this company charges.
func (p assetPlan) start() time.Time {
	if p.OpeningDate.After(p.InService) {
		return p.OpeningDate
	}
	return p.InService
}

// charges works out the months not charged yet, up to and including the day through. done is what
// was charged before (any order). The rules:
//   - amounts are rounded to 2 decimals, and nothing takes the book value below the salvage value;
//   - the first month and the month of through are prorated by days (both days included);
//   - straight line: (cost - salvage - opening) spread over the life that is left; the last month of
//     the life takes what is left, so the rounding differences land there;
//   - reducing balance: book value at the start of the financial year × yearly rate / 12; the last
//     month of the financial year makes the year's charge exact. A month is never re-opened: it goes
//     on after the last month charged.
func (p assetPlan) charges(done []monthCharge, through time.Time) []monthCharge {
	start := p.start()
	if p.Method == MethodNone || through.Before(start) {
		return nil
	}
	left := p.Cost.Sub(p.Salvage).Sub(p.OpeningAccum)
	next := monthIdx(start)
	hist := make([]monthCharge, 0, len(done)+12)
	for _, c := range done {
		left = left.Sub(c.Amount)
		if i := monthIdx(c.Month) + 1; i > next {
			next = i
		}
		hist = append(hist, c)
	}

	// Straight line: the amount of a full month, and the day the life ends (as a position).
	end := position(p.InService).Add(dec.I(int64(p.LifeMonths)))
	perMonth := dec.Zero
	if p.Method == MethodStraight {
		if rest := end.Sub(position(start)); rest.IsPositive() {
			perMonth = dec.Div(p.Cost.Sub(p.Salvage).Sub(p.OpeningAccum), rest)
		}
	}

	var out []monthCharge
	for i := next; i <= monthIdx(through) && left.IsPositive(); i++ {
		m := idxMonth(i)
		part := p.part(m, start, through)
		var amount dec.Decimal
		if p.Method == MethodStraight {
			stop := dec.I(int64(i + 1))
			if i == monthIdx(through) {
				stop = position(through.AddDate(0, 0, 1))
			}
			if amount = perMonth.Mul(part).Round(2); stop.GreaterThanOrEqual(end) {
				amount = left // the life ends in this month
			}
		} else {
			amount = p.reducing(hist, m, start, part)
		}
		if amount.GreaterThan(left) {
			amount = left
		}
		if !amount.IsPositive() {
			continue // too small to post; the last month of the life (or of the year) makes up for it
		}
		left = left.Sub(amount)
		c := monthCharge{Month: m, Amount: amount}
		out, hist = append(out, c), append(hist, c)
	}
	return out
}

// part is the share of the month m that lies between start and through (both days included).
func (p assetPlan) part(m, start, through time.Time) dec.Decimal {
	first, last := 1, daysIn(m)
	if monthIdx(start) == monthIdx(m) {
		first = start.Day()
	}
	if monthIdx(through) == monthIdx(m) {
		last = through.Day()
	}
	return frac(last-first+1, daysIn(m))
}

// reducing is the charge of month m: base × rate / 12 × part, with base the book value at the start of
// the financial year (or at the first day charged, in the first year).
func (p assetPlan) reducing(hist []monthCharge, m, start time.Time, part dec.Decimal) dec.Decimal {
	yearFrom := monthIdx(m) - ((int(m.Month())-p.FiscalStartMonth)%12+12)%12
	base, charged := p.Cost.Sub(p.OpeningAccum), dec.Zero
	for _, c := range hist {
		if monthIdx(c.Month) < yearFrom {
			base = base.Sub(c.Amount)
		} else {
			charged = charged.Add(c.Amount)
		}
	}
	share := func(months dec.Decimal) dec.Decimal {
		return base.Mul(p.YearlyRate).Mul(months).DivRound(dec.I(1200), 8).Round(2)
	}
	if monthIdx(m) == yearFrom+11 {
		// The year's last month: the whole year so far, less what is charged. The months before this
		// one are complete.
		months := part
		for i := yearFrom; i < yearFrom+11; i++ {
			if i >= monthIdx(start) {
				months = months.Add(p.part(idxMonth(i), start, monthEnd(idxMonth(i))))
			}
		}
		return share(months).Sub(charged)
	}
	return share(part)
}
