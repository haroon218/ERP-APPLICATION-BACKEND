package acct

import (
	"testing"
	"time"

	"github.com/erp/erp/internal/shared/dec"
)

func ymd(s string) time.Time {
	t, err := time.Parse(dateLayout, s)
	if err != nil {
		panic(err)
	}
	return t
}

// amounts runs the plan month by month (as the monthly run does) and returns the charges by month.
func amounts(p assetPlan, through string) map[string]string {
	var done []monthCharge
	last := ymd(through)
	for m := monthStart(p.start()); !m.After(last); m = m.AddDate(0, 1, 0) {
		to := monthEnd(m)
		if to.After(last) {
			to = last
		}
		done = append(done, p.charges(done, to)...)
	}
	out := map[string]string{}
	for _, c := range done {
		out[c.Month.Format("2006-01")] = c.Amount.StringFixed(2)
	}
	return out
}

func total(m map[string]string) dec.Decimal {
	t := dec.Zero
	for _, v := range m {
		t = t.Add(dec.S(v))
	}
	return t
}

func wantAmounts(t *testing.T, name string, got map[string]string, want map[string]string) {
	t.Helper()
	for m, w := range want {
		if got[m] != w {
			t.Errorf("%s: %s = %q, want %q", name, m, got[m], w)
		}
	}
}

// Worked by hand.
func TestStraightLineSchedule(t *testing.T) {
	// 10,000 with 1,000 left at the end, 36 months: 9,000 / 36 = 250.00 a month, from the first of a month.
	full := assetPlan{Method: MethodStraight, LifeMonths: 36, Cost: dec.S("10000"), Salvage: dec.S("1000"), InService: ymd("2027-01-01"), FiscalStartMonth: 1}
	got := amounts(full, "2031-12-31")
	wantAmounts(t, "full months", got, map[string]string{"2027-01": "250.00", "2027-02": "250.00", "2029-12": "250.00", "2030-01": ""})
	if len(got) != 36 || !total(got).Equal(dec.S("9000")) {
		t.Errorf("full months: %d months, total %s", len(got), total(got))
	}

	// 1,000 over 3 months: 333.33 + 333.33 + 333.34, the difference lands in the last month.
	odd := assetPlan{Method: MethodStraight, LifeMonths: 3, Cost: dec.S("1000"), InService: ymd("2027-01-01"), FiscalStartMonth: 1}
	got = amounts(odd, "2027-12-31")
	wantAmounts(t, "rounding", got, map[string]string{"2027-01": "333.33", "2027-02": "333.33", "2027-03": "333.34", "2027-04": ""})

	// 12,000 over 12 months from 11 January: 21 of 31 days = 677.42; eleven months of 1,000; the last
	// month (January 2028, up to the 10th) takes what is left: 322.58.
	part := assetPlan{Method: MethodStraight, LifeMonths: 12, Cost: dec.S("12000"), InService: ymd("2027-01-11"), FiscalStartMonth: 1}
	got = amounts(part, "2028-12-31")
	wantAmounts(t, "part months", got, map[string]string{"2027-01": "677.42", "2027-02": "1000.00", "2027-12": "1000.00", "2028-01": "322.58", "2028-02": ""})

	// Nothing before the first day of use, and a stop in the middle of a month: 15 of 30 days of April.
	if c := full.charges(nil, ymd("2026-12-31")); len(c) != 0 {
		t.Errorf("charged before use: %v", c)
	}
	got = amounts(full, "2027-04-15")
	wantAmounts(t, "stop", got, map[string]string{"2027-03": "250.00", "2027-04": "125.00"})

	// One late run charges the same as four monthly ones.
	late := full.charges(nil, ymd("2027-04-30"))
	if len(late) != 4 || late[3].Amount.StringFixed(2) != "250.00" {
		t.Errorf("late run = %v", late)
	}

	// Opening balance: 36,000 over 36 months, in use since 1 January 2026, 12,000 written off by 1 January
	// 2027: 24,000 over the 24 months left = 1,000. With 6,000 written off: 30,000 / 24 = 1,250.
	open := assetPlan{Method: MethodStraight, LifeMonths: 36, Cost: dec.S("36000"), InService: ymd("2026-01-01"), OpeningDate: ymd("2027-01-01"), OpeningAccum: dec.S("12000"), FiscalStartMonth: 1}
	got = amounts(open, "2030-12-31")
	wantAmounts(t, "opening", got, map[string]string{"2026-12": "", "2027-01": "1000.00", "2028-12": "1000.00", "2029-01": ""})
	open.OpeningAccum = dec.S("6000")
	got = amounts(open, "2030-12-31")
	wantAmounts(t, "opening behind", got, map[string]string{"2027-01": "1250.00", "2028-12": "1250.00", "2029-01": ""})
	// The life is over already: the rest goes in the first month.
	open.OpeningDate = ymd("2029-06-01")
	got = amounts(open, "2029-12-31")
	wantAmounts(t, "opening after life", got, map[string]string{"2029-06": "30000.00", "2029-07": ""})

	none := full
	none.Method = MethodNone
	if c := none.charges(nil, ymd("2030-12-31")); len(c) != 0 {
		t.Errorf("land depreciated: %v", c)
	}
}

func TestReducingBalanceSchedule(t *testing.T) {
	// 100,000 at 20% from 1 January. 2027: 100,000 × 20% = 20,000: eleven months of 1,666.67 and
	// 1,666.63 in December. 2028: 80,000 × 20% = 16,000: 1,333.33 a month, 1,333.37 in December.
	p := assetPlan{Method: MethodReducing, YearlyRate: dec.S("20"), Cost: dec.S("100000"), InService: ymd("2027-01-01"), FiscalStartMonth: 1}
	got := amounts(p, "2028-12-31")
	wantAmounts(t, "two years", got, map[string]string{"2027-01": "1666.67", "2027-11": "1666.67", "2027-12": "1666.63", "2028-01": "1333.33", "2028-12": "1333.37"})
	if !total(got).Equal(dec.S("36000")) {
		t.Errorf("two years = %s, want 36000", total(got))
	}

	// Financial year from July, in use from 16 June 2027 (15 of 30 days): June = 100,000 × 20% / 12 / 2 =
	// 833.33, and June ends that year. From July: 99,166.67 × 20% / 12 = 1,652.78.
	p.FiscalStartMonth, p.InService = 7, ymd("2027-06-16")
	got = amounts(p, "2027-07-31")
	wantAmounts(t, "july year", got, map[string]string{"2027-06": "833.33", "2027-07": "1652.78"})

	// Never below the salvage value: 1,000 at 60% keeping 700: 50 a month, 300 is gone after six months.
	p = assetPlan{Method: MethodReducing, YearlyRate: dec.S("60"), Cost: dec.S("1000"), Salvage: dec.S("700"), InService: ymd("2027-01-01"), FiscalStartMonth: 1}
	got = amounts(p, "2028-12-31")
	wantAmounts(t, "salvage", got, map[string]string{"2027-01": "50.00", "2027-06": "50.00", "2027-07": ""})
	if !total(got).Equal(dec.S("300")) {
		t.Errorf("salvage: total %s, want 300", total(got))
	}

	// Opening balance in the middle of a year: 100,000 less 30,000 so far, at 12% from 1 July: 700 a month.
	p = assetPlan{Method: MethodReducing, YearlyRate: dec.S("12"), Cost: dec.S("100000"), InService: ymd("2024-01-01"), OpeningDate: ymd("2027-07-01"), OpeningAccum: dec.S("30000"), FiscalStartMonth: 1}
	got = amounts(p, "2028-01-31")
	// 2027: 6 × 700 = 4,200; 2028: 65,800 × 12% / 12 = 658.
	wantAmounts(t, "opening", got, map[string]string{"2027-06": "", "2027-07": "700.00", "2027-12": "700.00", "2028-01": "658.00"})
}
