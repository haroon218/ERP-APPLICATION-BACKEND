package wms

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// Kitting: the components of a kit are picked to a staging bin, then the manufacturing module
// assembles the kit there (consumes the components, produces the kit item). The kit item is put
// in the same staging bin.

// SourceKit is the source type of the pick tasks of a kit.
const SourceKit = "wms.kit"

// EventKitCompleted is published when a kit is assembled.
const EventKitCompleted = "wms.kit.completed"

// KitInput asks for the components of a kit to be picked.
type KitInput struct {
	CompanyID    uuid.UUID   `json:"-"`
	WarehouseID  uuid.UUID   `json:"warehouse_id"`
	KitItemID    uuid.UUID   `json:"kit_item_id"`
	Qty          dec.Decimal `json:"qty"`
	StagingBinID uuid.UUID   `json:"staging_bin_id"`
	// Components is the total quantity of each component for Qty kits (normally the recipe of the
	// kit item times Qty).
	Components []PickLine `json:"components"`
}

// Kit is a kit document.
type Kit struct {
	ID            uuid.UUID   `json:"id"`
	DocNo         string      `json:"doc_no"`
	WarehouseID   uuid.UUID   `json:"warehouse_id"`
	KitItemID     uuid.UUID   `json:"kit_item_id"`
	Qty           dec.Decimal `json:"qty"`
	StagingBinID  uuid.UUID   `json:"staging_bin_id"`
	Status        string      `json:"status"`
	AssemblyID    uuid.UUID   `json:"assembly_id"`
	AssemblyDocNo string      `json:"assembly_doc_no"`
}

// KitComponent is a quantity of one item and lot, with the bin it is in.
type KitComponent struct {
	ItemID uuid.UUID   `json:"item_id"`
	LotID  uuid.UUID   `json:"lot_id"`
	BinID  uuid.UUID   `json:"bin_id"` // uuid.Nil = in no bin
	Qty    dec.Decimal `json:"qty"`
	Qty2   dec.Decimal `json:"qty2"`
}

// KitOrder is what the kitting hook receives once every component is picked.
type KitOrder struct {
	CompanyID   uuid.UUID
	WarehouseID uuid.UUID
	Date        time.Time
	KitID       uuid.UUID
	KitDocNo    string
	KitItemID   uuid.UUID
	Qty         dec.Decimal
	Components  []KitComponent // what was picked
}

// KitResult is what the kitting hook posted.
type KitResult struct {
	AssemblyID uuid.UUID
	DocNo      string
	Consumed   []KitComponent // per item and lot, positive
	Produced   []KitComponent // stock outputs (not waste), positive
}

// Kitter assembles a kit in the stock ledger, in the caller's transaction.
type Kitter interface {
	AssembleKit(ctx context.Context, tx pgx.Tx, order KitOrder) (KitResult, error)
}

// MfgKitter assembles kits with the default recipe of the kit item (mfg.AssembleTx).
type MfgKitter struct{}

// AssembleKit implements Kitter. Every picked lot is passed with its picked quantity, so a
// component picked from several lots is consumed from those lots.
func (MfgKitter) AssembleKit(ctx context.Context, tx pgx.Tx, o KitOrder) (KitResult, error) {
	var lots []mfg.ComponentLot
	at := map[itemLot]int{}
	for _, c := range o.Components {
		if c.LotID == uuid.Nil || !c.Qty.IsPositive() {
			continue
		}
		k := itemLot{c.ItemID, c.LotID}
		if i, ok := at[k]; ok {
			lots[i].Qty = lots[i].Qty.Add(c.Qty)
			continue
		}
		at[k] = len(lots)
		lots = append(lots, mfg.ComponentLot{ItemID: c.ItemID, LotID: c.LotID, Qty: c.Qty})
	}
	res, err := mfg.AssembleTx(ctx, tx, mfg.AssembleInput{CompanyID: o.CompanyID, WarehouseID: o.WarehouseID, Date: o.Date, ItemID: o.KitItemID,
		Qty: o.Qty, ComponentLots: lots, Notes: "Kit " + o.KitDocNo})
	if err != nil {
		return KitResult{}, err
	}
	out := KitResult{AssemblyID: res.ID, DocNo: res.DocNo}
	for _, in := range res.Inputs {
		out.Consumed = append(out.Consumed, KitComponent{ItemID: in.ItemID, LotID: in.LotID, Qty: in.Qty, Qty2: in.Qty2})
	}
	for _, o := range res.Outputs {
		if !o.IsWaste && o.ItemID != uuid.Nil && o.Qty.IsPositive() {
			out.Produced = append(out.Produced, KitComponent{ItemID: o.ItemID, LotID: o.LotID, Qty: o.Qty, Qty2: o.Qty2})
		}
	}
	return out, nil
}

const kitCols = `id, doc_no, warehouse_id, kit_item_id, qty, coalesce(staging_bin_id, ` + zeroUUID + `), status, coalesce(assembly_id, ` + zeroUUID + `), coalesce(assembly_doc_no, '')`

func scanKit(row pgx.Row) (Kit, error) {
	var k Kit
	err := row.Scan(&k.ID, &k.DocNo, &k.WarehouseID, &k.KitItemID, &k.Qty, &k.StagingBinID, &k.Status, &k.AssemblyID, &k.AssemblyDocNo)
	if err == pgx.ErrNoRows {
		return k, apperr.NotFound("kit")
	}
	return k, err
}

// CreateKitPicks records a kit and creates pick tasks for its components. A kit whose components
// are not all in stock is refused.
func (s *Service) CreateKitPicks(ctx context.Context, in KitInput) (Kit, PickPlan, error) {
	var kit Kit
	var plan PickPlan
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		if !in.Qty.IsPositive() || len(in.Components) == 0 {
			return apperr.Validation("bad_kit", "a kit needs a quantity and components")
		}
		docNo, err := numbering.Next(ctx, tx, in.CompanyID, "wms.kit", "KIT")
		if err != nil {
			return err
		}
		kit = Kit{ID: ids.New(), DocNo: docNo, WarehouseID: in.WarehouseID, KitItemID: in.KitItemID, Qty: in.Qty, StagingBinID: in.StagingBinID, Status: "picking"}
		if _, err := tx.Exec(ctx, `
			INSERT INTO wms.kits (id, tenant_id, company_id, warehouse_id, doc_no, kit_item_id, qty, staging_bin_id, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			kit.ID, id.TenantID, in.CompanyID, in.WarehouseID, docNo, in.KitItemID, in.Qty, nullUUID(in.StagingBinID), nullUUID(id.UserID)); err != nil {
			return err
		}
		plan, err = CreatePicksTx(ctx, tx, PickRequest{CompanyID: in.CompanyID, WarehouseID: in.WarehouseID, Strategy: PickSingle, StagingBinID: in.StagingBinID,
			Priority: 50, Orders: []PickOrder{{SourceType: SourceKit, SourceID: kit.ID, Lines: in.Components}}})
		if err != nil {
			return err
		}
		if len(plan.Shortages) > 0 {
			return apperr.Conflict("kit_components_short", "%d component(s) of this kit are not in stock", len(plan.Shortages))
		}
		return record(ctx, tx, "wms.kit", kit.ID, audit.ActionCreate, map[string]any{"kit": kit, "components": in.Components}, "")
	})
	return kit, plan, err
}

// GetKit loads a kit.
func (s *Service) GetKit(ctx context.Context, kitID uuid.UUID) (Kit, error) {
	var k Kit
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		k, err = scanKit(tx.QueryRow(ctx, `SELECT `+kitCols+` FROM wms.kits WHERE id = $1`, kitID))
		return err
	})
	return k, err
}

type itemLot struct{ item, lot uuid.UUID }

// CompleteKit assembles a kit whose components are all picked, in one transaction:
//
//  1. the picked components leave their staging bin;
//  2. the kitting hook consumes the components and produces the kit item in the stock ledger
//     (a component consumed beyond what was picked is released from bins by the bin sync hook);
//  3. picked stock the assembly did not use goes back into the staging bin;
//  4. the kit item is put in the staging bin of the kit.
func (s *Service) CompleteKit(ctx context.Context, kitter Kitter, kitID uuid.UUID, date time.Time) (Kit, error) {
	var kit Kit
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if kitter == nil {
			return apperr.Conflict("kitting_not_configured", "no kitting hook is registered")
		}
		var companyID uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT company_id FROM wms.kits WHERE id = $1`, kitID).Scan(&companyID); err != nil {
			if err == pgx.ErrNoRows {
				return apperr.NotFound("kit")
			}
			return err
		}
		k, err := scanKit(tx.QueryRow(ctx, `SELECT `+kitCols+` FROM wms.kits WHERE id = $1 FOR UPDATE`, kitID))
		if err != nil {
			return err
		}
		if k.Status != "picking" {
			return apperr.Conflict("kit_done", "this kit is already %s", k.Status)
		}
		tasks, err := tasksWhere(ctx, tx, `t.source_type = $1 AND t.source_id = $2 AND t.task_type = 'pick' AND t.status <> 'cancelled'`, SourceKit, kitID)
		if err != nil {
			return err
		}
		if len(tasks) == 0 {
			return apperr.Conflict("kit_not_picked", "this kit has no pick tasks")
		}
		order := KitOrder{CompanyID: companyID, WarehouseID: k.WarehouseID, Date: date, KitID: kitID, KitDocNo: k.DocNo, KitItemID: k.KitItemID, Qty: k.Qty}
		items := []uuid.UUID{k.KitItemID}
		for _, t := range tasks {
			if t.Status != "done" {
				return apperr.Conflict("kit_not_picked", "the components of this kit are not all picked")
			}
			items = append(items, t.ItemID)
		}
		// The staging bins are emptied before the assembly posts: lock the ledger first.
		if err := lockPools(ctx, tx, companyID, items); err != nil {
			return err
		}
		released := map[itemLot]dec.Decimal{}
		releasedBin := map[itemLot]uuid.UUID{}
		for _, t := range tasks {
			order.Components = append(order.Components, KitComponent{ItemID: t.ItemID, LotID: t.LotID, BinID: t.ToBinID, Qty: t.QtyDone, Qty2: t.Qty2})
			if t.ToBinID != uuid.Nil {
				if err := ReleaseFromBin(ctx, tx, PlaceInput{CompanyID: companyID, BinID: t.ToBinID, ItemID: t.ItemID, LotID: t.LotID, Qty: t.QtyDone, Qty2: t.Qty2}); err != nil {
					return err
				}
				key := itemLot{t.ItemID, t.LotID}
				released[key] = released[key].Add(t.QtyDone)
				releasedBin[key] = t.ToBinID
			}
		}
		res, err := kitter.AssembleKit(ctx, tx, order)
		if err != nil {
			return err
		}
		for _, c := range res.Consumed {
			key := itemLot{c.ItemID, c.LotID}
			if r, ok := released[key]; ok {
				released[key] = r.Sub(c.Qty)
			}
		}
		for key, left := range released {
			if left.IsPositive() { // picked but not used: it is still at the staging bin
				if err := ReceiveIntoBin(ctx, tx, PlaceInput{CompanyID: companyID, BinID: releasedBin[key], ItemID: key.item, LotID: key.lot, Qty: left}); err != nil {
					return err
				}
			}
		}
		if k.StagingBinID != uuid.Nil {
			for _, p := range res.Produced {
				if err := ReceiveIntoBin(ctx, tx, PlaceInput{CompanyID: companyID, BinID: k.StagingBinID, ItemID: p.ItemID, LotID: p.LotID, Qty: p.Qty, Qty2: p.Qty2}); err != nil {
					return err
				}
			}
		}
		if _, err := tx.Exec(ctx, `
			UPDATE wms.kits SET status = 'done', assembly_id = $2, assembly_doc_no = $3, done_at = now(), updated_at = now(), version = version + 1 WHERE id = $1`,
			kitID, nullUUID(res.AssemblyID), nullStr(res.DocNo)); err != nil {
			return err
		}
		k.Status, k.AssemblyID, k.AssemblyDocNo = "done", res.AssemblyID, res.DocNo
		kit = k
		return record(ctx, tx, "wms.kit", kitID, audit.ActionPost, map[string]any{"kit": k, "consumed": res.Consumed, "produced": res.Produced}, EventKitCompleted)
	})
	return kit, err
}
