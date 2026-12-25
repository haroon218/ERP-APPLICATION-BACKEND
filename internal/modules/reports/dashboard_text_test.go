package reports

import (
	"testing"

	"github.com/shopspring/decimal"
)

func TestAlertWording(t *testing.T) {
	for _, c := range []struct{ got, want string }{
		{overdueMessage(1, decimal.RequireFromString("1234567.5")), "1 customer is overdue, 1,234,567.50"},
		{overdueMessage(3, decimal.RequireFromString("999")), "3 customers are overdue, 999.00 in total"},
		{overdueMessage(2, decimal.RequireFromString("-12000")), "2 customers are overdue, -12,000.00 in total"},
		{moreLowStock(1), "1 more item is at or below its reorder level"},
		{moreLowStock(4), "4 more items are at or below their reorder level"},
	} {
		if c.got != c.want {
			t.Errorf("got %q, want %q", c.got, c.want)
		}
	}
}
