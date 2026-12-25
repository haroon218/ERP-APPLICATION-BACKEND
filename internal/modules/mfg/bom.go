// Package mfg covers recipes (BOMs), the transformation engine behind Quick Assembly, unpack,
// break bulk, grading, mixing and repacking, lot genealogy, product costing, and full
// manufacturing (work centers, routings, work orders, MRP, subcontracting).
package mfg

import (
	"context"
	"fmt"
	"slices"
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
	// SubstituteOfLine makes this line a substitute of another line of the same recipe (1-based
	// line number in Lines). A substitute is used only when the primary is short, at its own cost;
	// its Qty is what replaces the primary line's full quantity (ADR-0015).
	SubstituteOfLine int `json:"substitute_of_line"`
	// IsByproduct marks an output of a disassembly recipe as a by-product: it is valued by the
	// recipe's byproduct_method and the main outputs share what is left.
	IsByproduct bool `json:"is_byproduct"`
	// ByproductValue is the fixed value per unit of a by-product (byproduct_method "manual").
	ByproductValue dec.Decimal `json:"byproduct_value"`
	// PotencyPct is the strength the quantity is quoted at (process formulas, ADR-0055). A batch takes
	// qty × PotencyPct ÷ the strength of the lot it uses. Zero: the quantity is taken as it is.
	PotencyPct dec.Decimal `json:"potency_pct"`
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
	// ValidFrom and ValidTo bound the document dates this version is used for (inclusive; nil =
	// open). When a new version starts on a date, the previous default version ends the day before.
	ValidFrom *time.Time `json:"valid_from"`
	ValidTo   *time.Time `json:"valid_to"`
	// ByproductMethod is how a recipe values its by-products: none (they take no cost; default),
	// net_realisable (their sale price), manual (the fixed value on the line) or, on a making recipe
	// only, share (co-products: they share the cost with the product by sales value, ADR-0055).
	ByproductMethod string `json:"byproduct_method"`
	// QCRequired receives the output of work orders made from this recipe into stock state "qc".
	QCRequired bool `json:"qc_required"`
}

// By-product costing methods of a disassembly recipe (ADR-0015).
const (
	ByproductNone   = "none"
	ByproductNRV    = "net_realisable"
	ByproductManual = "manual"
	ByproductShare  = "share"
)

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
	IsDefault bool `json:"is_default"`
	IsActive  bool `json:"is_active"`
	// Lines are the primary lines. Substitutes are used only when their primary is short.
	Lines       []BomLine `json:"lines"`
	Substitutes []BomLine `json:"substitutes"`
	// Byproducts are what also comes out of a batch of a making recipe (ADR-0055). The by-products of
	// a disassembly recipe stay in Lines: everything it lists is an output.
	Byproducts      []BomLine   `json:"byproducts"`
	Charges         []BomCharge `json:"charges"`
	ValidFrom       *time.Time  `json:"valid_from"`
	ValidTo         *time.Time  `json:"valid_to"`
	ByproductMethod string      `json:"byproduct_method"`
	QCRequired      bool        `json:"qc_required"`
}

// substitutesOf returns the substitute lines of a primary line, in line order.
func (b Bom) substitutesOf(lineID uuid.UUID) []BomLine {
	var out []BomLine
	for _, l := range b.Substitutes {
		if l.SubstituteOf == lineID {
			out = append(out, l)
		}
	}
	return out
}

// BomLine is a stored recipe line.
type BomLine struct {
	ID             uuid.UUID   `json:"id"`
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
	SubstituteOf   uuid.UUID   `json:"substitute_of"`
	IsByproduct    bool        `json:"is_byproduct"`
	ByproductValue dec.Decimal `json:"byproduct_value"`
	PotencyPct     dec.Decimal `json:"potency_pct"`
}

// BomCharge is a stored recipe charge.
type BomCharge struct {
	Type          string      `json:"type"`
	Description   string      `json:"description"`
	AmountPerUnit dec.Decimal `json:"amount_per_unit"`
	CreditRole    string      `json:"credit_role"`
}

var chargeTypes = map[string]bool{"labor": true, "packing": true, "overhead": true, "other": true}

// CreateBom stores a new recipe version for an item. The previous default version of the same
// class (making recipes, or disassembly recipes) is kept for history and stops being the default;
// when the new version has a start date, the previous one ends the day before.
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
		if in.ByproductMethod == "" {
			in.ByproductMethod = ByproductNone
		}
		switch in.ByproductMethod {
		case ByproductNone, ByproductNRV, ByproductManual:
		case ByproductShare:
			if in.Kind != "assembly" {
				return apperr.Validation("bad_byproduct_method", "only a making recipe has co-products that share the cost")
			}
		default:
			return apperr.Validation("bad_byproduct_method", "unknown by-product method %q", in.ByproductMethod)
		}
		if in.ValidFrom != nil && in.ValidTo != nil && in.ValidTo.Before(*in.ValidFrom) {
			return apperr.Validation("bad_validity", "a recipe cannot end before it starts")
		}
		item, err := inventory.GetItem(ctx, tx, in.ItemID)
		if err != nil {
			return err
		}
		switch {
		case in.Kind == "virtual" && item.Stocked():
			return apperr.Validation("virtual_needs_combo", "a virtual recipe belongs to a combo item that holds no stock of its own; %s holds stock", item.Name)
		case in.Kind == "recipe" && !item.Stocked() && item.ItemType != "combo":
			// A menu item sold in recipe mode goes through the sales combo path (ADR-0015).
			return apperr.Validation("recipe_needs_combo", "a menu item made to order must be a combo item; %s is a %s", item.Name, item.ItemType)
		case in.Kind != "virtual" && in.Kind != "recipe" && !item.Stocked():
			return apperr.Validation("not_stocked", "item %s does not hold stock, so it cannot be assembled", item.Name)
		}
		// Validate substitutes and by-products before anything is written.
		mains := 0
		for i, l := range in.Lines {
			if l.SubstituteOfLine != 0 {
				if in.Kind == "virtual" || in.Kind == "disassembly" {
					return apperr.Validation("substitute_not_supported", "a %s recipe cannot have substitutes", in.Kind)
				}
				p := l.SubstituteOfLine - 1
				if p < 0 || p >= len(in.Lines) || p == i || in.Lines[p].SubstituteOfLine != 0 {
					return apperr.Validation("bad_substitute", "line %d: a substitute must point at a primary line of the same recipe", i+1)
				}
				if in.Lines[p].ItemID == l.ItemID {
					return apperr.Validation("bad_substitute", "line %d: a substitute must be another item", i+1)
				}
			}
			if l.IsByproduct {
				if in.Kind != "disassembly" && in.Kind != "assembly" {
					return apperr.Validation("byproduct_not_supported", "a %s recipe cannot have by-products", in.Kind)
				}
				if l.SubstituteOfLine != 0 || l.PotencyPct.IsPositive() {
					return apperr.Validation("bad_byproduct", "line %d: a by-product is not a substitute and has no strength", i+1)
				}
				if l.ByproductValue.IsNegative() {
					return apperr.Validation("bad_amount", "a by-product value cannot be negative")
				}
			} else if l.SubstituteOfLine == 0 {
				mains++
			}
			if l.PotencyPct.IsNegative() || l.PotencyPct.GreaterThan(dec.I(100)) {
				return apperr.Validation("bad_potency", "line %d: a strength is between 0 and 100 percent", i+1)
			}
		}
		if mains == 0 {
			return apperr.Validation("no_lines", "a recipe needs at least one main line")
		}
		var version int
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(version), 0) + 1 FROM mfg.boms WHERE company_id = $1 AND item_id = $2`, in.CompanyID, in.ItemID).Scan(&version); err != nil {
			return err
		}
		disassembly := in.Kind == "disassembly"
		if in.ValidFrom != nil {
			if _, err := tx.Exec(ctx, `
				UPDATE mfg.boms SET valid_to = $4::date - 1, updated_at = now()
				WHERE company_id = $1 AND item_id = $2 AND is_default AND is_active AND (kind = 'disassembly') = $3
				  AND valid_to IS NULL AND (valid_from IS NULL OR valid_from < $4::date)`,
				in.CompanyID, in.ItemID, disassembly, *in.ValidFrom); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE mfg.boms SET is_default = false, updated_at = now() WHERE company_id = $1 AND item_id = $2 AND is_default AND (kind = 'disassembly') = $3`,
			in.CompanyID, in.ItemID, disassembly); err != nil {
			return err
		}
		bomID := ids.New()
		code := fmt.Sprintf("BOM-%s-v%d", item.Code, version)
		if _, err := tx.Exec(ctx, `
			INSERT INTO mfg.boms (id, tenant_id, company_id, item_id, code, version, kind, output_qty, output_uom_id, routing_id, notes, created_by, updated_by,
				valid_from, valid_to, byproduct_method, qc_required)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $12, $13, $14, $15, $16)`,
			bomID, id.TenantID, in.CompanyID, in.ItemID, code, version, in.Kind, in.OutputQty, item.BaseUomID, nullUUID(in.RoutingID), nullStr(in.Notes), nullUUID(id.UserID),
			in.ValidFrom, in.ValidTo, in.ByproductMethod, in.QCRequired); err != nil {
			return fmt.Errorf("mfg: insert bom: %w", err)
		}
		dishes := false // a dish inside this dish
		lineIDs := make([]uuid.UUID, len(in.Lines))
		for i := range lineIDs {
			lineIDs[i] = ids.New()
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
			dish := comp.ItemType == "combo" && (in.Kind == "virtual" || in.Kind == "recipe")
			if !comp.Stocked() && !dish {
				return apperr.Validation("not_stocked", "component %s does not hold stock", comp.Name)
			}
			dishes = dishes || dish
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
			var subOf *uuid.UUID
			if l.SubstituteOfLine != 0 {
				subOf = &lineIDs[l.SubstituteOfLine-1]
			}
			var bpValue *dec.Decimal
			if l.IsByproduct && in.ByproductMethod == ByproductManual {
				v := dec.Money(l.ByproductValue)
				bpValue = &v
			}
			var potency *dec.Decimal
			if l.PotencyPct.IsPositive() {
				potency = &l.PotencyPct
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO mfg.bom_lines (id, tenant_id, bom_id, line_no, component_item_id, qty, uom_id, qty2, scrap_pct, is_packing, count_in_net_weight,
					substitute_of, is_byproduct, byproduct_value, potency_pct)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)`,
				lineIDs[i], id.TenantID, bomID, i+1, l.ItemID, l.Qty, uomID, q2, l.ScrapPct, l.IsPacking, !l.NotInNetWeight && !l.IsPacking,
				subOf, l.IsByproduct, bpValue, potency); err != nil {
				return fmt.Errorf("mfg: insert bom line: %w", err)
			}
		}
		if dishes {
			on := time.Time{}
			if in.ValidFrom != nil {
				on = *in.ValidFrom
			}
			// Fail now, not at the till: a dish inside this one has no recipe, or contains this one.
			if _, _, err := ComboComponentsOn(ctx, tx, in.ItemID, dateOrToday(on)); err != nil {
				return err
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
		// A disassembly recipe takes the item apart; only a recipe that makes stock marks it made.
		if item.Stocked() && in.Kind != "disassembly" {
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

// BomOn returns the making recipe of an item valid on a date (see bomOn).
func (s *Service) BomOn(ctx context.Context, companyID, itemID uuid.UUID, date time.Time) (Bom, error) {
	var out Bom
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = bomOn(ctx, tx, companyID, itemID, dateOrToday(date), false)
		return err
	})
	return out, err
}

// defaultBom returns the default making recipe (not a disassembly recipe) of an item.
func defaultBom(ctx context.Context, tx pgx.Tx, companyID, itemID uuid.UUID) (Bom, error) {
	var bomID uuid.UUID
	err := tx.QueryRow(ctx, `SELECT id FROM mfg.boms WHERE company_id = $1 AND item_id = $2 AND is_default AND is_active AND kind <> 'disassembly'`, companyID, itemID).Scan(&bomID)
	if err == pgx.ErrNoRows {
		return Bom{}, apperr.Validation("no_recipe", "this product has no recipe yet")
	}
	if err != nil {
		return Bom{}, err
	}
	return loadBom(ctx, tx, bomID)
}

// bomOn returns the recipe of an item that is valid on a document date: the default version when
// its dates cover the date, otherwise the newest active version whose dates do (ADR-0015).
// disassembly selects the disassembly recipes instead of the making ones.
func bomOn(ctx context.Context, tx pgx.Tx, companyID, itemID uuid.UUID, date time.Time, disassembly bool) (Bom, error) {
	var bomID uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT id FROM mfg.boms
		WHERE company_id = $1 AND item_id = $2 AND is_active AND (kind = 'disassembly') = $3
		  AND (valid_from IS NULL OR valid_from <= $4::date) AND (valid_to IS NULL OR valid_to >= $4::date)
		ORDER BY is_default DESC, version DESC LIMIT 1`, companyID, itemID, disassembly, date).Scan(&bomID)
	if err == pgx.ErrNoRows {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM mfg.boms WHERE company_id = $1 AND item_id = $2 AND is_active AND (kind = 'disassembly') = $3)`,
			companyID, itemID, disassembly).Scan(&exists); err != nil {
			return Bom{}, err
		}
		if exists {
			return Bom{}, apperr.Validation("no_recipe_on_date", "no version of this recipe is valid on %s", date.Format("2006-01-02"))
		}
		if disassembly {
			return Bom{}, apperr.Validation("no_recipe", "this item has no disassembly recipe yet")
		}
		return Bom{}, apperr.Validation("no_recipe", "this product has no recipe yet")
	}
	if err != nil {
		return Bom{}, err
	}
	return loadBom(ctx, tx, bomID)
}

// bomCols are the header columns scanned by scanBom; the query must join inventory.items i.
const bomCols = `b.id, b.item_id, i.code, i.name, b.code, b.version, b.kind, b.output_qty, b.routing_id, b.is_default, b.is_active,
	b.valid_from, b.valid_to, b.byproduct_method, b.qc_required`

func scanBom(row pgx.Row) (Bom, error) {
	var b Bom
	var routing *uuid.UUID
	err := row.Scan(&b.ID, &b.ItemID, &b.ItemCode, &b.ItemName, &b.Code, &b.Version, &b.Kind, &b.OutputQty, &routing, &b.IsDefault, &b.IsActive,
		&b.ValidFrom, &b.ValidTo, &b.ByproductMethod, &b.QCRequired)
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
		boms[i].Lines, boms[i].Substitutes, boms[i].Byproducts, boms[i].Charges = []BomLine{}, []BomLine{}, []BomLine{}, []BomCharge{}
	}
	rows, err := tx.Query(ctx, `
		SELECT l.bom_id, l.id, l.component_item_id, i.code, i.name, l.qty, l.uom_id, u.code, l.scrap_pct, l.is_packing, l.count_in_net_weight, coalesce(l.qty2, 0),
			coalesce(l.substitute_of, '00000000-0000-0000-0000-000000000000'::uuid), l.is_byproduct, coalesce(l.byproduct_value, 0), coalesce(l.potency_pct, 0)
		FROM mfg.bom_lines l JOIN inventory.uoms u ON u.id = l.uom_id JOIN inventory.items i ON i.id = l.component_item_id
		WHERE l.bom_id = ANY($1) ORDER BY l.bom_id, l.line_no`, ids)
	if err != nil {
		return err
	}
	for rows.Next() {
		var bomID uuid.UUID
		var l BomLine
		if err := rows.Scan(&bomID, &l.ID, &l.ItemID, &l.ItemCode, &l.ItemName, &l.Qty, &l.UomID, &l.UomCode, &l.ScrapPct, &l.IsPacking, &l.InNetWeight, &l.StandardSecond,
			&l.SubstituteOf, &l.IsByproduct, &l.ByproductValue, &l.PotencyPct); err != nil {
			rows.Close()
			return err
		}
		b := &boms[at[bomID]]
		if l.SubstituteOf != uuid.Nil {
			b.Substitutes = append(b.Substitutes, l)
		} else if l.IsByproduct && b.Kind != "disassembly" {
			b.Byproducts = append(b.Byproducts, l)
		} else {
			b.Lines = append(b.Lines, l)
		}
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

// ComboComponents returns what one unit of a combo sold today is made of. The second result is
// false when the item has no virtual or recipe-mode recipe. The sales module calls this through a
// function value.
func ComboComponents(ctx context.Context, tx pgx.Tx, itemID uuid.UUID) ([]Component, bool, error) {
	return ComboComponentsOn(ctx, tx, itemID, dateOrToday(time.Time{}))
}

// ComboComponentsOn returns what one unit of a combo sold on a date is made of: the components of
// its virtual recipe, or the ingredients of its recipe-mode recipe (a menu item made to order), waste
// included. A dish inside a dish (a platter of a burger and fries) is opened up into its own
// ingredients. The version used is the one valid on the date. Each stock item comes back once.
func ComboComponentsOn(ctx context.Context, tx pgx.Tx, itemID uuid.UUID, date time.Time) ([]Component, bool, error) {
	total := map[uuid.UUID]dec.Decimal{}
	var order []uuid.UUID
	var open func(itemID uuid.UUID, times dec.Decimal, path []uuid.UUID) (bool, error)
	open = func(itemID uuid.UUID, times dec.Decimal, path []uuid.UUID) (bool, error) {
		var bomID uuid.UUID
		var outQty dec.Decimal
		err := tx.QueryRow(ctx, `
			SELECT b.id, b.output_qty FROM mfg.boms b JOIN inventory.items i ON i.id = b.item_id
			WHERE b.item_id = $1 AND b.is_active AND (b.kind = 'virtual' OR (b.kind = 'recipe' AND i.item_type = 'combo'))
			  AND (b.valid_from IS NULL OR b.valid_from <= $2::date) AND (b.valid_to IS NULL OR b.valid_to >= $2::date)
			ORDER BY b.is_default DESC, b.version DESC LIMIT 1`, itemID, date).Scan(&bomID, &outQty)
		if err == pgx.ErrNoRows {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		b, err := loadBom(ctx, tx, bomID)
		if err != nil {
			return false, err
		}
		path = append(path[:len(path):len(path)], itemID)
		for _, l := range b.Lines {
			comp, err := inventory.GetItem(ctx, tx, l.ItemID)
			if err != nil {
				return false, err
			}
			c, err := inventory.ToBase(ctx, tx, comp, comp.StdQty2PerQty, l.Qty.Mul(hundred.Add(l.ScrapPct)).Div(hundred), l.UomID)
			if err != nil {
				return false, err
			}
			need := dec.Div(c.Qty.Mul(times), outQty)
			if comp.ItemType == "combo" {
				if slices.Contains(path, comp.ID) {
					return false, apperr.Validation("bom_cycle", "%s would contain itself", comp.Name)
				}
				ok, err := open(comp.ID, need, path)
				if err != nil {
					return false, err
				}
				if !ok {
					return false, apperr.Validation("combo_no_recipe", "%s has no recipe yet", comp.Name)
				}
				continue
			}
			if _, seen := total[comp.ID]; !seen {
				order = append(order, comp.ID)
			}
			total[comp.ID] = total[comp.ID].Add(need)
		}
		return true, nil
	}
	ok, err := open(itemID, dec.I(1), nil)
	if err != nil || !ok {
		return nil, false, err
	}
	out := make([]Component, 0, len(order))
	for _, id := range order {
		out = append(out, Component{ItemID: id, Qty: dec.Qty(total[id])})
	}
	return out, true, nil
}

// A dish written off (dropped, burnt, a staff meal) takes its ingredients out of stock.
func init() {
	inventory.DishParts = func(ctx context.Context, tx pgx.Tx, itemID uuid.UUID, date time.Time) (map[uuid.UUID]dec.Decimal, error) {
		comps, ok, err := ComboComponentsOn(ctx, tx, itemID, dateOrToday(date))
		if err != nil || !ok {
			return nil, err
		}
		out := make(map[uuid.UUID]dec.Decimal, len(comps))
		for _, c := range comps {
			out[c.ItemID] = c.Qty
		}
		return out, nil
	}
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
