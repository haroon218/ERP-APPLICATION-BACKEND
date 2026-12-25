package apitest

import (
	"net/http"
	"strings"
	"testing"
)

const assetsPath = "/api/v1/acct/fixed-assets"

// TestE2EFixedAssets: fixed assets over HTTP. A construction company has the module and its starter categories. It
// buys an excavator for 36,000 from the bank on 1 January (36 months: 1,000 a month), runs January, sells it on
// 28 February for 30,000: 1,000 more, book value 34,000, loss 4,000. A shop does not have the module: every
// route answers 403 until the super admin switches it on, and again once it is off.
func TestE2EFixedAssets(t *testing.T) {
	a := newAPI(t)
	owner, p := a.signUpAs("construction")
	type category struct {
		ID, Name, Method string
	}
	categories := func(s session) map[string]string {
		var cats page[category]
		s.get(assetsPath+"/categories", &cats)
		out := map[string]string{}
		for _, c := range cats.Items {
			out[c.Name] = c.ID
		}
		return out
	}
	cats := categories(owner)
	if len(cats) != 6 || cats["Land"] == "" {
		t.Fatalf("starter categories = %v", cats)
	}
	var banks page[struct {
		ID   string `json:"id"`
		Code string `json:"code"`
	}]
	owner.get("/api/v1/acct/accounts?type=asset&limit=200", &banks)
	bank := ""
	for _, b := range banks.Items {
		if b.Code == "1200" {
			bank = b.ID
		}
	}
	body := func(draft bool) map[string]any {
		return map[string]any{"name": "Excavator", "category_id": cats["Computers"], "purchase_date": day(1), "cost": "36000",
			"acquisition": "paid", "paid_from_account_id": bank, "warehouse_id": p.WarehouseID, "draft": draft}
	}
	type asset struct {
		ID, Code, Status, Accumulated, Gain string
		BookValue                           string `json:"book_value"`
		History                             []struct {
			Kind      string `json:"kind"`
			JournalNo string `json:"journal_no"`
		} `json:"history"`
	}
	var x asset
	r := owner.call(http.MethodPost, assetsPath, body(false), http.StatusCreated, &x)
	assertDecimalStrings(t, r.body, "cost", "accumulated", "book_value")

	// A manager only looks at accounts; the accountant does the work.
	manager, accountant := a.staff(t, p, "manager"), a.staff(t, p, "accountant")
	manager.get(assetsPath+"/"+x.ID, nil)
	expectProblem(t, manager.do(http.MethodPost, assetsPath, body(false)), http.StatusForbidden, "forbidden")
	expectProblem(t, manager.do(http.MethodPost, assetsPath+"/depreciation/runs", map[string]any{"month": "2027-01"}), http.StatusForbidden, "forbidden")
	expectProblem(t, a.staff(t, p, "cashier").do(http.MethodGet, assetsPath, nil), http.StatusForbidden, "forbidden")
	var run struct{ ID, Amount string }
	accountant.call(http.MethodPost, assetsPath+"/depreciation/runs", map[string]any{"month": "2027-01"}, http.StatusCreated, &run)
	eq(t, "january", run.Amount, "1000")
	expectProblem(t, accountant.do(http.MethodPost, assetsPath+"/depreciation/runs", map[string]any{"month": "2027-01"}), http.StatusConflict, "nothing_to_depreciate")
	expectProblem(t, accountant.do(http.MethodPost, assetsPath+"/depreciation/runs", map[string]any{"month": "soon"}), http.StatusUnprocessableEntity, "invalid_month")
	var fig struct{ Gain, Depreciation string }
	accountant.get(assetsPath+"/"+x.ID+"/disposal?date=2027-02-28&proceeds=30000", &fig)
	eq(t, "loss before", fig.Gain, "-4000")
	accountant.call(http.MethodPost, assetsPath+"/"+x.ID+"/dispose", map[string]any{"kind": "sale", "date": "2027-02-28", "proceeds": "30000", "account_id": bank}, http.StatusOK, &x)
	eq(t, "loss", x.Gain, "-4000")
	if x.Status != "disposed" || len(x.History) != 4 {
		t.Errorf("asset = %+v", x)
	}
	acc := owner.trialBalance(t, "2027-02-28")
	for code, want := range map[string]string{"1500": "0", "1510": "0", "1200": "-6000", "6330": "2000", "6335": "4000"} {
		if got := acc[code]; got == "" {
			got = "0"
			if want != got {
				t.Errorf("account %s missing", code)
			}
		} else {
			eq(t, "account "+code, got, want)
		}
	}

	// ---- a shop: off, on, off ----
	shop, sp := a.signUpAs("retail")
	id := "/" + sp.CompanyID.String()
	routes := []struct{ method, path string }{
		{"GET", ""}, {"POST", ""}, {"GET", id}, {"PUT", id}, {"POST", id + "/post"}, {"POST", id + "/cancel"}, {"GET", id + "/disposal"}, {"POST", id + "/dispose"},
		{"GET", "/categories"}, {"POST", "/categories"}, {"PUT", "/categories" + id}, {"GET", "/register"}, {"GET", "/depreciation/preview?month=2027-01"},
		{"GET", "/depreciation/runs"}, {"POST", "/depreciation/runs"}, {"GET", "/depreciation/runs" + id}, {"POST", "/depreciation/runs" + id + "/undo"},
	}
	refused := func(when string) {
		t.Helper()
		for _, rt := range routes {
			if r := shop.do(rt.method, assetsPath+rt.path, map[string]any{}); r.status != http.StatusForbidden {
				t.Errorf("%s: %s %s = %d, want 403", when, rt.method, rt.path, r.status)
			}
		}
	}
	// The table above is every route of the module.
	n := 0
	for op := range routerOperations(t, a.h) {
		if strings.Contains(op, " "+assetsPath) {
			n++
		}
	}
	if n != len(routes) {
		t.Errorf("%d routes, the test covers %d", n, len(routes))
	}
	modules := func(keys ...string) {
		t.Helper()
		r := a.do(http.MethodPut, "/api/v1/platform/tenants/"+sp.TenantID.String()+"/companies/"+sp.CompanyID.String()+"/modules",
			map[string]any{"modules": keys}, map[string]string{"X-Platform-Token": platformToken})
		if r.status != http.StatusOK {
			t.Fatalf("modules %v: %d %s", keys, r.status, r.body)
		}
	}
	refused("never on")
	modules("pos", "credit", "fixed_assets")
	if c := categories(shop); len(c) != 6 {
		t.Errorf("categories after switching on = %v", c)
	}
	// Another company's asset is not there for them, and one category more is not touched by off and on.
	expectProblem(t, shop.do(http.MethodGet, assetsPath+"/"+x.ID, nil), http.StatusNotFound, "not_found")
	shop.call(http.MethodPost, assetsPath+"/categories", map[string]any{"name": "Signs", "method": "straight_line", "life_months": 60}, http.StatusCreated, nil)
	modules("pos", "credit")
	refused("switched off")
	modules("pos", "credit", "fixed_assets")
	if c := categories(shop); len(c) != 7 {
		t.Errorf("categories after off and on = %v", c)
	}
}
