package wms

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// Warehouse-to-warehouse transfers use the documents of the inventory schema
// (inventory.transfers and inventory.transfer_lines). Stock on the road is held in the
// "in_transit" state at the destination warehouse; the cost pool is company-wide, so a transfer
// never changes value and posts no journal.

// TransferLineInput is one line of a transfer.
type TransferLineInput struct {
	ItemID uuid.UUID   `json:"item_id"`
	LotID  uuid.UUID   `json:"lot_id"`
	Qty    dec.Decimal `json:"qty"`
	Qty2   dec.Decimal `json:"qty2"`
}

// TransferInput creates a transfer between two warehouses of a company.
type TransferInput struct {
	CompanyID       uuid.UUID           `json:"-"`
	Date            time.Time           `json:"date"`
	FromWarehouseID uuid.UUID           `json:"from_warehouse_id"`
	ToWarehouseID   uuid.UUID           `json:"to_warehouse_id"`
	Notes           string              `json:"notes"`
	Lines           []TransferLineInput `json:"lines"`
}

// Transfer is a transfer document.
type Transfer struct {
	ID      uuid.UUID   `json:"id"`
	DocNo   string      `json:"doc_no"`
	Status  string      `json:"status"`
	LineIDs []uuid.UUID `json:"line_ids"`
}

// SourceTransfer is the source type of the stock moves of a transfer.
const SourceTransfer = "inventory.transfer"

// CreateTransfer creates a draft transfer.
func (s *Service) CreateTransfer(ctx context.Context, in TransferInput) (Transfer, error) {
	var out Transfer
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		if in.FromWarehouseID == in.ToWarehouseID {
			return apperr.Validation("same_warehouse", "the source and destination warehouse must differ")
		}
		if len(in.Lines) == 0 {
			return apperr.Validation("no_lines", "a transfer needs at least one line")
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM core.warehouses WHERE company_id = $1 AND id IN ($2, $3) AND is_active AND deleted_at IS NULL`,
			in.CompanyID, in.FromWarehouseID, in.ToWarehouseID).Scan(&n); err != nil {
			return err
		}
		if n != 2 {
			return apperr.NotFound("warehouse")
		}
		docNo, err := numbering.Next(ctx, tx, in.CompanyID, SourceTransfer, "TRF")
		if err != nil {
			return err
		}
		out = Transfer{ID: ids.New(), DocNo: docNo, Status: "draft"}
		if _, err := tx.Exec(ctx, `
			INSERT INTO inventory.transfers (id, tenant_id, company_id, doc_no, doc_date, from_warehouse_id, to_warehouse_id, notes, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			out.ID, id.TenantID, in.CompanyID, docNo, in.Date, in.FromWarehouseID, in.ToWarehouseID, nullStr(in.Notes), nullUUID(id.UserID)); err != nil {
			return err
		}
		// A line of a batch-tracked item that names no batch takes the first-to-expire batches of the source
		// (X10, ADR-0050: loading a van); it becomes one line per batch, in that order.
		var lines []TransferLineInput
		for i, l := range in.Lines {
			if !l.Qty.IsPositive() {
				return apperr.Validation("bad_qty", "line %d: quantity must be greater than zero", i+1)
			}
			if l.LotID != uuid.Nil || !l.Qty2.IsZero() {
				lines = append(lines, l)
				continue
			}
			item, err := inventory.GetItem(ctx, tx, l.ItemID)
			if err != nil {
				return err
			}
			allocs, err := inventory.AllocateLotsWith(ctx, tx, in.CompanyID, item, in.FromWarehouseID, inventory.StateAvailable, l.Qty, inventory.LotPick{AsOf: in.Date})
			if err != nil {
				return err
			}
			for _, a := range allocs {
				lines = append(lines, TransferLineInput{ItemID: l.ItemID, LotID: a.LotID, Qty: a.Qty})
			}
		}
		for i, l := range lines {
			lineID := ids.New()
			if _, err := tx.Exec(ctx, `
				INSERT INTO inventory.transfer_lines (id, tenant_id, transfer_id, line_no, item_id, lot_id, qty, qty2) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
				lineID, id.TenantID, out.ID, i+1, l.ItemID, l.LotID, l.Qty, l.Qty2); err != nil {
				return err
			}
			out.LineIDs = append(out.LineIDs, lineID)
		}
		return record(ctx, tx, SourceTransfer, out.ID, audit.ActionCreate, map[string]any{"transfer": out, "input": in}, "")
	})
	return out, err
}

type transferHead struct {
	companyID, from, to uuid.UUID
	status              string
}

func lockTransfer(ctx context.Context, tx pgx.Tx, transferID uuid.UUID) (transferHead, error) {
	var h transferHead
	err := tx.QueryRow(ctx, `SELECT company_id, from_warehouse_id, to_warehouse_id, status FROM inventory.transfers WHERE id = $1 FOR UPDATE`, transferID).
		Scan(&h.companyID, &h.from, &h.to, &h.status)
	if err == pgx.ErrNoRows {
		return h, apperr.NotFound("transfer")
	}
	return h, err
}

// ShipTransferInput ships a draft transfer.
type ShipTransferInput struct {
	TransferID uuid.UUID `json:"-"`
	Date       time.Time `json:"date"`
	// FromBins says which bin each line is taken from (line id -> bin). A line without a bin is
	// taken from stock that is in no bin.
	FromBins map[uuid.UUID]uuid.UUID `json:"from_bins"`
}

// ShipTransfer sends the goods: every line leaves "available" at the source warehouse and becomes
// "in_transit" at the destination, at unchanged cost.
func (s *Service) ShipTransfer(ctx context.Context, in ShipTransferInput) error {
	return s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		h, err := lockTransfer(ctx, tx, in.TransferID)
		if err != nil {
			return err
		}
		if h.status != "draft" {
			return apperr.Conflict("transfer_not_draft", "this transfer is %s", h.status)
		}
		rows, err := tx.Query(ctx, `SELECT id, item_id, lot_id, qty, qty2 FROM inventory.transfer_lines WHERE transfer_id = $1 ORDER BY line_no`, in.TransferID)
		if err != nil {
			return err
		}
		type line struct {
			id, item, lot uuid.UUID
			qty, qty2     dec.Decimal
		}
		var lines []line
		for rows.Next() {
			var l line
			if err := rows.Scan(&l.id, &l.item, &l.lot, &l.qty, &l.qty2); err != nil {
				rows.Close()
				return err
			}
			lines = append(lines, l)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		// A line that names its bin is released from that bin here (BinsHandled). A line without a
		// bin takes stock that is in no bin first; the bin sync hook releases the rest from bins in
		// walking order.
		var moves []inventory.Move
		fromBin := map[uuid.UUID]Bin{}
		for _, l := range lines {
			named := false
			if binID := in.FromBins[l.id]; binID != uuid.Nil {
				b, err := stockBin(ctx, tx, binID)
				if err != nil {
					return err
				}
				if b.WarehouseID != h.from {
					return apperr.Validation("wrong_bin", "bin %s is not in the source warehouse", b.Code)
				}
				fromBin[l.id], named = b, true
			}
			moves = append(moves,
				inventory.Move{Date: in.Date, ItemID: l.item, LotID: l.lot, WarehouseID: h.from, State: inventory.StateAvailable, Qty: l.qty.Neg(), Qty2: l.qty2.Neg(),
					MoveType: "transfer_out", SourceType: SourceTransfer, SourceID: in.TransferID, SourceLineID: l.id, PoolNeutral: true, BinsHandled: named},
				inventory.Move{Date: in.Date, ItemID: l.item, LotID: l.lot, WarehouseID: h.to, State: inventory.StateInTransit, Qty: l.qty, Qty2: l.qty2,
					MoveType: "transfer_in", SourceType: SourceTransfer, SourceID: in.TransferID, SourceLineID: l.id, PoolNeutral: true, BinsHandled: true})
		}
		// The named bins are emptied before the ledger posts, so that the hook, which runs at the end
		// of Post for the lines without a bin, sees bin stock that already excludes them. The cost
		// pools are locked first to keep the lock order of every writer: ledger, then bins.
		items := make([]uuid.UUID, 0, len(lines))
		for _, l := range lines {
			items = append(items, l.item)
		}
		if err := lockPools(ctx, tx, h.companyID, items); err != nil {
			return err
		}
		for _, l := range lines {
			if b, ok := fromBin[l.id]; ok {
				if err := binAdd(ctx, tx, h.companyID, b, l.item, l.lot, "available", l.qty.Neg(), l.qty2.Neg()); err != nil {
					return err
				}
			}
		}
		if _, err := inventory.Post(ctx, tx, h.companyID, moves); err != nil {
			return err
		}
		for _, l := range lines {
			if err := assertBinned(ctx, tx, h.companyID, h.from, l.item, l.lot, "available"); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `UPDATE inventory.transfers SET status = 'shipped', shipped_at = now(), updated_at = now(), version = version + 1 WHERE id = $1`, in.TransferID)
		if err != nil {
			return err
		}
		return record(ctx, tx, SourceTransfer, in.TransferID, audit.ActionPost, map[string]any{"status": "shipped", "from_bins": in.FromBins}, EventTransferShipped)
	})
}

// TransferReceiptLine is a quantity received on one transfer line.
type TransferReceiptLine struct {
	LineID  uuid.UUID   `json:"line_id"`
	Qty     dec.Decimal `json:"qty"`
	Qty2    dec.Decimal `json:"qty2"`
	ToBinID uuid.UUID   `json:"to_bin_id"` // optional: the bin the goods are received into
}

// ReceiveTransferInput receives all or part of a shipped transfer.
type ReceiveTransferInput struct {
	TransferID uuid.UUID             `json:"-"`
	Date       time.Time             `json:"date"`
	Lines      []TransferReceiptLine `json:"lines"`
}

// ReceiveTransfer receives goods at the destination: "in_transit" becomes "available". A partial
// receipt leaves the rest in transit and the transfer "partially_received". It returns the new
// status of the transfer.
func (s *Service) ReceiveTransfer(ctx context.Context, in ReceiveTransferInput) (string, error) {
	var status string
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		h, err := lockTransfer(ctx, tx, in.TransferID)
		if err != nil {
			return err
		}
		if h.status != "shipped" && h.status != "partially_received" {
			return apperr.Conflict("transfer_not_shipped", "this transfer is %s", h.status)
		}
		if len(in.Lines) == 0 {
			return apperr.Validation("no_lines", "nothing was received")
		}
		for _, r := range in.Lines {
			if !r.Qty.IsPositive() {
				return apperr.Validation("bad_qty", "received quantity must be greater than zero")
			}
			var item, lot uuid.UUID
			var qty, received dec.Decimal
			if err := tx.QueryRow(ctx, `SELECT item_id, lot_id, qty, qty_received FROM inventory.transfer_lines WHERE id = $1 AND transfer_id = $2 FOR UPDATE`,
				r.LineID, in.TransferID).Scan(&item, &lot, &qty, &received); err != nil {
				if err == pgx.ErrNoRows {
					return apperr.NotFound("transfer line")
				}
				return err
			}
			if received.Add(r.Qty).GreaterThan(qty) {
				return apperr.Validation("over_receipt", "only %s of this line is still in transit", qty.Sub(received).String())
			}
			if _, err := inventory.Post(ctx, tx, h.companyID, []inventory.Move{
				{Date: in.Date, ItemID: item, LotID: lot, WarehouseID: h.to, State: inventory.StateInTransit, Qty: r.Qty.Neg(), Qty2: r.Qty2.Neg(),
					MoveType: "transfer_in", SourceType: SourceTransfer, SourceID: in.TransferID, SourceLineID: r.LineID, PoolNeutral: true, BinsHandled: true},
				{Date: in.Date, ItemID: item, LotID: lot, WarehouseID: h.to, State: inventory.StateAvailable, Qty: r.Qty, Qty2: r.Qty2,
					MoveType: "transfer_in", SourceType: SourceTransfer, SourceID: in.TransferID, SourceLineID: r.LineID, PoolNeutral: true, BinsHandled: true},
			}); err != nil {
				return err
			}
			if r.ToBinID != uuid.Nil {
				b, err := GetBin(ctx, tx, r.ToBinID)
				if err != nil {
					return err
				}
				if b.WarehouseID != h.to {
					return apperr.Validation("wrong_bin", "bin %s is not in the destination warehouse", b.Code)
				}
				if err := ReceiveIntoBin(ctx, tx, PlaceInput{CompanyID: h.companyID, BinID: r.ToBinID, ItemID: item, LotID: lot, Qty: r.Qty, Qty2: r.Qty2}); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(ctx, `UPDATE inventory.transfer_lines SET qty_received = qty_received + $2 WHERE id = $1`, r.LineID, r.Qty); err != nil {
				return err
			}
		}
		var open int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM inventory.transfer_lines WHERE transfer_id = $1 AND qty_received < qty`, in.TransferID).Scan(&open); err != nil {
			return err
		}
		status = "partially_received"
		if open == 0 {
			status = "received"
		}
		_, err = tx.Exec(ctx, `
			UPDATE inventory.transfers SET status = $2, received_at = CASE WHEN $2 = 'received' THEN now() ELSE received_at END, updated_at = now(), version = version + 1
			WHERE id = $1`, in.TransferID, status)
		if err != nil {
			return err
		}
		return record(ctx, tx, SourceTransfer, in.TransferID, audit.ActionPost, map[string]any{"status": status, "receipt": in}, EventTransferReceived)
	})
	return status, err
}
