package wms

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Task types.
const (
	TaskPutaway   = "putaway"
	TaskPick      = "pick"
	TaskReplenish = "replenish"
	TaskCount     = "count"
	TaskPack      = "pack"
)

// Task is one unit of work for a warehouse worker: move Qty of an item from one bin to another.
type Task struct {
	ID             uuid.UUID   `json:"id"`
	CompanyID      uuid.UUID   `json:"company_id"`
	WarehouseID    uuid.UUID   `json:"warehouse_id"`
	Type           string      `json:"task_type"`
	Status         string      `json:"status"`
	Priority       int         `json:"priority"`
	AssignedTo     uuid.UUID   `json:"assigned_to"`
	ItemID         uuid.UUID   `json:"item_id"`
	LotID          uuid.UUID   `json:"lot_id"`
	State          string      `json:"state"`
	FromBinID      uuid.UUID   `json:"from_bin_id"`
	ToBinID        uuid.UUID   `json:"to_bin_id"`
	SuggestedBinID uuid.UUID   `json:"suggested_bin_id"`
	Qty            dec.Decimal `json:"qty"`
	QtyDone        dec.Decimal `json:"qty_done"`
	Qty2           dec.Decimal `json:"qty2"`
	WaveID         uuid.UUID   `json:"wave_id"`
	Tote           string      `json:"tote"`
	CrossDock      bool        `json:"cross_dock"`
	SourceType     string      `json:"source_type"`
	SourceID       uuid.UUID   `json:"source_id"`
	SourceLineID   uuid.UUID   `json:"source_line_id"`
}

// Remaining is the quantity still to be confirmed.
func (t Task) Remaining() dec.Decimal { return t.Qty.Sub(t.QtyDone) }

const zeroUUID = `'00000000-0000-0000-0000-000000000000'::uuid`

const taskCols = `t.id, t.company_id, t.warehouse_id, t.task_type, t.status, t.priority, coalesce(t.assigned_to, ` + zeroUUID + `), t.item_id, t.lot_id, t.state,
	coalesce(t.from_bin_id, ` + zeroUUID + `), coalesce(t.to_bin_id, ` + zeroUUID + `), coalesce(t.suggested_bin_id, ` + zeroUUID + `), t.qty, t.qty_done, t.qty2,
	coalesce(t.wave_id, ` + zeroUUID + `), coalesce(t.tote, ''), t.cross_dock, coalesce(t.source_type, ''), coalesce(t.source_id, ` + zeroUUID + `), coalesce(t.source_line_id, ` + zeroUUID + `)`

func scanTask(row pgx.Row, extra ...any) (Task, error) {
	var t Task
	dest := []any{&t.ID, &t.CompanyID, &t.WarehouseID, &t.Type, &t.Status, &t.Priority, &t.AssignedTo, &t.ItemID, &t.LotID, &t.State,
		&t.FromBinID, &t.ToBinID, &t.SuggestedBinID, &t.Qty, &t.QtyDone, &t.Qty2, &t.WaveID, &t.Tote, &t.CrossDock, &t.SourceType, &t.SourceID, &t.SourceLineID}
	err := row.Scan(append(dest, extra...)...)
	return t, err
}

// insertTask writes a new task. ok is false when a replenishment task for the same item and bin
// is already open (the partial unique index refuses a second one).
func insertTask(ctx context.Context, tx pgx.Tx, t *Task) (ok bool, err error) {
	id, found := tenancy.From(ctx)
	if !found {
		return false, tenancy.ErrNoIdentity
	}
	t.ID = ids.New()
	if t.Status == "" {
		t.Status = "open"
	}
	if t.State == "" {
		t.State = "available"
	}
	if t.Priority == 0 {
		t.Priority = 100
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO wms.tasks (id, tenant_id, company_id, warehouse_id, task_type, status, priority, assigned_to, item_id, lot_id, state,
			from_bin_id, to_bin_id, suggested_bin_id, qty, qty2, wave_id, tote, cross_dock, source_type, source_id, source_line_id, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23)
		ON CONFLICT DO NOTHING`,
		t.ID, id.TenantID, t.CompanyID, t.WarehouseID, t.Type, t.Status, t.Priority, nullUUID(t.AssignedTo), t.ItemID, t.LotID, t.State,
		nullUUID(t.FromBinID), nullUUID(t.ToBinID), nullUUID(t.SuggestedBinID), t.Qty, t.Qty2, nullUUID(t.WaveID), nullStr(t.Tote), t.CrossDock,
		nullStr(t.SourceType), nullUUID(t.SourceID), nullUUID(t.SourceLineID), nullUUID(id.UserID))
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// GetTask loads a task.
func GetTask(ctx context.Context, tx pgx.Tx, taskID uuid.UUID) (Task, error) {
	t, err := scanTask(tx.QueryRow(ctx, `SELECT `+taskCols+` FROM wms.tasks t WHERE t.id = $1`, taskID))
	if err == pgx.ErrNoRows {
		return t, apperr.NotFound("task")
	}
	return t, err
}

// lockTask loads a task FOR UPDATE and checks that it can still be worked on. Two workers who
// confirm the same task at the same moment are serialised here: the second one sees it done.
func lockTask(ctx context.Context, tx pgx.Tx, taskID uuid.UUID) (Task, error) {
	t, err := scanTask(tx.QueryRow(ctx, `SELECT `+taskCols+` FROM wms.tasks t WHERE t.id = $1 FOR UPDATE`, taskID))
	if err == pgx.ErrNoRows {
		return t, apperr.NotFound("task")
	}
	if err != nil {
		return t, err
	}
	switch t.Status {
	case "open", "assigned", "in_progress":
	default:
		return t, apperr.Conflict("task_not_open", "this task is already %s", t.Status)
	}
	if t.WaveID != uuid.Nil {
		var ws string
		if err := tx.QueryRow(ctx, `SELECT status FROM wms.waves WHERE id = $1`, t.WaveID).Scan(&ws); err != nil {
			return t, err
		}
		if ws == "planned" {
			return t, apperr.Conflict("wave_not_released", "the wave of this task has not been released")
		}
		if ws == "cancelled" {
			return t, apperr.Conflict("task_not_open", "the wave of this task was cancelled")
		}
	}
	return t, nil
}

// AssignTask gives a task to a worker (uuid.Nil returns it to the shared queue).
func (s *Service) AssignTask(ctx context.Context, taskID, userID uuid.UUID) error {
	return s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		t, err := lockTask(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if t.Status == "in_progress" {
			if t.AssignedTo != userID {
				return apperr.Conflict("task_in_progress", "this task is being worked on")
			}
			return nil // already with this worker, who has started it: keep it in progress
		}
		status := "assigned"
		if userID == uuid.Nil {
			status = "open"
		}
		if _, err = tx.Exec(ctx, `UPDATE wms.tasks SET assigned_to = $2, status = $3, updated_at = now(), version = version + 1 WHERE id = $1`, taskID, nullUUID(userID), status); err != nil {
			return err
		}
		return record(ctx, tx, "wms.task", taskID, audit.ActionUpdate, map[string]any{"assigned_to": userID, "status": status}, "")
	})
}

// StartTask takes a task for the calling user and marks it in progress.
func (s *Service) StartTask(ctx context.Context, taskID uuid.UUID) (Task, error) {
	var out Task
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		t, err := lockTask(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if t.AssignedTo != uuid.Nil && t.AssignedTo != id.UserID {
			return apperr.Conflict("task_taken", "this task belongs to another worker")
		}
		if _, err := tx.Exec(ctx, `
			UPDATE wms.tasks SET assigned_to = $2, status = 'in_progress', started_at = coalesce(started_at, now()), updated_at = now(), version = version + 1
			WHERE id = $1`, taskID, nullUUID(id.UserID)); err != nil {
			return err
		}
		out, err = GetTask(ctx, tx, taskID)
		return err
	})
	return out, err
}

// CancelTask cancels a task that has not been completed. What was already confirmed stays moved.
func (s *Service) CancelTask(ctx context.Context, taskID uuid.UUID) error {
	return s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		t, err := lockTask(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE wms.tasks SET status = 'cancelled', done_at = now(), updated_at = now(), version = version + 1 WHERE id = $1`, taskID); err != nil {
			return err
		}
		if err := record(ctx, tx, "wms.task", taskID, audit.ActionCancel, map[string]any{"qty_done": t.QtyDone}, ""); err != nil {
			return err
		}
		return closeWaveIfDone(ctx, tx, t.WaveID)
	})
}

// ConfirmInput is what a worker reports for a task.
type ConfirmInput struct {
	TaskID uuid.UUID   `json:"-"`
	Qty    dec.Decimal `json:"qty"` // quantity moved now; may be less than what remains
	Qty2   dec.Decimal `json:"qty2"`
	// BinID is the bin the worker scanned. Putaway and replenishment: the destination (may differ
	// from the suggestion). Pick: must be the bin of the task. uuid.Nil = the bin of the task.
	BinID uuid.UUID `json:"bin_id"`
	// ItemID is the item the worker scanned; when set it must be the item of the task.
	ItemID uuid.UUID `json:"item_id"`
	// Short closes a pick task with less than the asked quantity: the bin did not have it.
	Short bool `json:"short"`
}

// ConfirmTask records work done on a task and moves the bin stock, in one transaction.
func (s *Service) ConfirmTask(ctx context.Context, in ConfirmInput) (Task, error) {
	var out Task
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = ConfirmTaskTx(ctx, tx, in)
		return err
	})
	return out, err
}

// ConfirmTaskTx is ConfirmTask inside the caller's transaction.
func ConfirmTaskTx(ctx context.Context, tx pgx.Tx, in ConfirmInput) (Task, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return Task{}, tenancy.ErrNoIdentity
	}
	t, err := lockTask(ctx, tx, in.TaskID)
	if err != nil {
		return t, err
	}
	if in.ItemID != uuid.Nil && in.ItemID != t.ItemID {
		return t, apperr.Validation("wrong_item", "the scanned item is not the item of this task")
	}
	if in.Qty.IsNegative() || (in.Qty.IsZero() && !in.Short) {
		return t, apperr.Validation("bad_qty", "quantity must be greater than zero")
	}
	if in.Qty.GreaterThan(t.Remaining()) {
		return t, apperr.Validation("over_confirm", "only %s remains on this task", t.Remaining().String())
	}
	if in.Short && t.Type != TaskPick && t.Type != TaskReplenish {
		return t, apperr.Validation("short_not_allowed", "only pick and replenishment tasks can be closed short")
	}
	if in.Qty2.IsZero() && !t.Qty2.IsZero() {
		// A handheld reports the base quantity only: the secondary quantity follows in proportion.
		in.Qty2 = dec.Qty(t.Qty2.Mul(in.Qty).Div(t.Qty))
	}
	if in.Qty.IsPositive() {
		if err := moveForTask(ctx, tx, t, in); err != nil {
			return t, err
		}
	}
	done := t.QtyDone.Add(in.Qty)
	status := "in_progress"
	switch {
	case done.Equal(t.Qty):
		status = "done"
	case in.Short:
		status = "short"
	}
	finished := status != "in_progress"
	worker := t.AssignedTo
	if worker == uuid.Nil {
		worker = id.UserID
	}
	if _, err := tx.Exec(ctx, `
		UPDATE wms.tasks SET qty_done = $2, status = $3, assigned_to = $4, started_at = coalesce(started_at, now()),
			done_at = CASE WHEN $5 THEN now() ELSE NULL END, done_by = CASE WHEN $5 THEN $6::uuid ELSE NULL END,
			to_bin_id = coalesce($7, to_bin_id), updated_at = now(), version = version + 1
		WHERE id = $1`, t.ID, done, status, nullUUID(worker), finished, nullUUID(id.UserID), destOverride(t, in)); err != nil {
		return t, err
	}
	if finished {
		if err := closeWaveIfDone(ctx, tx, t.WaveID); err != nil {
			return t, err
		}
	}
	out, err := GetTask(ctx, tx, t.ID)
	if err != nil {
		return out, err
	}
	event := ""
	if finished {
		event = EventTaskCompleted
	}
	return out, record(ctx, tx, "wms.task", t.ID, audit.ActionUpdate,
		map[string]any{"task_type": out.Type, "qty": in.Qty, "bin_id": in.BinID, "short": in.Short, "qty_done": out.QtyDone, "status": out.Status,
			"source_type": out.SourceType, "source_id": out.SourceID, "source_line_id": out.SourceLineID}, event)
}

// destOverride returns the bin to store as the task's destination when the worker put the stock
// somewhere else than suggested.
func destOverride(t Task, in ConfirmInput) *uuid.UUID {
	if (t.Type == TaskPutaway || t.Type == TaskReplenish) && in.BinID != uuid.Nil {
		return &in.BinID
	}
	return nil
}

func moveForTask(ctx context.Context, tx pgx.Tx, t Task, in ConfirmInput) error {
	// Two bin stock rows of the same item change: lock them in bin id order, as the bin sync hook does.
	to := in.BinID
	if t.Type == TaskPick || to == uuid.Nil {
		to = t.ToBinID
	}
	if to == uuid.Nil {
		to = t.SuggestedBinID
	}
	if err := lockBinRows(ctx, tx, t.CompanyID, t.WarehouseID, t.ItemID, t.LotID, t.State, t.FromBinID, to); err != nil {
		return err
	}
	switch t.Type {
	case TaskPutaway, TaskReplenish:
		toID := in.BinID
		if toID == uuid.Nil {
			toID = t.ToBinID
		}
		if toID == uuid.Nil {
			toID = t.SuggestedBinID
		}
		if toID == uuid.Nil {
			return apperr.Validation("bin_required", "scan the bin the stock was put in")
		}
		to, err := stockBin(ctx, tx, toID)
		if err != nil {
			return err
		}
		if to.WarehouseID != t.WarehouseID {
			return apperr.Validation("wrong_bin", "bin %s is in another warehouse", to.Code)
		}
		if ok, err := hasRoom(ctx, tx, to, t.ItemID, in.Qty, t.ID); err != nil {
			return err
		} else if !ok {
			return apperr.Conflict("bin_full", "bin %s does not have room for %s more", to.Code, in.Qty.String())
		}
		if t.FromBinID != uuid.Nil {
			from, err := stockBin(ctx, tx, t.FromBinID)
			if err != nil {
				return err
			}
			if err := binAdd(ctx, tx, t.CompanyID, from, t.ItemID, t.LotID, t.State, in.Qty.Neg(), in.Qty2.Neg()); err != nil {
				return err
			}
		}
		if err := binAdd(ctx, tx, t.CompanyID, to, t.ItemID, t.LotID, t.State, in.Qty, in.Qty2); err != nil {
			return err
		}
		return assertBinned(ctx, tx, t.CompanyID, t.WarehouseID, t.ItemID, t.LotID, t.State)
	case TaskPick:
		if t.FromBinID == uuid.Nil {
			return apperr.Validation("bin_required", "this pick task has no source bin")
		}
		if in.BinID != uuid.Nil && in.BinID != t.FromBinID {
			return apperr.Validation("wrong_bin", "the scanned bin is not the bin of this task")
		}
		from, err := stockBin(ctx, tx, t.FromBinID)
		if err != nil {
			return err
		}
		if err := binAdd(ctx, tx, t.CompanyID, from, t.ItemID, t.LotID, t.State, in.Qty.Neg(), in.Qty2.Neg()); err != nil {
			return err
		}
		if t.ToBinID == uuid.Nil {
			return nil // picked stock stays in the ledger, in no bin, until it is shipped
		}
		to, err := stockBin(ctx, tx, t.ToBinID)
		if err != nil {
			return err
		}
		return binAdd(ctx, tx, t.CompanyID, to, t.ItemID, t.LotID, t.State, in.Qty, in.Qty2)
	}
	return nil // count and pack tasks do not move stock
}

func closeWaveIfDone(ctx context.Context, tx pgx.Tx, waveID uuid.UUID) error {
	if waveID == uuid.Nil {
		return nil
	}
	_, err := tx.Exec(ctx, `
		UPDATE wms.waves w SET status = 'done', updated_at = now(), version = version + 1
		WHERE w.id = $1 AND w.status = 'released'
		  AND NOT EXISTS (SELECT 1 FROM wms.tasks t WHERE t.wave_id = w.id AND t.status IN ('open','assigned','in_progress'))`, waveID)
	return err
}

// TaskView is a task with the labels a handheld shows.
type TaskView struct {
	Task
	ItemCode     string `json:"item_code"`
	ItemName     string `json:"item_name"`
	LotNo        string `json:"lot_no"`
	FromBinCode  string `json:"from_bin_code"`
	ToBinCode    string `json:"to_bin_code"`
	PickSequence int    `json:"pick_sequence"`
}

// MyTasks lists the open work of the calling user in a warehouse: tasks assigned to them and
// tasks nobody has taken, by priority and then in walking order. Tasks of waves that are not
// released yet are left out.
func (s *Service) MyTasks(ctx context.Context, warehouseID uuid.UUID) ([]TaskView, error) {
	var out []TaskView
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		rows, err := tx.Query(ctx, `
			SELECT `+taskCols+`, i.code, i.name, coalesce(l.lot_no, ''), coalesce(fb.code, ''), coalesce(tb.code, sb.code, ''),
			       coalesce(fb.pick_sequence, tb.pick_sequence, sb.pick_sequence, 0)
			FROM wms.tasks t
			JOIN inventory.items i ON i.id = t.item_id
			LEFT JOIN inventory.lots l ON l.id = t.lot_id
			LEFT JOIN wms.bins fb ON fb.id = t.from_bin_id
			LEFT JOIN wms.bins tb ON tb.id = t.to_bin_id
			LEFT JOIN wms.bins sb ON sb.id = t.suggested_bin_id
			LEFT JOIN wms.waves w ON w.id = t.wave_id
			WHERE t.warehouse_id = $1 AND t.status IN ('open','assigned','in_progress')
			  AND (t.assigned_to IS NULL OR t.assigned_to = $2)
			  AND (w.id IS NULL OR w.status = 'released')
			ORDER BY t.priority, 28, t.created_at, t.id
			LIMIT 200`, warehouseID, id.UserID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var v TaskView
			t, err := scanTask(rows, &v.ItemCode, &v.ItemName, &v.LotNo, &v.FromBinCode, &v.ToBinCode, &v.PickSequence)
			if err != nil {
				return err
			}
			v.Task = t
			out = append(out, v)
		}
		return rows.Err()
	})
	return out, err
}

// tasksWhere loads tasks by a condition on alias t.
func tasksWhere(ctx context.Context, tx pgx.Tx, where string, args ...any) ([]Task, error) {
	rows, err := tx.Query(ctx, `SELECT `+taskCols+` FROM wms.tasks t WHERE `+where+` ORDER BY t.created_at, t.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// PullNextTask gives the calling worker their next task in a warehouse. A task the worker already
// holds (in progress first, then assigned) comes back first; otherwise the most urgent unassigned
// open task (priority, then age) is claimed for them. Tasks of waves that are not released are
// left out. types limits the task types (empty: all). found is false when there is no work.
//
// The claim reads with FOR UPDATE SKIP LOCKED: workers pulling at the same moment each lock a
// different row instead of queueing on the same one, so no task is handed out twice.
func (s *Service) PullNextTask(ctx context.Context, warehouseID uuid.UUID, types []string) (out Task, found bool, err error) {
	if types == nil {
		types = []string{}
	}
	err = s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		id, ok := tenancy.From(ctx)
		if !ok || id.UserID == uuid.Nil {
			return tenancy.ErrNoIdentity
		}
		const released = `(t.wave_id IS NULL OR EXISTS (SELECT 1 FROM wms.waves w WHERE w.id = t.wave_id AND w.status = 'released'))`
		typed := func(p string) string {
			return `(cardinality(` + p + `::text[]) = 0 OR t.task_type = ANY(` + p + `::text[]))`
		}
		t, err := scanTask(tx.QueryRow(ctx, `
			SELECT `+taskCols+` FROM wms.tasks t
			WHERE t.warehouse_id = $1 AND t.assigned_to = $2 AND t.status IN ('assigned','in_progress') AND `+typed("$3")+` AND `+released+`
			ORDER BY t.status = 'in_progress' DESC, t.priority, t.created_at, t.id
			LIMIT 1`, warehouseID, id.UserID, types))
		if err == nil {
			out, found = t, true
			return nil
		}
		if err != pgx.ErrNoRows {
			return err
		}
		t, err = scanTask(tx.QueryRow(ctx, `
			SELECT `+taskCols+` FROM wms.tasks t
			WHERE t.warehouse_id = $1 AND t.status = 'open' AND t.assigned_to IS NULL AND `+typed("$2")+` AND `+released+`
			ORDER BY t.priority, t.created_at, t.id
			LIMIT 1
			FOR UPDATE OF t SKIP LOCKED`, warehouseID, types))
		if err == pgx.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE wms.tasks SET assigned_to = $2, status = 'assigned', updated_at = now(), version = version + 1 WHERE id = $1`,
			t.ID, id.UserID); err != nil {
			return err
		}
		if err := record(ctx, tx, "wms.task", t.ID, audit.ActionUpdate, map[string]any{"assigned_to": id.UserID, "status": "assigned", "pulled": true}, ""); err != nil {
			return err
		}
		out, err = GetTask(ctx, tx, t.ID)
		found = err == nil
		return err
	})
	return out, found, err
}

// PullInput is the body of POST /wms/tasks/next.
type PullInput struct {
	WarehouseID uuid.UUID `json:"warehouse_id"`
	TaskTypes   []string  `json:"task_types"` // optional: only these task types
}
