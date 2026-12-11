package notify

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/mailer"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/platform/testdb"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

func TestMain(m *testing.M) { testdb.Main(m) }

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func status(err error) int {
	if ae, ok := err.(*apperr.Error); ok {
		return ae.Status
	}
	return 0
}

func payload(t *testing.T, s string) map[string]any {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestMatchAndRender(t *testing.T) {
	data := payload(t, `{"warning": {"item_name": "Soap", "after": -12.5, "state": "available"}, "move_type": "sale", "qty": "7"}`)
	cases := []struct {
		c    Condition
		want bool
	}{
		{Condition{"warning.after", "lt", "-10"}, true},
		{Condition{"warning.after", "lt", "-20"}, false},
		{Condition{"warning.after", "gte", "-12.50"}, true},
		{Condition{"qty", "gt", "6"}, true}, // numbers sent as strings compare as numbers
		{Condition{"qty", "eq", "7.0"}, true},
		{Condition{"move_type", "eq", "sale"}, true},
		{Condition{"move_type", "ne", "sale"}, false},
		{Condition{"move_type", "in", "purchase, sale"}, true},
		{Condition{"warning.item_name", "contains", "SOA"}, true},
		{Condition{"warning.lot", "exists", ""}, false},
		{Condition{"warning.state", "exists", ""}, true},
		{Condition{"missing.path", "eq", ""}, false},
		{Condition{"move_type", "gt", "1"}, false}, // text is not a number
	}
	for _, c := range cases {
		if got := Match([]Condition{c.c}, data); got != c.want {
			t.Errorf("%+v: %v", c.c, got)
		}
	}
	if !Match(nil, data) {
		t.Error("no condition must match")
	}
	if Match([]Condition{{"move_type", "eq", "sale"}, {"qty", "lt", "5"}}, data) {
		t.Error("conditions are ANDed")
	}
	if got := Render("Stock of {{ warning.item_name }} is {{warning.after}} ({{nope}}) {{unclosed", data, 200); got != "Stock of Soap is -12.5 () {{unclosed" {
		t.Errorf("render %q", got)
	}
	if got := Render("{{warning.item_name}} and more text", data, 6); got != "Soap …" {
		t.Errorf("cut %q", got)
	}
}

// user creates an active user with a role (code) holding no permissions in the company.
func user(f *testkit.Fixture, email, roleCode string, companyID uuid.UUID) uuid.UUID {
	id := ids.New()
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO core.users (id, tenant_id, email, password_hash, full_name) VALUES ($1, $2, $3, 'x', $4)`, id, f.TenantID, email, email); err != nil {
			return err
		}
		var role uuid.UUID
		err := tx.QueryRow(ctx, `SELECT id FROM core.roles WHERE code = $1`, roleCode).Scan(&role)
		if err == pgx.ErrNoRows {
			role = ids.New()
			if _, err := tx.Exec(ctx, `INSERT INTO core.roles (id, tenant_id, code, name) VALUES ($1, $2, $3, $3)`, role, f.TenantID, roleCode); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO core.user_roles (id, tenant_id, user_id, role_id, company_id) VALUES ($1, $2, $3, $4, $5)`,
			ids.New(), f.TenantID, id, role, companyID)
		return err
	})
	return id
}

func as(f *testkit.Fixture, userID uuid.UUID) context.Context {
	return tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID, CompanyID: f.CompanyID, UserID: userID})
}

// pending reads the fixture tenant's unpublished outbox events of one type.
func pending(t *testing.T, f *testkit.Fixture, eventType string) []events.Event {
	t.Helper()
	var out []events.Event
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, tenant_id, event_type, aggregate_type, aggregate_id, payload, occurred_at FROM core.outbox
			WHERE event_type = $1 AND published_at IS NULL ORDER BY occurred_at, id`, eventType)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (events.Event, error) {
			var e events.Event
			var p []byte
			err := r.Scan(&e.ID, &e.TenantID, &e.Type, &e.AggregateType, &e.AggregateID, &p, &e.OccurredAt)
			e.Payload = p
			return e, err
		})
		return err
	})
	return out
}

func count(f *testkit.Fixture, q string, args ...any) int {
	var n int
	f.Tx(func(ctx context.Context, tx pgx.Tx) error { return tx.QueryRow(ctx, q, args...).Scan(&n) })
	return n
}

func TestRuleValidationAndCRUD(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := &Service{Pool: f.Pool}
	boss := user(f, "boss@test.local", "owner_role", f.CompanyID)
	bad := []RuleInput{
		{Name: "", EventType: EventStockLow, Recipients: Recipients{UserIDs: []uuid.UUID{boss}}},
		{Name: "x", EventType: "Not An Event", Recipients: Recipients{UserIDs: []uuid.UUID{boss}}},
		{Name: "x", EventType: EventStockLow},
		{Name: "x", EventType: EventStockLow, Recipients: Recipients{UserIDs: []uuid.UUID{ids.New()}}},
		{Name: "x", EventType: EventStockLow, Recipients: Recipients{RoleCodes: []string{"nobody"}}},
		{Name: "x", EventType: EventStockLow, Recipients: Recipients{Emails: []string{"a@example.com"}}}, // e-mail without the email channel
		{Name: "x", EventType: EventStockLow, Recipients: Recipients{Emails: []string{"not mail"}}, Channels: []string{ChannelEmail}},
		{Name: "x", EventType: EventStockLow, Recipients: Recipients{UserIDs: []uuid.UUID{boss}}, Channels: []string{"sms"}},
		{Name: "x", EventType: EventStockLow, Recipients: Recipients{UserIDs: []uuid.UUID{boss}}, Condition: []Condition{{"on_hand", "lt", "abc"}}},
		{Name: "x", EventType: EventStockLow, Recipients: Recipients{UserIDs: []uuid.UUID{boss}}, Condition: []Condition{{"on hand", "eq", "1"}}},
		{Name: "x", EventType: EventStockLow, Recipients: Recipients{UserIDs: []uuid.UUID{boss}}, Condition: []Condition{{"on_hand", "like", "1"}}},
	}
	for i, in := range bad {
		if _, err := s.CreateRule(f.Ctx, in); status(err) != http.StatusUnprocessableEntity {
			t.Errorf("case %d accepted or wrong error: %v", i, err)
		}
	}
	r := must(s.CreateRule(f.Ctx, RuleInput{Name: "Low stock", EventType: EventStockLow, Recipients: Recipients{UserIDs: []uuid.UUID{boss}}}))
	if !r.IsActive || r.Version != 1 || len(r.Channels) != 1 || r.Channels[0] != ChannelInApp {
		t.Fatalf("rule %+v", r)
	}
	if _, err := s.CreateRule(f.Ctx, RuleInput{Name: "LOW STOCK", EventType: EventStockLow, Recipients: Recipients{UserIDs: []uuid.UUID{boss}}}); status(err) != http.StatusConflict {
		t.Fatalf("duplicate name: %v", err)
	}
	must(s.CreateRule(f.Ctx, RuleInput{Name: "Negative", EventType: EventStockNegative, Recipients: Recipients{RoleCodes: []string{"owner_role"}}}))
	p1 := must(s.ListRules(f.Ctx, "", PageReq{Limit: 1}))
	if len(p1.Items) != 1 || p1.Items[0].Name != "Low stock" || p1.NextCursor == "" {
		t.Fatalf("page 1 %+v", p1)
	}
	p2 := must(s.ListRules(f.Ctx, "", PageReq{Limit: 1, Cursor: p1.NextCursor}))
	if len(p2.Items) != 1 || p2.Items[0].Name != "Negative" || p2.NextCursor != "" {
		t.Fatalf("page 2 %+v", p2)
	}
	if l := must(s.ListRules(f.Ctx, EventStockNegative, PageReq{})); len(l.Items) != 1 {
		t.Fatalf("by type %+v", l.Items)
	}
	off := false
	upd := must(s.UpdateRule(f.Ctx, r.ID, RuleInput{Name: "Low stock", EventType: EventStockLow, IsActive: &off, Version: 1,
		Recipients: Recipients{UserIDs: []uuid.UUID{boss}}}))
	if upd.IsActive || upd.Version != 2 {
		t.Fatalf("updated %+v", upd)
	}
	if _, err := s.UpdateRule(f.Ctx, r.ID, RuleInput{Name: "Low stock", EventType: EventStockLow, Version: 1,
		Recipients: Recipients{UserIDs: []uuid.UUID{boss}}}); status(err) != http.StatusConflict {
		t.Fatalf("stale version: %v", err)
	}
	if err := s.DeleteRule(f.Ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetRule(f.Ctx, r.ID); status(err) != http.StatusNotFound {
		t.Fatalf("deleted rule: %v", err)
	}
	if n := count(f, `SELECT count(*) FROM audit.audit_log WHERE entity = 'core.notification_rule'`); n != 4 {
		t.Fatalf("%d audit rows", n)
	}
}

func TestRulesNotifyFromEvents(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := &Service{Pool: f.Pool}
	soap := f.Item(inventory.ItemInput{Name: "Soap", Uom: "pcs"})
	boss := user(f, "boss@test.local", "store_boss", f.CompanyID)
	keeper := user(f, "keeper@test.local", "store_boss", f.CompanyID)

	// In-app to the role, e-mail to the boss and an extra address, only when on hand is under 10.
	must(s.CreateRule(f.Ctx, RuleInput{Name: "Very low stock", EventType: EventStockLow,
		Condition:  []Condition{{Field: "on_hand", Op: "lt", Value: "10"}},
		Recipients: Recipients{RoleCodes: []string{"store_boss"}, Emails: []string{"buyer@example.com"}},
		Channels:   []string{ChannelInApp, ChannelEmail}}))
	// A disabled rule and a rule of another type do nothing.
	off := false
	must(s.CreateRule(f.Ctx, RuleInput{Name: "Disabled", EventType: EventStockLow, IsActive: &off, Recipients: Recipients{UserIDs: []uuid.UUID{boss}}}))
	must(s.CreateRule(f.Ctx, RuleInput{Name: "Other", EventType: EventStockNegative, Recipients: Recipients{UserIDs: []uuid.UUID{boss}}}))

	emit := func(onHand string) {
		f.Tx(func(ctx context.Context, tx pgx.Tx) error {
			return events.Emit(ctx, tx, EventStockLow, "inventory.item", soap.ID,
				map[string]any{"item_id": soap.ID, "on_hand": onHand, "reorder_level": "10", "suggested_qty": "20"})
		})
	}
	emit("4")
	emit("15") // does not match the condition
	evs := pending(t, f, EventStockLow)
	if len(evs) != 2 {
		t.Fatalf("%d events", len(evs))
	}
	for _, e := range evs {
		if err := s.Handle(context.Background(), e); err != nil {
			t.Fatal(err)
		}
	}
	// Redelivery notifies nobody twice.
	if err := s.Handle(context.Background(), evs[0]); err != nil {
		t.Fatal(err)
	}
	if n := count(f, `SELECT count(*) FROM core.notifications WHERE event_id = $1`, evs[0].ID); n != 2 {
		t.Fatalf("%d in-app notifications for the matching event, want 2 (boss, keeper)", n)
	}
	if n := count(f, `SELECT count(*) FROM core.notifications WHERE event_id = $1`, evs[1].ID); n != 0 {
		t.Fatalf("non-matching event notified %d", n)
	}
	var title, body string
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT title, body FROM core.notifications WHERE user_id = $1`, boss).Scan(&title, &body)
	})
	if title != "Low stock: Soap" || !strings.Contains(body, "4 on hand, reorder level 10") {
		t.Fatalf("message %q / %q", title, body)
	}
	if n := count(f, `SELECT count(*) FROM core.mail_queue WHERE event_id = $1 AND status = 'pending'`, evs[0].ID); n != 3 {
		t.Fatalf("%d mails queued, want 3 (boss, keeper, buyer)", n)
	}
	if n := count(f, `SELECT count(*) FROM core.notification_events WHERE event_id = $1 AND NOT matched`, evs[1].ID); n != 1 {
		t.Fatalf("non-matching event not recorded: %d", n)
	}

	// The mail job sends the queue once.
	dev := &mailer.Log{}
	sent, err := SendPending(context.Background(), f.Pool, dev, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if sent < 3 || count(f, `SELECT count(*) FROM core.mail_queue WHERE status = 'sent'`) != 3 {
		t.Fatalf("sent %d", sent)
	}
	var toBuyer bool
	for _, m := range dev.Sent() {
		if m.To[0] == "buyer@example.com" && m.Subject == "Low stock: Soap" {
			toBuyer = true
		}
	}
	if !toBuyer {
		t.Fatalf("messages %+v", dev.Sent())
	}
	before := len(dev.Sent())
	if _, err := SendPending(context.Background(), f.Pool, dev, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	for _, m := range dev.Sent()[before:] {
		if strings.HasSuffix(m.To[0], "@test.local") || m.To[0] == "buyer@example.com" {
			t.Fatalf("mail sent twice: %+v", m)
		}
	}

	// The keeper's inbox: one unread; reading it clears the counter.
	inbox := must(s.Inbox(as(f, keeper), false, PageReq{}))
	if len(inbox.Items) != 1 || !inbox.Items[0].Personal || inbox.Items[0].ReadAt != nil {
		t.Fatalf("inbox %+v", inbox.Items)
	}
	if n := must(s.UnreadCount(as(f, keeper))); n != 1 {
		t.Fatalf("unread %d", n)
	}
	if err := s.MarkRead(as(f, keeper), inbox.Items[0].ID); err != nil {
		t.Fatal(err)
	}
	if n := must(s.UnreadCount(as(f, keeper))); n != 0 {
		t.Fatalf("unread after read %d", n)
	}
	// The boss cannot mark the keeper's notification.
	if err := s.MarkRead(as(f, boss), inbox.Items[0].ID); status(err) != http.StatusNotFound {
		t.Fatalf("foreign notification: %v", err)
	}
}

func TestMailRetriesAndFailures(t *testing.T) {
	f := testkit.StandardCompany(t)
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		if err := QueueMail(ctx, tx, Mail{CompanyID: f.CompanyID, To: "a@example.com", Subject: "Hi", Body: "x"}); err != nil {
			return err
		}
		if err := QueueMail(ctx, tx, Mail{To: "bad address", Subject: "Hi"}); status(err) != http.StatusUnprocessableEntity {
			t.Errorf("bad address queued: %v", err)
		}
		return nil
	})
	// One second ahead: on Windows Go's wall clock can trail PostgreSQL's now() (which stamped
	// next_attempt_at) by a timer tick, and the mail would not be due yet. The retry back-off is
	// at least a minute from the time passed in, so the checks below still hold.
	now := time.Now().Add(time.Second)
	failing := failMailer{}
	if n, _ := SendPending(context.Background(), f.Pool, failing, now); n != 0 {
		t.Fatalf("sent %d", n)
	}
	var attempts int
	var next time.Time
	var st string
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT status, attempts, next_attempt_at FROM core.mail_queue`).Scan(&st, &attempts, &next)
	})
	if st != "pending" || attempts != 1 || !next.After(now) {
		t.Fatalf("after a failure: %s %d %v", st, attempts, next)
	}
	// Not due yet: nothing happens.
	if n, _ := SendPending(context.Background(), f.Pool, &mailer.Log{}, now); n != 0 {
		t.Fatal("sent before its retry time")
	}
	if n, err := SendPending(context.Background(), f.Pool, &mailer.Log{}, next.Add(time.Second)); n != 1 || err != nil {
		t.Fatalf("retry sent %d (%v)", n, err)
	}
}

type failMailer struct{}

func (failMailer) Send(context.Context, mailer.Message) error { return context.DeadlineExceeded }

func TestInboxAndHTTP(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := &Service{Pool: f.Pool}
	ali := user(f, "ali@test.local", "staff", f.CompanyID)
	sara := user(f, "sara@test.local", "staff", f.CompanyID)
	// A company-wide notification (as the reorder job writes them) and a personal one for Ali.
	broadcast, personal := ids.New(), ids.New()
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO core.notifications (id, tenant_id, company_id, kind, title, created_at) VALUES ($1, $2, $3, 'inventory.stock.low', 'Low stock: Soap', now() - interval '1 hour')`,
			broadcast, f.TenantID, f.CompanyID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO core.notifications (id, tenant_id, company_id, user_id, kind, title) VALUES ($1, $2, $3, $4, 'reports.schedule.done', 'Report ready')`,
			personal, f.TenantID, f.CompanyID, ali)
		return err
	})
	if n := must(s.UnreadCount(as(f, ali))); n != 2 {
		t.Fatalf("ali unread %d", n)
	}
	if n := must(s.UnreadCount(as(f, sara))); n != 1 {
		t.Fatalf("sara unread %d", n)
	}
	// Sara reads the company-wide one; Ali still has it unread.
	if err := s.MarkRead(as(f, sara), broadcast); err != nil {
		t.Fatal(err)
	}
	if n := must(s.UnreadCount(as(f, ali))); n != 2 {
		t.Fatalf("ali unread after sara read %d", n)
	}
	// Keyset pages, newest first.
	p1 := must(s.Inbox(as(f, ali), false, PageReq{Limit: 1}))
	if len(p1.Items) != 1 || p1.Items[0].ID != personal || p1.NextCursor == "" {
		t.Fatalf("page 1 %+v", p1)
	}
	p2 := must(s.Inbox(as(f, ali), false, PageReq{Limit: 1, Cursor: p1.NextCursor}))
	if len(p2.Items) != 1 || p2.Items[0].ID != broadcast || p2.NextCursor != "" {
		t.Fatalf("page 2 %+v", p2)
	}

	r := chi.NewRouter()
	Mount(r, httpx.Deps{Pool: f.Pool})
	do := func(method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil).WithContext(as(f, ali))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
	if rec := do(http.MethodGet, "/core/notifications?limit=20&unread=true"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Report ready") {
		t.Fatalf("inbox: %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPost, "/core/notifications/"+personal.String()+"/read"); rec.Code != http.StatusNoContent {
		t.Fatalf("read: %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPost, "/core/notifications/read-all"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"marked":1`) {
		t.Fatalf("read-all: %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodGet, "/core/notifications/unread-count"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"unread":0`) {
		t.Fatalf("count: %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodGet, "/core/notification-rules/event-types"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), EventStockNegative) {
		t.Fatalf("event types: %d %s", rec.Code, rec.Body.String())
	}
	// Rules need their permission (Ali's identity is unrestricted here; check a restricted one).
	restricted := tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID, CompanyID: f.CompanyID, UserID: ali, Permissions: map[string]bool{}})
	req := httptest.NewRequest(http.MethodGet, "/core/notification-rules", nil).WithContext(restricted)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("rules without permission: %d", rec.Code)
	}
}
