// Package dec holds decimal helpers for money and quantity. Floats are never used.
package dec

import (
	"sort"

	"github.com/shopspring/decimal"
)

// Decimal is the decimal type used across the code base.
type Decimal = decimal.Decimal

// Zero is decimal zero.
var Zero = decimal.Zero

// S parses a decimal literal and panics on bad input. For constants and tests.
func S(s string) Decimal { return decimal.RequireFromString(s) }

// I converts an int to a decimal.
func I(i int64) Decimal { return decimal.NewFromInt(i) }

// Money rounds half-up to the 4 decimals stored in ledgers.
func Money(d Decimal) Decimal { return d.Round(4) }

// Qty rounds to the 6 decimals stored for quantities.
func Qty(d Decimal) Decimal { return d.Round(6) }

// Cost rounds to the 10 decimals stored for unit costs and prices.
func Cost(d Decimal) Decimal { return d.Round(10) }

// Div divides with enough precision for unit costs.
func Div(a, b Decimal) Decimal {
	if b.IsZero() {
		return Zero
	}
	return a.DivRound(b, 16)
}

// Allocate splits total across weights with the largest-remainder method (ADR-0005).
// The shares are rounded to 4 decimals and always sum to total exactly.
// When all weights are zero the total is split evenly.
func Allocate(total Decimal, weights []Decimal) []Decimal {
	n := len(weights)
	out := make([]Decimal, n)
	if n == 0 {
		return out
	}
	sum := Zero
	for _, w := range weights {
		sum = sum.Add(w)
	}
	w := weights
	if sum.IsZero() {
		w = make([]Decimal, n)
		for i := range w {
			w[i] = decimal.NewFromInt(1)
		}
		sum = decimal.NewFromInt(int64(n))
	}
	unit := decimal.New(1, -4)
	type rem struct {
		i int
		r Decimal
	}
	rems := make([]rem, n)
	allocated := Zero
	for i := range w {
		exact := total.Mul(w[i]).DivRound(sum, 16)
		floor := exact.Truncate(4)
		out[i] = floor
		rems[i] = rem{i, exact.Sub(floor).Abs()}
		allocated = allocated.Add(floor)
	}
	left := total.Sub(allocated)
	sort.SliceStable(rems, func(a, b int) bool { return rems[a].r.GreaterThan(rems[b].r) })
	step := unit
	if left.IsNegative() {
		step = unit.Neg()
	}
	for k := 0; !left.IsZero() && k < 10*n; k++ {
		i := rems[k%n].i
		if left.Abs().LessThan(unit) {
			out[i] = out[i].Add(left)
			left = Zero
			break
		}
		out[i] = out[i].Add(step)
		left = left.Sub(step)
	}
	return out
}
