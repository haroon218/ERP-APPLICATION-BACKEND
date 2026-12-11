package reports

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

// addUser creates another user of the fixture's tenant.
func addUser(f *testkit.Fixture, email string) uuid.UUID {
	id := ids.New()
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO core.users (id, tenant_id, email, password_hash, full_name) VALUES ($1, $2, $3, 'x', $4)`, id, f.TenantID, email, email)
		return err
	})
	return id
}

// asUser is an identity of another user with the given permissions.
func asUser(f *testkit.Fixture, userID uuid.UUID, perms ...string) context.Context {
	p := map[string]bool{}
	for _, x := range perms {
		p[x] = true
	}
	return tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID, CompanyID: f.CompanyID, UserID: userID, Permissions: p})
}

func status(err error) int {
	if ae, ok := err.(*apperr.Error); ok {
		return ae.Status
	}
	return 0
}

func TestSavedViews(t *testing.T) {
	m := seedMonth(t)
	f := m.f
	s := &Service{Pool: f.Pool}
	owner := as(f, PermInventory, PermCostView, PermExport, PermViewShare)

	// Validation: unknown report, unknown column, bad filter, sharing without permission.
	if _, err := s.CreateView(owner, "nope", ViewInput{Name: "X"}); status(err) != http.StatusNotFound {
		t.Fatalf("unknown report: %v", err)
	}
	if _, err := s.CreateView(owner, "stock.on_hand", ViewInput{Name: "X", Config: ViewConfig{Columns: []string{"Nope"}}}); status(err) != http.StatusBadRequest && status(err) != http.StatusUnprocessableEntity {
		t.Fatalf("unknown column: %v", err)
	}
	if _, err := s.CreateView(owner, "stock.on_hand", ViewInput{Name: "X", Config: ViewConfig{Params: Params{"warehouse_id": "bad"}}}); err == nil {
		t.Fatal("bad filter accepted")
	}
	if _, err := s.CreateView(owner, "stock.on_hand", ViewInput{Name: "X", Config: ViewConfig{GroupBy: []string{"Item", "Unit", "Lot", "Warehouse"}}}); err == nil {
		t.Fatal("four grouping columns accepted")
	}
	noShare := as(f, PermInventory)
	if _, err := s.CreateView(noShare, "stock.on_hand", ViewInput{Name: "X", IsShared: true}); status(err) != http.StatusForbidden {
		t.Fatalf("share without permission: %v", err)
	}
	if _, err := s.CreateView(as(f, PermSales), "stock.on_hand", ViewInput{Name: "X"}); status(err) != http.StatusForbidden {
		t.Fatalf("view of a report without its permission: %v", err)
	}

	low := must(s.CreateView(owner, "stock.on_hand", ViewInput{Name: "Below reorder", IsDefault: true,
		Config: ViewConfig{Params: Params{"below_reorder": "true", "cursor": "dropped"}, Columns: []string{"Item", "Qty", "Value"},
			GroupBy: []string{"Warehouse"}, Sort: []SortKey{{Column: "Qty", Desc: true}}}}))
	if low.ReportID != "stock.on_hand" || !low.Mine || !low.IsDefault || low.Version != 1 || low.Config.Params["cursor"] != "" {
		t.Fatalf("view %+v", low)
	}
	if _, err := s.CreateView(owner, "stock.on_hand", ViewInput{Name: "below REORDER"}); status(err) != http.StatusConflict {
		t.Fatalf("duplicate name: %v", err)
	}
	all := must(s.CreateView(owner, "stock.on_hand", ViewInput{Name: "All stock", IsShared: true, IsDefault: true}))
	// The new default replaced the old one.
	if v := must(s.GetView(owner, low.ID)); v.IsDefault {
		t.Fatal("two default views")
	}

	// Run: the saved filter applies; the request may override it.
	run := must(s.RunView(owner, low.ID, nil, PageReq{}))
	page := run.Page.(Page[StockRow])
	if len(page.Items) != 1 || page.Items[0].Name != "Shampoo 200ml" || !page.Items[0].BelowReorder {
		t.Fatalf("below reorder run %+v", page.Items)
	}
	run = must(s.RunView(owner, low.ID, Params{"below_reorder": "false"}, PageReq{}))
	if n := len(run.Page.(Page[StockRow]).Items); n < 2 || run.Params["below_reorder"] != "false" {
		t.Fatalf("override: %d rows, params %v", n, run.Params)
	}

	// Another user sees the shared view, not the private one, and cannot change it.
	other := addUser(f, "clerk@test.local")
	clerk := asUser(f, other, PermInventory)
	list := must(s.ListViews(clerk, "stock.on_hand", PageReq{}))
	if len(list.Items) != 1 || list.Items[0].ID != all.ID || list.Items[0].Mine {
		t.Fatalf("clerk sees %+v", list.Items)
	}
	if _, err := s.GetView(clerk, low.ID); status(err) != http.StatusNotFound {
		t.Fatalf("private view visible: %v", err)
	}
	if err := s.DeleteView(clerk, all.ID); status(err) != http.StatusForbidden {
		t.Fatalf("clerk deleted a shared view: %v", err)
	}
	// Without the report's permission the shared view is invisible too.
	if _, err := s.GetView(asUser(f, other, PermSales), all.ID); status(err) != http.StatusNotFound {
		t.Fatalf("view of a forbidden report: %v", err)
	}
	if l := must(s.ListViews(asUser(f, other, PermSales), "", PageReq{})); len(l.Items) != 0 {
		t.Fatalf("forbidden report's views listed: %+v", l.Items)
	}

	// Keyset paging over the owner's views (by name).
	p1 := must(s.ListViews(owner, "", PageReq{Limit: 1}))
	if len(p1.Items) != 1 || p1.Items[0].Name != "All stock" || p1.NextCursor == "" {
		t.Fatalf("page 1 %+v", p1)
	}
	p2 := must(s.ListViews(owner, "", PageReq{Limit: 1, Cursor: p1.NextCursor}))
	if len(p2.Items) != 1 || p2.Items[0].Name != "Below reorder" || p2.NextCursor != "" {
		t.Fatalf("page 2 %+v", p2)
	}

	// Update with optimistic lock.
	in := ViewInput{Name: "Below reorder (main)", Config: low.Config, Version: low.Version}
	upd := must(s.UpdateView(owner, low.ID, in))
	if upd.Version != 2 || upd.Name != "Below reorder (main)" {
		t.Fatalf("updated %+v", upd)
	}
	if _, err := s.UpdateView(owner, low.ID, in); status(err) != http.StatusConflict {
		t.Fatalf("stale version: %v", err)
	}

	// HTTP: list, run as CSV with the view's columns, delete.
	h := s.Routes()
	rec := call(t, h, owner, "/stock.on_hand/views")
	if rec.Code != http.StatusOK {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	recs := runCSV(t, h, owner, "/views/"+low.ID.String()+"/run?format=csv")
	if len(recs[0]) != 3 || recs[0][0] != "Item" || recs[0][1] != "Qty" || recs[0][2] != "Value" {
		t.Fatalf("csv header %v", recs[0])
	}
	if len(recs) != 2 || recs[1][0] != "Shampoo 200ml" || recs[1][1] != "70" {
		t.Fatalf("csv rows %v", recs)
	}
	rec = call(t, h, owner, "/views/"+low.ID.String()+"/run?limit=10")
	var body struct {
		View SavedView       `json:"view"`
		Page json.RawMessage `json:"page"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body.View.ID != low.ID {
		t.Fatalf("run json: %d %s", rec.Code, rec.Body.String())
	}
	create := httptest.NewRequest(http.MethodPost, "/stock.on_hand/views", bytes.NewBufferString(`{"name":"From HTTP","config":{"columns":["Item"]}}`)).WithContext(owner)
	create.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, create)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rr.Code, rr.Body.String())
	}
	del := httptest.NewRequest(http.MethodDelete, "/views/"+low.ID.String(), nil).WithContext(owner)
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, del)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", rr.Code, rr.Body.String())
	}
	if _, err := s.GetView(owner, low.ID); status(err) != http.StatusNotFound {
		t.Fatalf("deleted view still there: %v", err)
	}
	// Create, update and delete are audited.
	var audits int
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM audit.audit_log WHERE entity = 'core.saved_view'`).Scan(&audits)
	})
	if audits != 5 { // low, all, update, HTTP create, delete
		t.Fatalf("%d audit rows", audits)
	}
}
