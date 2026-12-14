package inventory

import (
	"context"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Drug schedules (X5, ADR-0048): over the counter, prescription only, controlled (narcotics and psychotropics,
// kept in the controlled-drug register).
const (
	ScheduleOTC          = "otc"
	SchedulePrescription = "prescription"
	ScheduleControlled   = "controlled"
)

// ItemPharma is a medicine's drug details. MRP is the maximum retail price of one base unit.
type ItemPharma struct {
	ItemID      uuid.UUID    `json:"item_id"`
	GenericName string       `json:"generic_name"`
	Strength    string       `json:"strength"`
	DosageForm  string       `json:"dosage_form"`
	Schedule    string       `json:"schedule"`
	DrapRegNo   string       `json:"drap_reg_no"`
	MRP         *dec.Decimal `json:"mrp"`
}

func (p *ItemPharma) clean() error {
	p.GenericName, p.Strength = strings.TrimSpace(p.GenericName), strings.TrimSpace(p.Strength)
	p.DosageForm, p.DrapRegNo = strings.TrimSpace(p.DosageForm), strings.TrimSpace(p.DrapRegNo)
	if p.Schedule == "" {
		p.Schedule = ScheduleOTC
	}
	switch p.Schedule {
	case ScheduleOTC, SchedulePrescription, ScheduleControlled:
	default:
		return apperr.Validation("bad_schedule", "schedule must be otc, prescription or controlled")
	}
	if p.MRP != nil {
		if !p.MRP.IsPositive() {
			return apperr.Validation("bad_mrp", "the maximum retail price must be more than zero")
		}
		m := dec.Money(*p.MRP)
		p.MRP = &m
	}
	return nil
}

const pharmaCols = `item_id, generic_name, strength, dosage_form, schedule, drap_reg_no, mrp`

func scanPharma(row pgx.Row) (ItemPharma, error) {
	var p ItemPharma
	err := row.Scan(&p.ItemID, &p.GenericName, &p.Strength, &p.DosageForm, &p.Schedule, &p.DrapRegNo, &p.MRP)
	return p, err
}

// PharmaOf loads the drug details of items (missing items have none). Used by sales for the schedule and MRP.
func PharmaOf(ctx context.Context, tx pgx.Tx, itemIDs []uuid.UUID) (map[uuid.UUID]ItemPharma, error) {
	out := map[uuid.UUID]ItemPharma{}
	rows, err := tx.Query(ctx, `SELECT `+pharmaCols+` FROM inventory.item_pharma WHERE item_id = ANY($1)`, itemIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		p, err := scanPharma(rows)
		if err != nil {
			return nil, err
		}
		out[p.ItemID] = p
	}
	return out, rows.Err()
}

// GetPharma returns an item's drug details; an item without any gets empty OTC details.
func (s *Service) GetPharma(ctx context.Context, itemID uuid.UUID) (ItemPharma, error) {
	out := ItemPharma{ItemID: itemID, Schedule: ScheduleOTC}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := GetItem(ctx, tx, itemID); err != nil {
			return err
		}
		p, err := scanPharma(tx.QueryRow(ctx, `SELECT `+pharmaCols+` FROM inventory.item_pharma WHERE item_id = $1`, itemID))
		if err == pgx.ErrNoRows {
			return nil
		}
		out = p
		return err
	})
	return out, err
}

// SavePharma sets an item's drug details.
func (s *Service) SavePharma(ctx context.Context, p ItemPharma) (ItemPharma, error) {
	if err := p.clean(); err != nil {
		return p, err
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		it, err := GetItem(ctx, tx, p.ItemID)
		if err != nil {
			return err
		}
		if it.CompanyID != id.CompanyID {
			return apperr.NotFound("item")
		}
		before, err := scanPharma(tx.QueryRow(ctx, `SELECT `+pharmaCols+` FROM inventory.item_pharma WHERE item_id = $1 FOR UPDATE`, p.ItemID))
		var old any
		if err == nil {
			old = before
		} else if err != pgx.ErrNoRows {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO inventory.item_pharma (item_id, tenant_id, company_id, generic_name, strength, dosage_form, schedule, drap_reg_no, mrp, updated_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
			ON CONFLICT (item_id) DO UPDATE SET generic_name = $4, strength = $5, dosage_form = $6, schedule = $7, drap_reg_no = $8, mrp = $9,
				updated_by = $10, updated_at = now()`,
			p.ItemID, id.TenantID, id.CompanyID, p.GenericName, p.Strength, p.DosageForm, p.Schedule, p.DrapRegNo, p.MRP, nullUUID(id.UserID)); err != nil {
			return err
		}
		return trail(ctx, tx, "inventory.item_pharma", p.ItemID, audit.ActionUpdate, old, p, "", nil)
	})
	return p, err
}

// Substitute is another brand of the same generic and strength, with what is on hand and its price.
type Substitute struct {
	ItemID    uuid.UUID    `json:"item_id"`
	Code      string       `json:"code"`
	Name      string       `json:"name"`
	Strength  string       `json:"strength"`
	Form      string       `json:"dosage_form"`
	SalePrice dec.Decimal  `json:"sale_price"`
	MRP       *dec.Decimal `json:"mrp"`
	OnHand    dec.Decimal  `json:"on_hand"`
}

// Substitutes lists the other active items with the same generic name and strength, those in stock first,
// then the cheapest (most on hand first).
func (s *Service) Substitutes(ctx context.Context, itemID uuid.UUID) ([]Substitute, error) {
	out := []Substitute{}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var generic, strength string
		var companyID uuid.UUID
		err := tx.QueryRow(ctx, `SELECT generic_name, strength, company_id FROM inventory.item_pharma WHERE item_id = $1`, itemID).Scan(&generic, &strength, &companyID)
		if err == pgx.ErrNoRows || (err == nil && generic == "") {
			return nil
		}
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT i.id, i.code, i.name, p.strength, p.dosage_form, coalesce(i.sale_price, 0), p.mrp,
			       coalesce((SELECT sum(b.qty) FROM inventory.stock_balances b WHERE b.item_id = i.id AND b.state = 'available'), 0) AS on_hand
			FROM inventory.item_pharma p JOIN inventory.items i ON i.id = p.item_id
			WHERE p.company_id = $1 AND lower(p.generic_name) = lower($2) AND lower(p.strength) = lower($3) AND p.item_id <> $4
			  AND i.deleted_at IS NULL AND i.status = 'active'
			ORDER BY 8 DESC, 6, 3 LIMIT 50`, companyID, generic, strength, itemID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var x Substitute
			if err := rows.Scan(&x.ItemID, &x.Code, &x.Name, &x.Strength, &x.Form, &x.SalePrice, &x.MRP, &x.OnHand); err != nil {
				return err
			}
			out = append(out, x)
		}
		return rows.Err()
	})
	return out, err
}
