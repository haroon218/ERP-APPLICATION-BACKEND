package wms

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Correcting and removing locations, putaway rules and refill rules. Removing is soft: finished tasks and
// counts keep the location they were made for.

func versionConflict(what string) error {
	return apperr.Conflict("version_conflict", "the %s was changed by someone else; reload and try again", what)
}

// check validates the parts of a location that can be changed later.
func (in *BinInput) check() error {
	switch in.BinType {
	case BinPick, BinBulk, BinReserve, BinReceiving, BinStaging, BinQC, BinReturns, BinDamaged:
	default:
		return apperr.Validation("bad_bin_type", "unknown kind of bin %q", in.BinType)
	}
	if (in.CapacityQty != nil && in.CapacityQty.IsNegative()) || (in.CapacityWeight != nil && in.CapacityWeight.IsNegative()) {
		return apperr.Validation("bad_capacity", "the capacity of a location cannot be negative")
	}
	return nil
}

// lockBin loads a location of the company for a change.
func lockBin(ctx context.Context, tx pgx.Tx, companyID, binID uuid.UUID) (Bin, error) {
	b, err := scanBin(tx.QueryRow(ctx, `SELECT `+binCols+` FROM wms.bins WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL FOR UPDATE`, binID, companyID))
	if errors.Is(err, pgx.ErrNoRows) {
		return b, apperr.NotFound("location")
	}
	return b, err
}

// storageKind is a kind of bin goods are kept in, as opposed to passing through.
func storageKind(t string) bool { return t == BinPick || t == BinBulk || t == BinReserve }

const openTask = `status IN ('open','assigned','in_progress')`

// UpdateBin changes the code, kind, capacity and pick order of a location. Its level and its place in the
// tree are fixed. The bins every warehouse has (receiving, quality check, staging, damaged) keep their code
// and kind.
func (s *Service) UpdateBin(ctx context.Context, binID uuid.UUID, in BinInput) (Bin, error) {
	var out Bin
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		in.Code = strings.TrimSpace(in.Code)
		if in.Code == "" || strings.Contains(in.Code, "/") {
			return apperr.Validation("bad_bin_code", "a location code is required and may not contain '/'")
		}
		before, err := lockBin(ctx, tx, in.CompanyID, binID)
		if err != nil {
			return err
		}
		if before.Version != in.Version {
			return versionConflict("location")
		}
		if in.BinType == "" || before.Level != "bin" {
			in.BinType = before.BinType
		}
		if err := in.check(); err != nil {
			return err
		}
		if before.IsSystem && (in.Code != before.Code || in.BinType != before.BinType) {
			return apperr.Conflict("system_bin", "%s is one of the bins every warehouse has: its code and kind cannot change", before.Code)
		}
		if in.BinType != before.BinType {
			if err := kindCanChange(ctx, tx, before, in.BinType); err != nil {
				return err
			}
		}
		if in.CapacityQty != nil {
			var most *dec.Decimal
			if err := tx.QueryRow(ctx, `SELECT max(max_qty) FROM wms.replenishment_rules WHERE pick_bin_id = $1 AND is_active`, binID).Scan(&most); err != nil {
				return err
			}
			if most != nil && most.GreaterThan(*in.CapacityQty) {
				return apperr.Validation("max_over_capacity", "a refill rule fills %s up to %s: change the rule first", before.Code, most.String())
			}
		}
		path := strings.TrimSuffix(before.Path, before.Code+"/") + in.Code + "/"
		if _, err := tx.Exec(ctx, `
			UPDATE wms.bins SET code = $2, path = $3, bin_type = $4, capacity_qty = $5, capacity_weight = $6, pick_sequence = $7,
				updated_at = now(), updated_by = $8, version = version + 1 WHERE id = $1`,
			binID, in.Code, path, in.BinType, in.CapacityQty, in.CapacityWeight, in.PickSequence, nullUUID(id.UserID)); err != nil {
			if strings.Contains(err.Error(), "bins_code_uq") {
				return apperr.Conflict("duplicate_bin", "location %s already exists in this warehouse", in.Code)
			}
			return err
		}
		if path != before.Path {
			if _, err := tx.Exec(ctx, `
				UPDATE wms.bins SET path = $3 || substr(path, length($2) + 1), updated_at = now()
				WHERE warehouse_id = $1 AND id <> $4 AND starts_with(path, $2) AND deleted_at IS NULL`, before.WarehouseID, before.Path, path, binID); err != nil {
				return err
			}
		}
		if out, err = GetBin(ctx, tx, binID); err != nil {
			return err
		}
		return audit.Write(ctx, tx, "wms.bin", binID, audit.ActionUpdate, before, out)
	})
	return out, err
}

// kindCanChange refuses a new kind of bin that would break a rule or change what the stock inside means.
func kindCanChange(ctx context.Context, tx pgx.Tx, b Bin, kind string) error {
	var refill, stock, tasks bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM wms.replenishment_rules WHERE pick_bin_id = $1 AND is_active),
		       EXISTS (SELECT 1 FROM wms.bin_stock WHERE bin_id = $1 AND qty > 0),
		       EXISTS (SELECT 1 FROM wms.tasks WHERE $1 IN (from_bin_id, to_bin_id) AND `+openTask+`)`, b.ID).Scan(&refill, &stock, &tasks); err != nil {
		return err
	}
	if refill && kind != BinPick {
		return apperr.Conflict("bin_in_use", "%s has a refill rule, so it must stay a picking shelf: delete the rule first", b.Code)
	}
	if (stock || tasks) && !(storageKind(b.BinType) && storageKind(kind)) {
		return apperr.Conflict("bin_in_use", "%s still holds stock or has open tasks: empty it before changing its kind", b.Code)
	}
	return nil
}

// DeleteBin removes a location that is empty and that nothing points to.
func (s *Service) DeleteBin(ctx context.Context, companyID, binID uuid.UUID) error {
	return s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		b, err := lockBin(ctx, tx, companyID, binID)
		if err != nil {
			return err
		}
		if b.IsSystem {
			return apperr.Conflict("system_bin", "%s is one of the bins every warehouse has and cannot be deleted", b.Code)
		}
		var below int
		var stock, tasks, putaway, refill, counting, kits bool
		if err := tx.QueryRow(ctx, `
			SELECT (SELECT count(*) FROM wms.bins WHERE parent_id = $1 AND deleted_at IS NULL),
			       EXISTS (SELECT 1 FROM wms.bin_stock WHERE bin_id = $1 AND (qty <> 0 OR qty2 <> 0)),
			       EXISTS (SELECT 1 FROM wms.tasks WHERE $1 IN (from_bin_id, to_bin_id) AND `+openTask+`),
			       EXISTS (SELECT 1 FROM wms.putaway_rules WHERE bin_id = $1 AND is_active),
			       EXISTS (SELECT 1 FROM wms.replenishment_rules WHERE pick_bin_id = $1 AND is_active),
			       EXISTS (SELECT 1 FROM wms.count_lines l JOIN wms.counts c ON c.id = l.count_id WHERE l.bin_id = $1 AND c.status IN ('draft','counting','review')),
			       EXISTS (SELECT 1 FROM wms.kits WHERE staging_bin_id = $1 AND status = 'picking')`, binID).
			Scan(&below, &stock, &tasks, &putaway, &refill, &counting, &kits); err != nil {
			return err
		}
		switch {
		case below > 0:
			return apperr.Conflict("bin_in_use", "%s has locations inside it (%d): delete them first", b.Code, below)
		case stock:
			return apperr.Conflict("bin_not_empty", "%s still holds stock: move the stock out first", b.Code)
		case tasks || kits:
			return apperr.Conflict("bin_in_use", "%s has open warehouse tasks: finish or cancel them first", b.Code)
		case putaway:
			return apperr.Conflict("bin_in_use", "a putaway rule sends goods to %s: change or delete the rule first", b.Code)
		case refill:
			return apperr.Conflict("bin_in_use", "%s has a refill rule: delete the rule first", b.Code)
		case counting:
			return apperr.Conflict("bin_in_use", "%s is in a stock count that is not finished", b.Code)
		}
		if _, err := tx.Exec(ctx, `UPDATE wms.bins SET deleted_at = now(), is_active = false, updated_at = now(), updated_by = $2, version = version + 1 WHERE id = $1`,
			binID, nullUUID(id.UserID)); err != nil {
			return err
		}
		return audit.Write(ctx, tx, "wms.bin", binID, audit.ActionDelete, b, nil)
	})
}

// ---------- putaway rules ----------

func lockPutawayRule(ctx context.Context, tx pgx.Tx, companyID, ruleID uuid.UUID) (PutawayRuleInput, error) {
	r := PutawayRuleInput{CompanyID: companyID}
	err := tx.QueryRow(ctx, `
		SELECT warehouse_id, priority, coalesce(item_id, `+zeroUUID+`), coalesce(category_id, `+zeroUUID+`), strategy, coalesce(bin_id, `+zeroUUID+`), version
		FROM wms.putaway_rules WHERE id = $1 AND company_id = $2 AND is_active FOR UPDATE`, ruleID, companyID).
		Scan(&r.WarehouseID, &r.Priority, &r.ItemID, &r.CategoryID, &r.Strategy, &r.BinID, &r.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, apperr.NotFound("putaway rule")
	}
	return r, err
}

// UpdatePutawayRule changes a putaway rule. Its warehouse is fixed.
func (s *Service) UpdatePutawayRule(ctx context.Context, ruleID uuid.UUID, in PutawayRuleInput) error {
	return s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		before, err := lockPutawayRule(ctx, tx, in.CompanyID, ruleID)
		if err != nil {
			return err
		}
		if before.Version != in.Version {
			return versionConflict("rule")
		}
		in.WarehouseID = before.WarehouseID
		if err := in.check(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE wms.putaway_rules SET priority = $2, item_id = $3, category_id = $4, strategy = $5, bin_id = $6, updated_at = now(), version = version + 1 WHERE id = $1`,
			ruleID, in.Priority, nullUUID(in.ItemID), nullUUID(in.CategoryID), in.Strategy, nullUUID(in.BinID)); err != nil {
			return err
		}
		in.Version++
		return audit.Write(ctx, tx, "wms.putaway_rule", ruleID, audit.ActionUpdate, before, in)
	})
}

// DeletePutawayRule removes a putaway rule. Putaway tasks already made stay.
func (s *Service) DeletePutawayRule(ctx context.Context, companyID, ruleID uuid.UUID) error {
	return s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		before, err := lockPutawayRule(ctx, tx, companyID, ruleID)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE wms.putaway_rules SET is_active = false, updated_at = now(), version = version + 1 WHERE id = $1`, ruleID); err != nil {
			return err
		}
		return audit.Write(ctx, tx, "wms.putaway_rule", ruleID, audit.ActionDelete, before, nil)
	})
}

// ---------- refill rules ----------

// ReplenishRuleUpdate changes the least and the most of a refill rule. Its item and its shelf are what the
// rule is about: another item or shelf is another rule.
type ReplenishRuleUpdate struct {
	Min     dec.Decimal `json:"min_qty"`
	Max     dec.Decimal `json:"max_qty"`
	Version int         `json:"version"`
}

func lockReplenishRule(ctx context.Context, tx pgx.Tx, companyID, ruleID uuid.UUID) (ReplenishRuleInput, int, error) {
	r := ReplenishRuleInput{CompanyID: companyID}
	var version int
	err := tx.QueryRow(ctx, `SELECT warehouse_id, item_id, pick_bin_id, min_qty, max_qty, version FROM wms.replenishment_rules WHERE id = $1 AND company_id = $2 AND is_active FOR UPDATE`,
		ruleID, companyID).Scan(&r.WarehouseID, &r.ItemID, &r.PickBinID, &r.Min, &r.Max, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, 0, apperr.NotFound("refill rule")
	}
	return r, version, err
}

// UpdateReplenishmentRule changes a refill rule.
func (s *Service) UpdateReplenishmentRule(ctx context.Context, companyID, ruleID uuid.UUID, in ReplenishRuleUpdate) error {
	return s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		before, version, err := lockReplenishRule(ctx, tx, companyID, ruleID)
		if err != nil {
			return err
		}
		if version != in.Version {
			return versionConflict("refill rule")
		}
		after := before
		after.Min, after.Max = in.Min, in.Max
		if err := after.check(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE wms.replenishment_rules SET min_qty = $2, max_qty = $3, updated_at = now(), version = version + 1 WHERE id = $1`, ruleID, in.Min, in.Max); err != nil {
			return err
		}
		return audit.Write(ctx, tx, "wms.replenishment_rule", ruleID, audit.ActionUpdate, before, after)
	})
}

// DeleteReplenishmentRule removes a refill rule. Refill tasks already made stay.
func (s *Service) DeleteReplenishmentRule(ctx context.Context, companyID, ruleID uuid.UUID) error {
	return s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		before, _, err := lockReplenishRule(ctx, tx, companyID, ruleID)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE wms.replenishment_rules SET is_active = false, updated_at = now(), version = version + 1 WHERE id = $1`, ruleID); err != nil {
			return err
		}
		return audit.Write(ctx, tx, "wms.replenishment_rule", ruleID, audit.ActionDelete, before, nil)
	})
}
