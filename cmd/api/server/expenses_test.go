package server_test

import (
	"net/http"
	"testing"
)

// TestExpenses: Accounts → Expenses (Scenario 9 steps C and D). Rent 2,000 and Electricity 500 are paid
// in cash; the list shows them newest first with their expense heads; a cancelled expense keeps its
// number, gets a reversal journal and drops out of the profit and loss.
func TestExpenses(t *testing.T) {
	a := newAPI(t)
	tn := a.provision("Expenses")
	s := a.ownerSession(tn)

	type row struct {
		ID       string `json:"id"`
		DocNo    string `json:"doc_no"`
		DocDate  string `json:"doc_date"`
		PaidFrom string `json:"paid_from"`
		Total    string `json:"total"`
		Status   string `json:"status"`
		Accounts string `json:"accounts"`
	}
	record := func(code, amount, memo, date string) row {
		t.Helper()
		r := s.do(http.MethodPost, "/api/v1/acct/expenses", map[string]any{
			"doc_date": date, "method": "cash", "notes": memo,
			"lines": []map[string]any{{"account_code": code, "amount": amount, "memo": memo}},
		})
		want(t, r, http.StatusCreated)
		var out row
		r.json(t, &out)
		return out
	}
	rent := record("6200", "2000", "Rent", "2027-01-28")
	power := record("6210", "500", "Electricity", "2027-01-29")

	var page struct {
		Items []row `json:"items"`
	}
	r := s.do(http.MethodGet, "/api/v1/acct/expenses?from=2027-01-01&to=2027-01-31", nil)
	want(t, r, http.StatusOK)
	r.json(t, &page)
	if len(page.Items) != 2 || page.Items[0].ID != power.ID || page.Items[1].ID != rent.ID {
		t.Fatalf("list %+v, want electricity then rent", page.Items)
	}
	if got := page.Items[1]; got.Total != "2000" || got.Status != "posted" || got.Accounts == "" || got.PaidFrom == "" || got.DocDate != "2027-01-28" {
		t.Errorf("rent row %+v", got)
	}

	var detail struct {
		row
		JournalID         *string `json:"journal_id"`
		ReversalJournalID *string `json:"reversal_journal_id"`
		CancelReason      *string `json:"cancel_reason"`
		Lines             []struct {
			AccountCode string `json:"account_code"`
			AccountName string `json:"account_name"`
			Amount      string `json:"amount"`
		} `json:"lines"`
	}
	r = s.do(http.MethodGet, "/api/v1/acct/expenses/"+power.ID, nil)
	want(t, r, http.StatusOK)
	r.json(t, &detail)
	if detail.JournalID == nil || len(detail.Lines) != 1 || detail.Lines[0].AccountCode != "6210" || detail.Lines[0].Amount != "500" {
		t.Fatalf("detail %+v", detail)
	}

	// Cancelling needs a reason, then reverses the journal once.
	if p := s.do(http.MethodPost, "/api/v1/acct/expenses/"+power.ID+"/cancel", map[string]any{}).problem(t); p.Code != "reason_required" {
		t.Errorf("cancel without reason: %s", p.Code)
	}
	r = s.do(http.MethodPost, "/api/v1/acct/expenses/"+power.ID+"/cancel", map[string]any{"reason": "Entered twice"})
	want(t, r, http.StatusOK)
	r.json(t, &detail)
	if detail.Status != "cancelled" || detail.ReversalJournalID == nil || detail.CancelReason == nil || *detail.CancelReason != "Entered twice" {
		t.Fatalf("after cancel %+v", detail)
	}
	if p := s.do(http.MethodPost, "/api/v1/acct/expenses/"+power.ID+"/cancel", map[string]any{"reason": "again"}).problem(t); p.Code != "not_posted" {
		t.Errorf("second cancel: %s", p.Code)
	}

	r = s.do(http.MethodGet, "/api/v1/acct/expenses?status=posted", nil)
	want(t, r, http.StatusOK)
	r.json(t, &page)
	if len(page.Items) != 1 || page.Items[0].ID != rent.ID {
		t.Errorf("posted only: %+v", page.Items)
	}

	// The profit and loss counts rent only.
	var pl struct {
		Expenses  string `json:"expenses"`
		NetProfit string `json:"net_profit"`
	}
	r = s.do(http.MethodGet, "/api/v1/acct/reports/profit-loss?from=2027-01-01&to=2027-01-31", nil)
	want(t, r, http.StatusOK)
	r.json(t, &pl)
	if pl.Expenses != "2000" || pl.NetProfit != "-2000" {
		t.Errorf("profit and loss after the cancel: expenses %s net %s, want 2000 and -2000", pl.Expenses, pl.NetProfit)
	}

	// The account picker is open to whoever records expenses.
	r = s.do(http.MethodGet, "/api/v1/acct/accounts?type=expense", nil)
	want(t, r, http.StatusOK)
}
