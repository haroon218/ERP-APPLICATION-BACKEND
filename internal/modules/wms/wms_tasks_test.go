package wms

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

// ---------- system bins, task assignment, pull-next, scheduled replenishment, FEFO ----------

// as returns a context for another worker of the fixture's company.
func (e *env) as(userID uuid.UUID) context.Context {
	return tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: e.f.TenantID, CompanyID: e.f.CompanyID, UserID: userID})
}

// rawTask inserts an open task in the MAIN warehouse.
func (e *env) rawTask(typ string, priority int, itemID, waveID uuid.UUID) Task {
	e.t.Helper()
	tk := Task{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Type: typ, Priority: priority, ItemID: itemID, Qty: d("1"), WaveID: waveID}
	e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := insertTask(ctx, tx, &tk)
		return err
	})
	return tk
}

func (e *env) pull(ctx context.Context, types ...string) (Task, bool) {
	e.t.Helper()
	tk, found, err := e.s.PullNextTask(ctx, e.f.WarehouseID, types)
	if err != nil {
		e.t.Fatalf("pull next task: %v", err)
	}
	return tk, found
}

func TestSystemBinsOnWarehouseSetup(t *testing.T) {
	e := setup(t)
	// The user already made a DMG bin: it keeps playing that role and is not duplicated.
	dmg := e.bin("DMG", BinDamaged, 5)

	made, err := e.s.SetupWarehouse(e.f.Ctx, e.f.CompanyID, e.f.WarehouseID)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"RECV": BinReceiving, "QC": BinQC, "STAGE": BinStaging}
	if len(made) != len(want) {
		t.Fatalf("setup created %d bins, want %d: %+v", len(made), len(want), made)
	}
	for _, b := range made {
		if want[b.Code] != b.BinType || b.Level != "bin" || b.WarehouseID != e.f.WarehouseID || b.Path != "/"+b.Code+"/" {
			t.Errorf("system bin %+v", b)
		}
	}
	// Idempotent: a second setup creates nothing.
	again, err := e.s.SetupWarehouse(e.f.Ctx, e.f.CompanyID, e.f.WarehouseID)
	if err != nil || len(again) != 0 {
		t.Fatalf("second setup created %d bins (err %v), want 0", len(again), err)
	}
	bins, err := e.s.ListBins(e.f.Ctx, e.f.WarehouseID)
	if err != nil {
		t.Fatal(err)
	}
	codes := map[string]Bin{}
	for _, b := range bins {
		codes[b.Code] = b
	}
	if len(bins) != 4 || codes["DMG"].ID != dmg.ID {
		t.Fatalf("bins after setup = %+v", bins)
	}
	testkit.Eq(t, "system bins flagged", e.scalar(`SELECT count(*) FROM wms.bins WHERE warehouse_id = $1 AND is_system`, e.f.WarehouseID), "3")
	testkit.Eq(t, "audited", e.scalar(`SELECT count(*) FROM audit.audit_log WHERE entity = 'wms.bin' AND entity_id = $1`, codes["RECV"].ID), "1")

	// A new warehouse gets all four, and the event consumers find them.
	w2 := e.warehouse("W2")
	made, err = e.s.SetupWarehouse(e.f.Ctx, e.f.CompanyID, w2)
	if err != nil || len(made) != 4 {
		t.Fatalf("setup of W2 created %d bins (err %v), want 4", len(made), err)
	}
	e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		for code, typ := range map[string]string{"RECV": BinReceiving, "QC": BinQC, "STAGE": BinStaging, "DMG": BinDamaged} {
			id, err := firstBin(ctx, tx, w2, typ)
			if err != nil {
				return err
			}
			b, err := BinByCode(ctx, tx, w2, code)
			if err != nil {
				return err
			}
			if id != b.ID {
				t.Errorf("first %s bin of W2 is not %s", typ, code)
			}
		}
		return nil
	})

	// A warehouse of no company of the caller is not found.
	_, err = e.s.SetupWarehouse(e.f.Ctx, e.f.CompanyID, ids.New())
	wantCode(t, err, "not_found")
}

func TestAssignTask(t *testing.T) {
	e := setup(t)
	rcv, dst := e.bin("RCV", BinReceiving, 0), e.bin("D-01", BinBulk, 1)
	it := e.item("AS", 10)
	e.stockIn(it, uuid.Nil, "10", "100", rcv.ID)
	tasks, err := e.s.CreatePutawayTasks(e.f.Ctx, PutawayInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, FromBinID: rcv.ID,
		Lines: []PutawayLine{{ItemID: it.ID, Qty: d("10")}}})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("putaway tasks = %+v (err %v)", tasks, err)
	}
	taskID := tasks[0].ID
	userA, userB := ids.New(), ids.New()
	ctxA, ctxB := e.as(userA), e.as(userB)
	state := func() (string, uuid.UUID) {
		t.Helper()
		var tk Task
		e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
			var err error
			tk, err = GetTask(ctx, tx, taskID)
			return err
		})
		return tk.Status, tk.AssignedTo
	}
	inList := func(ctx context.Context) bool {
		t.Helper()
		mine, err := e.s.MyTasks(ctx, e.f.WarehouseID)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range mine {
			if v.ID == taskID {
				return true
			}
		}
		return false
	}

	// Assigned to A: it leaves the shared queue and only A sees it.
	if err := e.s.AssignTask(e.f.Ctx, taskID, userA); err != nil {
		t.Fatal(err)
	}
	if st, who := state(); st != "assigned" || who != userA {
		t.Fatalf("after assign: %s %v", st, who)
	}
	if !inList(ctxA) || inList(ctxB) {
		t.Fatalf("A sees it: %v, B sees it: %v", inList(ctxA), inList(ctxB))
	}
	_, err = e.s.StartTask(ctxB, taskID)
	wantCode(t, err, "task_taken")

	// Unassigned: back in the shared queue, B sees it too.
	if err := e.s.AssignTask(e.f.Ctx, taskID, uuid.Nil); err != nil {
		t.Fatal(err)
	}
	if st, who := state(); st != "open" || who != uuid.Nil {
		t.Fatalf("after unassign: %s %v", st, who)
	}
	if !inList(ctxB) {
		t.Fatal("B does not see the unassigned task")
	}

	// A takes it again and starts: a supervisor can no longer give it to B or take it back.
	if err := e.s.AssignTask(e.f.Ctx, taskID, userA); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.StartTask(ctxA, taskID); err != nil {
		t.Fatal(err)
	}
	wantCode(t, e.s.AssignTask(e.f.Ctx, taskID, userB), "task_in_progress")
	wantCode(t, e.s.AssignTask(e.f.Ctx, taskID, uuid.Nil), "task_in_progress")
	if err := e.s.AssignTask(e.f.Ctx, taskID, userA); err != nil { // to the same worker: harmless
		t.Fatalf("reassign to the worker on it: %v", err)
	}
	if st, who := state(); st != "in_progress" || who != userA {
		t.Fatalf("reassigning to the worker on it changed the task: %s %v", st, who)
	}

	// Done: no assignment at all.
	if _, err := e.s.ConfirmTask(ctxA, ConfirmInput{TaskID: taskID, Qty: d("10"), BinID: dst.ID}); err != nil {
		t.Fatal(err)
	}
	wantCode(t, e.s.AssignTask(e.f.Ctx, taskID, userB), "task_not_open")
	wantCode(t, e.s.AssignTask(e.f.Ctx, ids.New(), userB), "not_found")
	if n := e.scalar(`SELECT count(*) FROM audit.audit_log WHERE entity = 'wms.task' AND entity_id = $1 AND after->>'assigned_to' IS NOT NULL`, taskID); !n.Equal(d("3")) {
		t.Errorf("assignments audited: %s, want 3 (assign, unassign, assign)", n.String())
	}
	testkit.Eq(t, "destination", e.inBin(dst.ID, it.ID, "available"), "10")
	e.assertBinInvariant()
}

func TestPullNextTask(t *testing.T) {
	e := setup(t)
	it := e.item("PN", 10)
	low := e.rawTask(TaskPutaway, 100, it.ID, uuid.Nil)
	urgent := e.rawTask(TaskReplenish, 10, it.ID, uuid.Nil)
	mid := e.rawTask(TaskPutaway, 50, it.ID, uuid.Nil)
	// A pick of a wave that is not released yet is not handed out, even at the top priority.
	var wave Wave
	e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		var err error
		wave, err = createWave(ctx, tx, e.f.CompanyID, e.f.WarehouseID, PickWave, "planned", uuid.Nil)
		return err
	})
	held := e.rawTask(TaskPick, 1, it.ID, wave.ID)

	a, b, c := e.as(ids.New()), e.as(ids.New()), e.as(ids.New())
	if tk, ok := e.pull(a); !ok || tk.ID != urgent.ID || tk.Status != "assigned" {
		t.Fatalf("A pulled %+v (found %v), want the priority-10 task", tk, ok)
	}
	// Pulling again returns the task A already holds.
	if tk, ok := e.pull(a); !ok || tk.ID != urgent.ID {
		t.Fatalf("A's second pull = %v, want the task A holds", tk.ID)
	}
	if _, ok := e.pull(b, TaskPick); ok {
		t.Fatal("B got a pick of a planned wave")
	}
	if tk, ok := e.pull(b); !ok || tk.ID != mid.ID {
		t.Fatalf("B pulled %v, want the priority-50 task", tk.ID)
	}
	if tk, ok := e.pull(c, TaskPutaway, TaskReplenish); !ok || tk.ID != low.ID {
		t.Fatalf("C pulled %v, want the priority-100 task", tk.ID)
	}
	if _, ok := e.pull(e.as(ids.New())); ok {
		t.Fatal("a fourth worker got a task; only the held pick is left")
	}
	// Released, the pick is handed out.
	e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE wms.waves SET status = 'released', released_at = now() WHERE id = $1`, wave.ID)
		return err
	})
	if tk, ok := e.pull(e.as(ids.New()), TaskPick); !ok || tk.ID != held.ID {
		t.Fatalf("pull after release = %v (found %v)", tk.ID, ok)
	}

	// Concurrent pulls: 6 open tasks, 10 workers at the same moment. Each task goes to exactly one
	// worker; the 4 without a task get none, nobody waits on a row another worker holds.
	const open, workers = 6, 10
	for i := 0; i < open; i++ {
		e.rawTask(TaskPutaway, 100, it.ID, uuid.Nil)
	}
	type result struct {
		user uuid.UUID
		task Task
		ok   bool
		err  error
	}
	results := make(chan result, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(user uuid.UUID) {
			defer wg.Done()
			<-start
			tk, ok, err := e.s.PullNextTask(e.as(user), e.f.WarehouseID, nil)
			results <- result{user, tk, ok, err}
		}(ids.New())
	}
	close(start)
	wg.Wait()
	close(results)
	seen := map[uuid.UUID]uuid.UUID{}
	got := 0
	for r := range results {
		if r.err != nil {
			t.Fatalf("concurrent pull: %v", r.err)
		}
		if !r.ok {
			continue
		}
		got++
		if other, dup := seen[r.task.ID]; dup {
			t.Fatalf("task %v handed to %v and %v", r.task.ID, other, r.user)
		}
		seen[r.task.ID] = r.user
		if r.task.AssignedTo != r.user {
			t.Errorf("task %v assigned to %v, pulled by %v", r.task.ID, r.task.AssignedTo, r.user)
		}
	}
	if got != open {
		t.Fatalf("%d workers got a task, want %d", got, open)
	}
	testkit.Eq(t, "unassigned open tasks", e.scalar(`SELECT count(*) FROM wms.tasks WHERE warehouse_id = $1 AND status = 'open'`, e.f.WarehouseID), "0")
}

func TestReplenishmentForCompany(t *testing.T) {
	e := setup(t)
	p1, p2, bulk := e.bin("P-01", BinPick, 1), e.bin("P-02", BinPick, 2), e.bin("BLK-01", BinBulk, 10)
	it, jt := e.item("RA", 10), e.item("RB", 10)
	e.stockIn(it, uuid.Nil, "100", "1000", bulk.ID)
	e.stockIn(jt, uuid.Nil, "100", "1000", bulk.ID)
	for _, r := range []ReplenishRuleInput{
		{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, ItemID: it.ID, PickBinID: p1.ID, Min: d("5"), Max: d("20")},
		{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, ItemID: jt.ID, PickBinID: p2.ID, Min: d("5"), Max: d("30")},
	} {
		if err := e.s.SetReplenishmentRule(e.f.Ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	// A second warehouse with a rule but nothing in reserve: no task, no failure.
	w2 := e.warehouse("W2")
	w2pick, err := e.s.CreateBin(e.f.Ctx, BinInput{CompanyID: e.f.CompanyID, WarehouseID: w2, Level: "bin", Code: "P-01", BinType: BinPick})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.SetReplenishmentRule(e.f.Ctx, ReplenishRuleInput{CompanyID: e.f.CompanyID, WarehouseID: w2, ItemID: it.ID, PickBinID: w2pick.ID, Min: d("1"), Max: d("2")}); err != nil {
		t.Fatal(err)
	}

	run := func() int64 {
		t.Helper()
		var n int64
		e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
			var err error
			n, err = RunReplenishmentForCompany(ctx, tx, e.f.CompanyID)
			return err
		})
		return n
	}
	if n := run(); n != 2 {
		t.Fatalf("first run created %d tasks, want 2", n)
	}
	testkit.Eq(t, "to P-01", e.scalar(`SELECT qty FROM wms.tasks WHERE task_type = 'replenish' AND to_bin_id = $1`, p1.ID), "20")
	testkit.Eq(t, "to P-02", e.scalar(`SELECT qty FROM wms.tasks WHERE task_type = 'replenish' AND to_bin_id = $1`, p2.ID), "30")
	if n := run(); n != 0 {
		t.Fatalf("second run created %d tasks, want 0", n)
	}
}

// TestFEFOPickConfirmAndReplenishment follows expiry lots through replenishment and picking: both
// take the earliest expiry first, never an expired or quarantined lot, and confirming the tasks
// moves exactly those lots.
func TestFEFOPickConfirmAndReplenishment(t *testing.T) {
	e := setup(t)
	pick, r1, r2, stg := e.bin("P-01", BinPick, 1), e.bin("R-01", BinReserve, 10), e.bin("R-02", BinReserve, 11), e.bin("STG", BinStaging, 99)
	it := e.f.Item(inventory.ItemInput{Code: "VAC", Name: "Vaccine", Uom: "pcs", CostPrice: dec.I(10), SalePrice: dec.I(20), Lots: true, Expiry: true})
	lot := func(no string, days int) uuid.UUID {
		exp := time.Now().AddDate(0, 0, days)
		var id uuid.UUID
		e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
			var err error
			id, err = inventory.EnsureLot(ctx, tx, inventory.LotInput{CompanyID: e.f.CompanyID, ItemID: it.ID, LotNo: no, ExpiryDate: &exp})
			return err
		})
		return id
	}
	late, soon, mid, expired, quar := lot("L-LATE", 60), lot("L-SOON", 10), lot("L-MID", 30), lot("L-EXP", 40), lot("L-QUAR", 5)
	e.stockIn(it, late, "4", "40", pick.ID)
	e.stockIn(it, soon, "6", "60", r1.ID)
	e.stockIn(it, expired, "50", "500", r1.ID)
	e.stockIn(it, quar, "50", "500", r2.ID)
	e.stockIn(it, mid, "20", "200", r2.ID)
	e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE inventory.lots SET expiry_date = CURRENT_DATE - 1 WHERE id = $1`, expired); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE inventory.lots SET status = 'quarantine' WHERE id = $1`, quar)
		return err
	})

	// The pick face holds 4, below min 5: the replenishment takes the earliest good lot (L-SOON, 6)
	// from reserve, not the quarantined L-QUAR (earlier) nor the expired L-EXP.
	if err := e.s.SetReplenishmentRule(e.f.Ctx, ReplenishRuleInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, ItemID: it.ID,
		PickBinID: pick.ID, Min: d("5"), Max: d("20")}); err != nil {
		t.Fatal(err)
	}
	rep, err := e.s.RunReplenishment(e.f.Ctx, e.f.CompanyID, e.f.WarehouseID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep) != 1 || rep[0].LotID != soon || rep[0].FromBinID != r1.ID || !rep[0].Qty.Equal(d("6")) {
		t.Fatalf("replenishment = %+v, want 6 of L-SOON from R-01", rep)
	}
	e.confirm(rep[0].ID, "6")
	testkit.Eq(t, "L-SOON on the pick face", e.scalar(`SELECT qty FROM wms.bin_stock WHERE bin_id = $1 AND lot_id = $2`, pick.ID, soon), "6")

	// Pick 8: all 6 of L-SOON (now on the pick face), then 2 of L-MID from reserve; L-LATE stays.
	plan, err := e.s.CreatePicks(e.f.Ctx, PickRequest{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, StagingBinID: stg.ID,
		Orders: []PickOrder{{SourceType: SourceSalesOrder, SourceID: ids.New(), Lines: []PickLine{{LineID: ids.New(), ItemID: it.ID, Qty: d("8")}}}}})
	if err != nil {
		t.Fatal(err)
	}
	byLot := map[uuid.UUID]Task{}
	for _, tk := range plan.Tasks {
		byLot[tk.LotID] = tk
	}
	if len(plan.Tasks) != 2 || len(plan.Shortages) != 0 ||
		byLot[soon].FromBinID != pick.ID || !byLot[soon].Qty.Equal(d("6")) ||
		byLot[mid].FromBinID != r2.ID || !byLot[mid].Qty.Equal(d("2")) {
		t.Fatalf("FEFO picks = %+v, shortages %+v", plan.Tasks, plan.Shortages)
	}
	for _, tk := range plan.Tasks {
		e.confirm(tk.ID, tk.Qty.String())
	}
	lotIn := func(binID, lotID uuid.UUID) dec.Decimal {
		return e.scalar(`SELECT coalesce(sum(qty), 0) FROM wms.bin_stock WHERE bin_id = $1 AND lot_id = $2`, binID, lotID)
	}
	testkit.Eq(t, "staged L-SOON", lotIn(stg.ID, soon), "6")
	testkit.Eq(t, "staged L-MID", lotIn(stg.ID, mid), "2")
	testkit.Eq(t, "L-LATE untouched", lotIn(pick.ID, late), "4")
	testkit.Eq(t, "L-MID left in reserve", lotIn(r2.ID, mid), "18")
	testkit.Eq(t, "expired lot untouched", lotIn(r1.ID, expired), "50")
	testkit.Eq(t, "quarantined lot untouched", lotIn(r2.ID, quar), "50")
	e.assertBinInvariant()
}
