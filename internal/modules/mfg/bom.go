// Package mfg covers recipes (BOMs), the transformation engine behind Quick Assembly, unpack,
// break bulk, grading, mixing and repacking, lot genealogy, product costing, and full
// manufacturing (work centers, routings, work orders, MRP, subcontracting).
package mfg

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// SourceType is the source_type written on stock moves and journals of this module.
const SourceType = "mfg.transformation"

// Service exposes manufacturing use cases; each runs in one transaction.
type Service struct {
	Pool *pgxpool.Pool
}

// BomLineInput is one component of a recipe.
type BomLineInput struct {
	ItemID uuid.UUID   `json:"item_id"`
	Qty    dec.Decimal `json:"qty"`
	// Uom is a unit code. It may be the component's base unit, an alternate unit, or the secondary
	// unit of a dual-unit component (e.g. "pcs" for rings stocked in grams). Empty = base unit.
	Uom            string      `json:"uom"`
	ScrapPct       dec.Decimal `json:"scrap_pct"`
	IsPacking      bool        `json:"is_packing"`
	NotInNetWeight bool        `json:"not_in_net_weight"`
	Qty2           dec.Decimal `json:"qty2"`
}

// BomChargeInput is a cost added per unit made (labor, packing fee, overhead, other).
type BomChargeInput struct {
	Type          string      `json:"type"`
	Description   string      `json:"description"`
	AmountPerUnit dec.Decimal `json:"amount_per_unit"`
	CreditRole    string      `json:"credit_role"` // default wages_payable
}

// BomInput creates a new version of an item's recipe and makes it the default.
type BomInput struct {
	CompanyID uuid.UUID        `json:"-"`
	ItemID    uuid.UUID        `json:"item_id"`
	Kind      string           `json:"kind"` // assembly (default), virtual, disassembly, recipe
	OutputQty dec.Decimal      `json:"output_qty"`
	RoutingID uuid.UUID        `json:"routing_id"`
	Notes     string           `json:"notes"`
	Lines     []BomLineInput   `json:"lines"`
	Charges   []BomChargeInput `json:"charges"`
}

// Bom is a stored recipe.
type Bom struct {
	ID        uuid.UUID   `json:"id"`
	ItemID    uuid.UUID   `json:"item_id"`
	ItemCode  string      `json:"item_code"`
	ItemName  string      `json:"item_name"`
	Code      string      `json:"code"`
	Version   int         `json:"version"`
	Kind      string      `json:"kind"`
	OutputQty dec.Decimal `json:"output_qty"`
	RoutingID uuid.UUID   `json:"routing_id"`
	// IsDefault marks the current version, the one Quick Assembly uses.
	IsDefault bool        `json:"is_default"`
	IsActive  bool        `json:"is_active"`
	Lines     []BomLine   `json:"lines"`
	Charges   []BomCharge `json:"charges"`
}

// BomLine is a stored recipe line.
type BomLine struct {
	ItemID         uuid.UUID   `json:"item_id"`
	ItemCode       string      `json:"item_code"`
	ItemName       string      `json:"item_name"`
	Qty            dec.Decimal `json:"qty"`
	UomID          uuid.UUID   `json:"uom_id"`
	UomCode        string      `json:"uom"`
	ScrapPct       dec.Decimal `json:"scrap_pct"`
	IsPacking      bool        `json:"is_packing"`
	InNetWeight    bool        `json:"count_in_net_weight"`
	StandardSecond dec.Decimal `json:"qty2"`
}

// BomCharge is a stored recipe charge.
type BomCharge struct {
	Type          string      `json:"type"`
	Description   string      `json:"description"`
	AmountPerUnit dec.Decimal `json:"amount_per_unit"`
	CreditRole    string      `json:"credit_role"`
}

var chargeTypes = map[string]bool{"labor": true, "packing": true, "overhead": true, "other": true}

// CreateBom stores a new recipe version for an item. The previous default version is kept for
// history and stops being the default.
func (s *Service) CreateBom(ctx context.Context, in BomInput) (Bom, error) {
	var out Bom
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		if in.Kind == "" {
			in.Kind = "assembly"
		}
		switch in.Kind {
		case "assembly", "virtual", "disassembly", "recipe":
		default:
			return apperr.Validation("bad_bom_kind", "unknown recipe kind %q", in.Kind)
		}
		if len(in.Lines) == 0 {
			return apperr.Validation("no_lines", "a recipe needs at least one component")
		}
		if !in.OutputQty.IsPositive() {
			in.OutputQty = dec.I(1)
		}
		item, err := inventory.GetItem(ctx, tx, in.ItemID)
		if err != nil {
			return err
		}
		if in.Kind == "virtual" && item.Stocked() {
			return apperr.Validation("virtual_needs_combo", "a virtual recipe belongs to a combo item that holds no stock of its own; %s holds stock", item.Name)
		}
		if in.Kind != "virtual" && !item.Stocked() {
			return apperr.Validation("not_stocked", "item %s does not hold stock, so it cannot be assembled", item.Name)
		}
		var version int
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(version), 0) + 1 FROM mfg.boms WHERE company_id = $1 AND item_id = $2`, in.CompanyID, in.ItemID).Scan(&version); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE mfg.boms SET is_default = false, updated_at = now() WHERE company_id = $1 AND item_id = $2 AND is_default`, in.CompanyID, in.ItemID); err != nil {
			return err
		}
		bomID := ids.New()
		code := fmt.Sprintf("BOM-%s-v%d", item.Code, version)
		if _, err := tx.Exec(ctx, `
			INSERT INTO mfg.boms (id, tenant_id, company_id, item_id, code, version, kind, output_qty, output_uom_id, routing_id, notes, created_by, updated_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $12)`,
			bomID, id.TenantID, in.CompanyID, in.ItemID, code, version, in.Kind, in.OutputQty, item.BaseUomID, nullUUID(in.RoutingID), nullStr(in.Notes), nullUUID(id.UserID)); err != nil {
			return fmt.Errorf("mfg: insert bom: %w", err)
		}
		for i, l := range in.Lines {
			if l.ItemID == in.ItemID {
				return apperr.Validation("bom_cycle", "a recipe cannot contain its own product")
			}
			if !l.Qty.IsPositive() {
				return apperr.Validation("bad_qty", "component quantities must be greater than zero")
			}
			comp, err := inventory.GetItem(ctx, tx, l.ItemID)
			if err != nil {
				return err
			}
			if !comp.Stocked() {
				return apperr.Validation("not_stocked", "component %s does not hold stock", comp.Name)
			}
			uomID := comp.BaseUomID
			if l.Uom != "" {
				if uomID, err = inventory.UomID(ctx, tx, l.Uom); err != nil {
					return err
				}
			}
			// Fail now, not at assembly time, when the unit cannot be converted for this component.
			avg := comp.StdQty2PerQty
			if comp.Dual() && !avg.IsPositive() {
				avg = dec.I(1)
			}
			if _, err := inventory.ToBase(ctx, tx, comp, avg, l.Qty, uomID); err != nil {
				return err
			}
			var q2 *dec.Decimal
			if l.Qty2.IsPositive() {
				q2 = &l.Qty2
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO mfg.bom_lines (id, tenant_id, bom_id, line_no, component_item_id, qty, uom_id, qty2, scrap_pct, is_packing, count_in_net_weight)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
				ids.New(), id.TenantID, bomID, i+1, l.ItemID, l.Qty, uomID, q2, l.ScrapPct, l.IsPacking, !l.NotInNetWeight && !l.IsPacking); err != nil {
				return fmt.Errorf("mfg: insert bom line: %w", err)
			}
		}
		for _, c := range in.Charges {
			if c.Type == "" {
				c.Type = "labor"
			}
			if !chargeTypes[c.Type] {
				return apperr.Validation("bad_charge_type", "unknown charge type %q", c.Type)
			}
			if c.AmountPerUnit.IsNegative() {
				return apperr.Validation("bad_amount", "charges cannot be negative")
			}
			if c.CreditRole == "" {
				c.CreditRole = "wages_payable"
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO mfg.bom_charges (id, tenant_id, bom_id, charge_type, description, amount_per_unit, credit_role)
				VALUES ($1, $2, $3, $4, $5, $6, $7)`,
				ids.New(), id.TenantID, bomID, c.Type, nullStr(c.Description), dec.Money(c.AmountPerUnit), c.CreditRole); err != nil {
				return err
			}
		}
		if in.Kind != "virtual" {
			if _, err := tx.Exec(ctx, `UPDATE inventory.items SET is_manufactured = true, updated_at = now() WHERE id = $1 AND NOT is_manufactured`, in.ItemID); err != nil {
				return err
			}
		}
		if out, err = loadBom(ctx, tx, bomID); err != nil {
			return err
		}
		return record(ctx, tx, "mfg.bom", bomID, audit.ActionCreate, nil, out, "mfg.bom.created")
	})
	return out, err
}

// record writes the audit row and, when event is set, the outbox event of a change, inside the
// business transaction so both commit or roll back with it.
func record(ctx context.Context, tx pgx.Tx, entity string, entityID uuid.UUID, action string, before, after any, event string) error {
	if err := audit.Write(ctx, tx, entity, entityID, action, before, after); err != nil {
		return err
	}
	if event == "" {
		return nil
	}
	return events.Emit(ctx, tx, event, entity, entityID, after)
}

// GetBom returns a recipe by id.
func (s *Service) GetBom(ctx context.Context, bomID uuid.UUID) (Bom, error) {
	var out Bom
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = loadBom(ctx, tx, bomID)
		return err
	})
	return out, err
}

// DefaultBom returns the default recipe of an item.
func (s *Service) DefaultBom(ctx context.Context, companyID, itemID uuid.UUID) (Bom, error) {
	var out Bom
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = defaultBom(ctx, tx, companyID, itemID)
		return err
	})
	return out, err
}

func defaultBom(ctx context.Context, tx pgx.Tx, companyID, itemID uuid.UUID) (Bom, error) {
	var bomID uuid.UUID
	err := tx.QueryRow(ctx, `SELECT id FROM mfg.boms WHERE company_id = $1 AND item_id = $2 AND is_default AND is_active`, companyID, itemID).Scan(&bomID)
	if err == pgx.ErrNoRows {
		return Bom{}, apperr.Validation("no_recipe", "this product has no recipe yet")
	}
	if err != nil {
		return Bom{}, err
	}
	return loadBom(ctx, tx, bomID)
}

// bomCols are the header columns scanned by scanBom; the query must join inventory.items i.
const bomCols = `b.id, b.item_id, i.code, i.name, b.code, b.version, b.kind, b.output_qty, b.routing_id, b.is_default, b.is_active`

func scanBom(row pgx.Row) (Bom, error) {
	var b Bom
	var routing *uuid.UUID
	err := row.Scan(&b.ID, &b.ItemID, &b.ItemCode, &b.ItemName, &b.Code, &b.Version, &b.Kind, &b.OutputQty, &routing, &b.IsDefault, &b.IsActive)
	if routing != nil {
		b.RoutingID = *routing
	}
	return b, err
}

func loadBom(ctx context.Context, tx pgx.Tx, bomID uuid.UUID) (Bom, error) {
	b, err := scanBom(tx.QueryRow(ctx, `SELECT `+bomCols+` FROM mfg.boms b JOIN inventory.items i ON i.id = b.item_id WHERE b.id = $1`, bomID))
	if err == pgx.ErrNoRows {
		return b, apperr.NotFound("recipe")
	}
	if err != nil {
		return b, err
	}
	boms := []Bom{b}
	if err := fillBoms(ctx, tx, boms); err != nil {
		return b, err
	}
	return boms[0], nil
}

// fillBoms loads the lines and charges of several recipes with one query each.
func fillBoms(ctx context.Context, tx pgx.Tx, boms []Bom) error {
	if len(boms) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, len(boms))
	at := make(map[uuid.UUID]int, len(boms))
	for i, b := range boms {
		ids[i], at[b.ID] = b.ID, i
		boms[i].Lines, boms[i].Charges = []BomLine{}, []BomCharge{}
	}
	rows, err := tx.Query(ctx, `
		SELECT l.bom_id, l.component_item_id, i.code, i.name, l.qty, l.uom_id, u.code, l.scrap_pct, l.is_packing, l.count_in_net_weight, coalesce(l.qty2, 0)
		FROM mfg.bom_lines l JOIN inventory.uoms u ON u.id = l.uom_id JOIN inventory.items i ON i.id = l.component_item_id
		WHERE l.bom_id = ANY($1) ORDER BY l.bom_id, l.line_no`, ids)
	if err != nil {
		return err
	}
	for rows.Next() {
		var bomID uuid.UUID
		var l BomLine
		if err := rows.Scan(&bomID, &l.ItemID, &l.ItemCode, &l.ItemName, &l.Qty, &l.UomID, &l.UomCode, &l.ScrapPct, &l.IsPacking, &l.InNetWeight, &l.StandardSecond); err != nil {
			rows.Close()
			return err
		}
		boms[at[bomID]].Lines = append(boms[at[bomID]].Lines, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	rows, err = tx.Query(ctx, `
		SELECT bom_id, charge_type, coalesce(description, ''), amount_per_unit, credit_role FROM mfg.bom_charges
		WHERE bom_id = ANY($1) ORDER BY bom_id, charge_type, id`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var bomID uuid.UUID
		var c BomCharge
		if err := rows.Scan(&bomID, &c.Type, &c.Description, &c.AmountPerUnit, &c.CreditRole); err != nil {
			return err
		}
		boms[at[bomID]].Charges = append(boms[at[bomID]].Charges, c)
	}
	return rows.Err()
}

// Component is one item a virtual combo deducts when it is sold, in the component's base unit.
type Component struct {
	ItemID uuid.UUID
	Qty    dec.Decimal
}

// ComboComponents returns what one unit of a virtual combo is made of. The second result is false
// when the item has no virtual recipe. The sales module calls this through a function value.
func ComboComponents(ctx context.Context, tx pgx.Tx, itemID uuid.UUID) ([]Component, bool, error) {
	var bomID uuid.UUID
	var outQty dec.Decimal
	err := tx.QueryRow(ctx, `SELECT id, output_qty FROM mfg.boms WHERE item_id = $1 AND kind = 'virtual' AND is_default AND is_active`, itemID).Scan(&bomID, &outQty)
	if err == pgx.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	b, err := loadBom(ctx, tx, bomID)
	if err != nil {
		return nil, false, err
	}
	out := make([]Component, 0, len(b.Lines))
	for _, l := range b.Lines {
		comp, err := inventory.GetItem(ctx, tx, l.ItemID)
		if err != nil {
			return nil, false, err
		}
		c, err := inventory.ToBase(ctx, tx, comp, comp.StdQty2PerQty, l.Qty, l.UomID)
		if err != nil {
			return nil, false, err
		}
		out = append(out, Component{ItemID: l.ItemID, Qty: dec.Qty(dec.Div(c.Qty, outQty))})
	}
	return out, true, nil
}

// ComboAvailable returns how many units of a virtual combo can be sold from a warehouse:
// the minimum over its components of stock on hand divided by the quantity needed.
func ComboAvailable(ctx context.Context, tx pgx.Tx, companyID, itemID, warehouseID uuid.UUID) (dec.Decimal, error) {
	comps, ok, err := ComboComponents(ctx, tx, itemID)
	if err != nil || !ok {
		return dec.Zero, err
	}
	var min *dec.Decimal
	for _, c := range comps {
		have, err := inventory.OnHand(ctx, tx, companyID, c.ItemID, warehouseID, inventory.StateAvailable)
		if err != nil {
			return dec.Zero, err
		}
		n := have.Div(c.Qty).Floor()
		if min == nil || n.LessThan(*min) {
			min = &n
		}
	}
	if min == nil {
		return dec.Zero, nil
	}
	return *min, nil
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

func dateOrToday(d time.Time) time.Time {
	if d.IsZero() {
		n := time.Now().UTC()
		return time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, time.UTC)
	}
	return d
}
