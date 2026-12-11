package reports

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/notify"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/mailer"
)

// A scheduled run queues one e-mail per recipient with the CSV attached, and emits
// reports.schedule.done; a notification rule tells the owner when a run fails.
func TestScheduledRunMailsAndNotifies(t *testing.T) {
	m := seedMonth(t)
	f := m.f
	s := &Service{Pool: f.Pool}
	giveOwnerRole(f, PermInventory, PermExport, PermSchedule, PermCostView)
	must(s.CreateSchedule(f.Ctx, f.CompanyID, ScheduleInput{Name: "Morning stock", ReportID: "stock.on_hand", Cron: "0 7 * * *",
		Recipients: []string{"owner@example.com", "cfo@example.com"}}))
	must(s.CreateSchedule(f.Ctx, f.CompanyID, ScheduleInput{Name: "Profit", ReportID: "profit.by_product", Cron: "0 8 * * *",
		Recipients: []string{"owner@example.com"}})) // the owner lacks reports.profit.view: this run fails
	ns := &notify.Service{Pool: f.Pool}
	must(ns.CreateRule(f.Ctx, notify.RuleInput{Name: "Failed reports", EventType: notify.EventScheduleDone,
		Condition:  []notify.Condition{{Field: "status", Op: "eq", Value: "failed"}},
		Recipients: notify.Recipients{PayloadUser: "owner_id"}}))

	runAt := time.Date(2027, 2, 1, 3, 0, 0, 0, time.UTC)
	if _, err := f.Owner.Exec(context.Background(), `UPDATE core.report_schedules SET next_run_at = $2 WHERE tenant_id = $1`, f.TenantID, runAt.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := RunDue(context.Background(), f.Pool, runAt); err != nil {
		t.Fatal(err)
	}

	// Two mails for the stock run (with the run attached), none for the failed run.
	var queued int
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM core.mail_queue WHERE report_run_id IS NOT NULL AND status = 'pending'`).Scan(&queued)
	})
	if queued != 2 {
		t.Fatalf("%d mails queued", queued)
	}

	// The done events reach the rule: one notification, for the failed run, to the owner.
	var evs []events.Event
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, tenant_id, event_type, aggregate_type, aggregate_id, payload, occurred_at FROM core.outbox
			WHERE event_type = $1 ORDER BY occurred_at, id`, notify.EventScheduleDone)
		if err != nil {
			return err
		}
		evs, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (events.Event, error) {
			var e events.Event
			var p []byte
			err := r.Scan(&e.ID, &e.TenantID, &e.Type, &e.AggregateType, &e.AggregateID, &p, &e.OccurredAt)
			e.Payload = p
			return e, err
		})
		return err
	})
	if len(evs) != 2 {
		t.Fatalf("%d schedule events", len(evs))
	}
	for _, e := range evs {
		if err := ns.Handle(context.Background(), e); err != nil {
			t.Fatal(err)
		}
	}
	inbox := must(ns.Inbox(f.Ctx, true, notify.PageReq{}))
	if len(inbox.Items) != 1 || inbox.Items[0].Title != "Scheduled report failed: Profit" {
		t.Fatalf("owner inbox %+v", inbox.Items)
	}

	// The mail job sends the stock report with its CSV.
	dev := &mailer.Log{}
	if _, err := notify.SendPending(context.Background(), f.Pool, dev, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	var got []mailer.Message
	for _, msg := range dev.Sent() {
		if msg.Subject == "Scheduled report: Morning stock" {
			got = append(got, msg)
		}
	}
	if len(got) != 2 || len(got[0].Attachments) != 1 {
		t.Fatalf("sent %+v", got)
	}
	a := got[0].Attachments[0]
	if !strings.HasPrefix(a.Name, "stock-on_hand-") || !strings.Contains(string(a.Data), "Shampoo 200ml") {
		t.Fatalf("attachment %s %q", a.Name, a.Data)
	}
}
