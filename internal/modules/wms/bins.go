// Package wms is the warehouse management module: bins, inbound (ASN, gate entry, QC, putaway),
// outbound (pick, pack, ship), replenishment, counting and transfers.
//
// Quantity per item, lot, warehouse and state lives in the stock ledger (inventory.stock_balances).
// This package adds where inside the warehouse that quantity sits: wms.bin_stock. The rule that ties
// the two together, checked after every command that adds stock to a bin:
//
//	sum(bin_stock.qty) over the bins of a warehouse <= stock_balances.qty   (per item, lot, state)
//
// The difference is "unassigned" stock: in the ledger but not yet put away.
package wms

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Service exposes warehouse use cases. Each method runs in one transaction.
type Service struct {
	Pool *pgxpool.Pool
	// Deliverer posts the sales delivery when a shipment of a sales order ships. Nil: shipments
	// ship the cartons only.
	Deliverer Deliverer
}

func (s *Service) tx(ctx context.Context, fn func(ctx context.Context, tx pgx.Tx) error) error {
	return tenancy.WithTx(ctx, s.Pool, fn)
}

// Bin levels, outermost first. A warehouse may use any suffix of this list ending in "bin".
var levels = []string{"zone", "aisle", "rack", "shelf", "bin"}

// Bin types.
const (
	BinPick      = "pick"
	BinBulk      = "bulk"
	BinReserve   = "reserve"
	BinReceiving = "receiving"
	BinStaging   = "staging"
	BinQC        = "qc"
	BinReturns   = "returns"
	BinDamaged   = "damaged"
)

// Bin is a location node. Only nodes with Level "bin" hold stock.
type Bin struct {
	ID             uuid.UUID    `json:"id"`
	WarehouseID    uuid.UUID    `json:"warehouse_id"`
	ParentID       uuid.UUID    `json:"parent_id"`
	Level          string       `json:"level"`
	Code           string       `json:"code"`
	Path           string       `json:"path"`
	BinType        string       `json:"bin_type"`
	CapacityQty    *dec.Decimal `json:"capacity_qty"`
	CapacityWeight *dec.Decimal `json:"capacity_weight"`
	PickSequence   int          `json:"pick_sequence"`
	Frozen         bool         `json:"frozen"`
	IsSystem       bool         `json:"is_system"` // RECV, QC, STAGE, DMG: part of the warehouse, cannot be renamed or deleted
	Version        int          `json:"version"`
}

// BinInput creates or changes a location node.
type BinInput struct {
	CompanyID      uuid.UUID    `json:"-"`
	WarehouseID    uuid.UUID    `json:"warehouse_id"`
	ParentID       uuid.UUID    `json:"parent_id"` // uuid.Nil for a top-level node
	Level          string       `json:"level"`     // zone, aisle, rack, shelf or bin
	Code           string       `json:"code"`      // unique in the warehouse, e.g. "A-01-03"
	BinType        string       `json:"bin_type"`  // for level bin; default bulk
	CapacityQty    *dec.Decimal `json:"capacity_qty"`
	CapacityWeight *dec.Decimal `json:"capacity_weight"`
	PickSequence   int          `json:"pick_sequence"`
	Version        int          `json:"version"` // required on update
}

const binCols = `id, warehouse_id, coalesce(parent_id, '00000000-0000-0000-0000-000000000000'::uuid), level, code, path, bin_type, capacity_qty, capacity_weight, pick_sequence, frozen, is_system, version`

func scanBin(row pgx.Row) (Bin, error) {
	var b Bin
	err := row.Scan(&b.ID, &b.WarehouseID, &b.ParentID, &b.Level, &b.Code, &b.Path, &b.BinType, &b.CapacityQty, &b.CapacityWeight, &b.PickSequence, &b.Frozen, &b.IsSystem, &b.Version)
	return b, err
}

func levelIndex(l string) int {
	for i, v := range levels {
		if v == l {
			return i
		}
	}
	return -1
}

// CreateBin adds a node to the location tree. A child must be at a deeper level than its parent, and
// the tree may not be deeper than the warehouse's bin_depth (0 = no limit).
func (s *Service) CreateBin(ctx context.Context, in BinInput) (Bin, error) {
	var out Bin
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = CreateBinTx(ctx, tx, in)
		return err
	})
	return out, err
}

// CreateBinTx is CreateBin inside the caller's transaction.
func CreateBinTx(ctx context.Context, tx pgx.Tx, in BinInput) (Bin, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return Bin{}, tenancy.ErrNoIdentity
	}
	in.Code = strings.TrimSpace(in.Code)
	if in.Code == "" || strings.Contains(in.Code, "/") {
		return Bin{}, apperr.Validation("bad_bin_code", "a location code is required and may not contain '/'")
	}
	li := levelIndex(in.Level)
	if li < 0 {
		return Bin{}, apperr.Validation("bad_bin_level", "level must be one of zone, aisle, rack, shelf, bin")
	}
	if in.BinType == "" {
		in.BinType = BinBulk
	}
	if err := in.check(); err != nil {
		return Bin{}, err
	}
	var maxDepth int
	if err := tx.QueryRow(ctx, `SELECT bin_depth FROM core.warehouses WHERE id = $1 AND company_id = $2`, in.WarehouseID, in.CompanyID).Scan(&maxDepth); err != nil {
		if err == pgx.ErrNoRows {
			return Bin{}, apperr.NotFound("warehouse")
		}
		return Bin{}, err
	}
	path, depth := "/"+in.Code+"/", 1
	if in.ParentID != uuid.Nil {
		p, err := scanBin(tx.QueryRow(ctx, `SELECT `+binCols+` FROM wms.bins WHERE id = $1 AND warehouse_id = $2 AND deleted_at IS NULL`, in.ParentID, in.WarehouseID))
		if err == pgx.ErrNoRows {
			return Bin{}, apperr.NotFound("parent location")
		}
		if err != nil {
			return Bin{}, err
		}
		if levelIndex(p.Level) >= li {
			return Bin{}, apperr.Validation("bad_bin_level", "a %s cannot be placed inside a %s", in.Level, p.Level)
		}
		path, depth = p.Path+in.Code+"/", strings.Count(p.Path, "/")
	}
	if maxDepth > 0 && depth > maxDepth {
		return Bin{}, apperr.Validation("bin_too_deep", "this warehouse allows %d location levels", maxDepth)
	}
	binID := ids.New()
	_, err := tx.Exec(ctx, `
		INSERT INTO wms.bins (id, tenant_id, company_id, warehouse_id, parent_id, level, depth, code, path, bin_type, capacity_qty, capacity_weight, pick_sequence, created_by, updated_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $14)`,
		binID, id.TenantID, in.CompanyID, in.WarehouseID, nullUUID(in.ParentID), in.Level, depth, in.Code, path, in.BinType,
		in.CapacityQty, in.CapacityWeight, in.PickSequence, nullUUID(id.UserID))
	if err != nil {
		if strings.Contains(err.Error(), "bins_code_uq") {
			return Bin{}, apperr.Conflict("duplicate_bin", "location %s already exists in this warehouse", in.Code)
		}
		return Bin{}, fmt.Errorf("wms: insert bin: %w", err)
	}
	b, err := GetBin(ctx, tx, binID)
	if err != nil {
		return b, err
	}
	return b, record(ctx, tx, "wms.bin", binID, audit.ActionCreate, b, "")
}

// GetBin loads a location node.
func GetBin(ctx context.Context, tx pgx.Tx, binID uuid.UUID) (Bin, error) {
	b, err := scanBin(tx.QueryRow(ctx, `SELECT `+binCols+` FROM wms.bins WHERE id = $1 AND deleted_at IS NULL`, binID))
	if err == pgx.ErrNoRows {
		return b, apperr.NotFound("bin")
	}
	return b, err
}

// BinByCode finds a location by its code (what a scanner reads from the bin label).
func BinByCode(ctx context.Context, tx pgx.Tx, warehouseID uuid.UUID, code string) (Bin, error) {
	b, err := scanBin(tx.QueryRow(ctx, `SELECT `+binCols+` FROM wms.bins WHERE warehouse_id = $1 AND code = $2 AND deleted_at IS NULL`, warehouseID, strings.TrimSpace(code)))
	if err == pgx.ErrNoRows {
		return b, apperr.NotFound("bin")
	}
	return b, err
}

// ListBins returns the location tree of a warehouse in path order.
func (s *Service) ListBins(ctx context.Context, warehouseID uuid.UUID) ([]Bin, error) {
	var out []Bin
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+binCols+` FROM wms.bins WHERE warehouse_id = $1 AND deleted_at IS NULL ORDER BY path`, warehouseID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			b, err := scanBin(rows)
			if err != nil {
				return err
			}
			out = append(out, b)
		}
		return rows.Err()
	})
	return out, err
}

// stockBin loads a bin that can hold stock and rejects frozen bins (stock take in progress).
func stockBin(ctx context.Context, tx pgx.Tx, binID uuid.UUID) (Bin, error) {
	b, err := GetBin(ctx, tx, binID)
	if err != nil {
		return b, err
	}
	if b.Level != "bin" {
		return b, apperr.Validation("not_a_bin", "%s is a %s, not a bin: it cannot hold stock", b.Code, b.Level)
	}
	if b.Frozen {
		return b, apperr.Conflict("bin_frozen", "bin %s is frozen for a stock count", b.Code)
	}
	return b, nil
}

// ---------- bin stock ----------

// BinQty is the stock of one item and lot in one bin.
type BinQty struct {
	BinID   uuid.UUID   `json:"bin_id"`
	BinCode string      `json:"bin_code"`
	ItemID  uuid.UUID   `json:"item_id"`
	LotID   uuid.UUID   `json:"lot_id"`
	State   string      `json:"state"`
	Qty     dec.Decimal `json:"qty"`
	Qty2    dec.Decimal `json:"qty2"`
}

// binAdd changes the quantity of an item in a bin by dq (and dq2). A decrease below zero fails.
func binAdd(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, b Bin, itemID, lotID uuid.UUID, state string, dq, dq2 dec.Decimal) error {
	id, ok := tenancy.From(ctx)
	if !ok {
		return tenancy.ErrNoIdentity
	}
	if state == "" {
		state = "available"
	}
	if dq.IsZero() && dq2.IsZero() {
		return nil
	}
	if !dq.IsNegative() {
		_, err := tx.Exec(ctx, `
			INSERT INTO wms.bin_stock (tenant_id, company_id, warehouse_id, bin_id, item_id, lot_id, state, qty, qty2)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			ON CONFLICT (tenant_id, company_id, bin_id, item_id, lot_id, state)
			DO UPDATE SET qty = wms.bin_stock.qty + EXCLUDED.qty, qty2 = wms.bin_stock.qty2 + EXCLUDED.qty2, updated_at = now()`,
			id.TenantID, companyID, b.WarehouseID, b.ID, itemID, lotID, state, dq, dq2)
		return err
	}
	tag, err := tx.Exec(ctx, `
		UPDATE wms.bin_stock SET qty = qty + $6, qty2 = qty2 + $7, updated_at = now()
		WHERE company_id = $1 AND bin_id = $2 AND item_id = $3 AND lot_id = $4 AND state = $5 AND qty + $6 >= 0`,
		companyID, b.ID, itemID, lotID, state, dq, dq2)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return &apperr.Error{Status: 409, Code: "bin_stock_short", Title: "Not enough stock in bin",
			Detail: fmt.Sprintf("bin %s does not hold %s of this item", b.Code, dq.Neg().String())}
	}
	return nil
}

// lockBinRows locks the bin stock rows of one item, lot and state in the given bins (all bins of
// the warehouse when binIDs is empty) in bin id order. Every command that changes more than one of
// these rows calls it first, so two commands never wait on each other's rows in opposite orders.
func lockBinRows(ctx context.Context, tx pgx.Tx, companyID, warehouseID, itemID, lotID uuid.UUID, state string, binIDs ...uuid.UUID) error {
	if state == "" {
		state = "available"
	}
	q := `SELECT 1 FROM wms.bin_stock WHERE company_id = $1 AND warehouse_id = $2 AND item_id = $3 AND lot_id = $4 AND state = $5`
	args := []any{companyID, warehouseID, itemID, lotID, state}
	if len(binIDs) > 0 {
		q += ` AND bin_id = ANY($6::uuid[])`
		args = append(args, binIDs)
	}
	_, err := tx.Exec(ctx, q+` ORDER BY bin_id FOR UPDATE`, args...)
	return err
}

// binQty returns the quantity of an item and lot in a bin, locking the row.
func binQty(ctx context.Context, tx pgx.Tx, binID, itemID, lotID uuid.UUID, state string) (dec.Decimal, error) {
	var q dec.Decimal
	err := tx.QueryRow(ctx, `SELECT qty FROM wms.bin_stock WHERE bin_id = $1 AND item_id = $2 AND lot_id = $3 AND state = $4 FOR UPDATE`, binID, itemID, lotID, state).Scan(&q)
	if err == pgx.ErrNoRows {
		return dec.Zero, nil
	}
	return q, err
}

// Unassigned returns ledger quantity minus the quantity placed in bins, for one item, lot,
// warehouse and state. It is never negative when the module's invariant holds.
func Unassigned(ctx context.Context, tx pgx.Tx, companyID, warehouseID, itemID, lotID uuid.UUID, state string) (dec.Decimal, error) {
	if state == "" {
		state = "available"
	}
	var ledger, binned dec.Decimal
	err := tx.QueryRow(ctx, `
		SELECT (SELECT coalesce(sum(qty), 0) FROM inventory.stock_balances
		        WHERE company_id = $1 AND warehouse_id = $2 AND item_id = $3 AND lot_id = $4 AND state = $5),
		       (SELECT coalesce(sum(qty), 0) FROM wms.bin_stock
		        WHERE company_id = $1 AND warehouse_id = $2 AND item_id = $3 AND lot_id = $4 AND state = $5)`,
		companyID, warehouseID, itemID, lotID, state).Scan(&ledger, &binned)
	return ledger.Sub(binned), err
}

// assertBinned fails when more stock is recorded in bins than the ledger holds.
func assertBinned(ctx context.Context, tx pgx.Tx, companyID, warehouseID, itemID, lotID uuid.UUID, state string) error {
	u, err := Unassigned(ctx, tx, companyID, warehouseID, itemID, lotID, state)
	if err != nil {
		return err
	}
	if u.IsNegative() {
		return &apperr.Error{Status: 409, Code: "bin_exceeds_ledger", Title: "Bins hold more than the stock ledger",
			Detail: fmt.Sprintf("bins would hold %s more than the warehouse has of this item", u.Neg().String())}
	}
	return nil
}

// roomFor returns how much more of an item fits in a bin by quantity and by weight. nil means no
// limit. Open putaway and replenishment tasks heading for the bin already claim room; excludeTask
// leaves out the task that is being confirmed.
func roomFor(ctx context.Context, tx pgx.Tx, b Bin, itemID, excludeTask uuid.UUID) (*dec.Decimal, error) {
	if b.CapacityQty == nil && b.CapacityWeight == nil {
		return nil, nil
	}
	var usedQty, usedWeight, inQty, inWeight dec.Decimal
	if err := tx.QueryRow(ctx, `
		SELECT coalesce(sum(s.qty), 0), coalesce(sum(s.qty * coalesce(i.weight, 0)), 0)
		FROM wms.bin_stock s JOIN inventory.items i ON i.id = s.item_id WHERE s.bin_id = $1`, b.ID).Scan(&usedQty, &usedWeight); err != nil {
		return nil, err
	}
	if err := tx.QueryRow(ctx, `
		SELECT coalesce(sum(t.qty - t.qty_done), 0), coalesce(sum((t.qty - t.qty_done) * coalesce(i.weight, 0)), 0)
		FROM wms.tasks t JOIN inventory.items i ON i.id = t.item_id
		WHERE t.to_bin_id = $1 AND t.task_type IN ('putaway','replenish') AND t.status IN ('open','assigned','in_progress') AND t.id <> $2`,
		b.ID, excludeTask).Scan(&inQty, &inWeight); err != nil {
		return nil, err
	}
	var room *dec.Decimal
	if b.CapacityQty != nil {
		r := b.CapacityQty.Sub(usedQty).Sub(inQty)
		room = &r
	}
	if b.CapacityWeight != nil {
		var unitWeight *dec.Decimal
		if err := tx.QueryRow(ctx, `SELECT weight FROM inventory.items WHERE id = $1`, itemID).Scan(&unitWeight); err != nil {
			return nil, err
		}
		if unitWeight != nil && unitWeight.IsPositive() {
			r := dec.Qty(b.CapacityWeight.Sub(usedWeight).Sub(inWeight).Div(*unitWeight))
			if room == nil || r.LessThan(*room) {
				room = &r
			}
		}
	}
	if room != nil && room.IsNegative() {
		z := dec.Zero
		room = &z
	}
	return room, nil
}

// hasRoom reports whether qty more of an item fits in a bin.
func hasRoom(ctx context.Context, tx pgx.Tx, b Bin, itemID uuid.UUID, qty dec.Decimal, excludeTask uuid.UUID) (bool, error) {
	room, err := roomFor(ctx, tx, b, itemID, excludeTask)
	if err != nil {
		return false, err
	}
	return room == nil || room.GreaterThanOrEqual(qty), nil
}

// PlaceInput puts stock that is already in the ledger into a bin.
type PlaceInput struct {
	CompanyID uuid.UUID
	BinID     uuid.UUID
	ItemID    uuid.UUID
	LotID     uuid.UUID
	State     string // default available
	Qty       dec.Decimal
	Qty2      dec.Decimal
}

// ReceiveIntoBin records that received stock sits in a bin (normally a receiving or QC bin).
// The purchase module calls it from the GRN, in the same transaction, right after posting the
// stock move. It fails when the bin is frozen, over capacity, or when bins would hold more than
// the ledger.
func ReceiveIntoBin(ctx context.Context, tx pgx.Tx, in PlaceInput) error {
	if !in.Qty.IsPositive() {
		return apperr.Validation("bad_qty", "quantity must be greater than zero")
	}
	b, err := stockBin(ctx, tx, in.BinID)
	if err != nil {
		return err
	}
	if ok, err := hasRoom(ctx, tx, b, in.ItemID, in.Qty, uuid.Nil); err != nil {
		return err
	} else if !ok {
		return apperr.Conflict("bin_full", "bin %s does not have room for %s more", b.Code, in.Qty.String())
	}
	if err := binAdd(ctx, tx, in.CompanyID, b, in.ItemID, in.LotID, in.State, in.Qty, in.Qty2); err != nil {
		return err
	}
	return assertBinned(ctx, tx, in.CompanyID, b.WarehouseID, in.ItemID, in.LotID, in.State)
}

// ReleaseFromBin removes stock from a bin because it is leaving the warehouse (shipment, issue to
// production, write-off). The caller posts the stock move itself. Call this before or in the same
// transaction as that move.
func ReleaseFromBin(ctx context.Context, tx pgx.Tx, in PlaceInput) error {
	if !in.Qty.IsPositive() {
		return apperr.Validation("bad_qty", "quantity must be greater than zero")
	}
	b, err := stockBin(ctx, tx, in.BinID)
	if err != nil {
		return err
	}
	return binAdd(ctx, tx, in.CompanyID, b, in.ItemID, in.LotID, in.State, in.Qty.Neg(), in.Qty2.Neg())
}

// BinContents lists what is in a bin.
func BinContents(ctx context.Context, tx pgx.Tx, binID uuid.UUID) ([]BinQty, error) {
	return queryBinQty(ctx, tx, `s.bin_id = $1`, binID)
}

// ItemLocations lists the bins that hold an item in a warehouse.
func ItemLocations(ctx context.Context, tx pgx.Tx, warehouseID, itemID uuid.UUID) ([]BinQty, error) {
	return queryBinQty(ctx, tx, `s.warehouse_id = $1 AND s.item_id = $2`, warehouseID, itemID)
}

func queryBinQty(ctx context.Context, tx pgx.Tx, where string, args ...any) ([]BinQty, error) {
	rows, err := tx.Query(ctx, `
		SELECT s.bin_id, b.code, s.item_id, s.lot_id, s.state, s.qty, s.qty2
		FROM wms.bin_stock s JOIN wms.bins b ON b.id = s.bin_id
		WHERE `+where+` AND s.qty > 0 ORDER BY b.pick_sequence, b.code, s.item_id, s.lot_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BinQty
	for rows.Next() {
		var q BinQty
		if err := rows.Scan(&q.BinID, &q.BinCode, &q.ItemID, &q.LotID, &q.State, &q.Qty, &q.Qty2); err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, rows.Err()
}

func nullUUID(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}

func nullStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
