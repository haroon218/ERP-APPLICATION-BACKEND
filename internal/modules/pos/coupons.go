package pos

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Coupons (R5, ADR-0042): a code gives a percent or an amount off the bill. The till spreads it over the lines as
// line discounts; the server checks the code again and lets that much discount through without the register's
// limit or a supervisor.

// PermCouponManage sets up coupons (Settings → Coupons).
const PermCouponManage = "pos.coupon.manage"

const EventCouponSaved = "pos.coupon.saved"

// Coupon is a code for money off the bill.
type Coupon struct {
	ID        uuid.UUID    `json:"id"`
	Code      string       `json:"code"`
	Name      string       `json:"name"`
	Kind      string       `json:"kind"` // percent, amount
	Value     dec.Decimal  `json:"value"`
	MinBill   *dec.Decimal `json:"min_bill"`
	MaxUses   *int         `json:"max_uses"`
	ValidFrom *string      `json:"valid_from"`
	ValidTo   *string      `json:"valid_to"`
	IsActive  bool         `json:"is_active"`
	Uses      int          `json:"uses"`
}

// CouponInput creates or changes a coupon; dates are YYYY-MM-DD.
type CouponInput struct {
	Code      string       `json:"code"`
	Name      string       `json:"name"`
	Kind      string       `json:"kind"`
	Value     dec.Decimal  `json:"value"`
	MinBill   *dec.Decimal `json:"min_bill"`
	MaxUses   *int         `json:"max_uses"`
	ValidFrom string       `json:"valid_from"`
	ValidTo   string       `json:"valid_to"`
	IsActive  *bool        `json:"is_active"`
}

// CouponCheck asks what a code gives on a bill.
type CouponCheck struct {
	Code     string      `json:"code"`
	Subtotal dec.Decimal `json:"subtotal"`
	Date     string      `json:"date"`
}

// CouponOffer is what the code gives on that bill.
type CouponOffer struct {
	Coupon   Coupon      `json:"coupon"`
	Discount dec.Decimal `json:"discount"`
}

func optDate(s string) (*time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return nil, apperr.Validation("bad_date", "dates are YYYY-MM-DD")
	}
	return &t, nil
}

// SaveCoupon creates (couponID = Nil) or changes a coupon.
func (s *Service) SaveCoupon(ctx context.Context, couponID uuid.UUID, in CouponInput) (Coupon, error) {
	var out Coupon
	in.Code, in.Name = strings.ToUpper(strings.TrimSpace(in.Code)), strings.TrimSpace(in.Name)
	if in.Code == "" || strings.ContainsAny(in.Code, " \t") {
		return out, apperr.Validation("code_required", "give the coupon a code without spaces, for example EID20")
	}
	switch in.Kind {
	case "percent":
		if !in.Value.IsPositive() || in.Value.GreaterThan(dec.I(100)) {
			return out, apperr.Validation("bad_value", "a percent coupon is more than 0 and at most 100")
		}
	case "amount":
		if !in.Value.IsPositive() {
			return out, apperr.Validation("bad_value", "the amount off must be more than zero")
		}
	default:
		return out, apperr.Validation("bad_kind", "kind is percent or amount")
	}
	if in.MinBill != nil && !in.MinBill.IsPositive() {
		in.MinBill = nil
	}
	if in.MaxUses != nil && *in.MaxUses <= 0 {
		in.MaxUses = nil
	}
	from, err := optDate(in.ValidFrom)
	if err != nil {
		return out, err
	}
	to, err := optDate(in.ValidTo)
	if err != nil {
		return out, err
	}
	if from != nil && to != nil && to.Before(*from) {
		return out, apperr.Validation("bad_validity", "the last day is before the first day")
	}
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		action := audit.ActionUpdate
		if couponID == uuid.Nil {
			action = audit.ActionCreate
			couponID = ids.New()
			if _, err := tx.Exec(ctx, `INSERT INTO pos.coupons (id, tenant_id, company_id, code, name, kind, value, min_bill, max_uses, valid_from, valid_to, is_active)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
				couponID, id.TenantID, id.CompanyID, in.Code, in.Name, in.Kind, dec.Money(in.Value), in.MinBill, in.MaxUses, from, to, activeFlag(in.IsActive)); err != nil {
				return dupSetup(err, "coupon")
			}
		} else {
			tag, err := tx.Exec(ctx, `UPDATE pos.coupons SET code = $3, name = $4, kind = $5, value = $6, min_bill = $7, max_uses = $8, valid_from = $9, valid_to = $10,
				is_active = $11, updated_at = now() WHERE id = $1 AND company_id = $2`,
				couponID, id.CompanyID, in.Code, in.Name, in.Kind, dec.Money(in.Value), in.MinBill, in.MaxUses, from, to, activeFlag(in.IsActive))
			if err != nil {
				return dupSetup(err, "coupon")
			}
			if tag.RowsAffected() == 0 {
				return apperr.NotFound("coupon")
			}
		}
		list, err := listCoupons(ctx, tx, id.CompanyID, couponID, "")
		if err != nil {
			return err
		}
		out = list[0]
		return record(ctx, tx, "pos.coupon", couponID, action, EventCouponSaved, map[string]any{"coupon_id": couponID, "code": in.Code, "kind": in.Kind, "value": in.Value.String()})
	})
	return out, err
}

// ListCoupons returns the company's coupons with how often each was used.
func (s *Service) ListCoupons(ctx context.Context) ([]Coupon, error) {
	var out []Coupon
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		out, err = listCoupons(ctx, tx, id.CompanyID, uuid.Nil, "")
		return err
	})
	return out, err
}

// couponUses counts the uses of receipts that were not voided.
const couponUses = `(SELECT count(*) FROM pos.coupon_uses u WHERE u.coupon_id = c.id AND NOT EXISTS (SELECT 1 FROM pos.voids v WHERE v.invoice_id = u.invoice_id))`

func listCoupons(ctx context.Context, tx pgx.Tx, companyID, only uuid.UUID, code string) ([]Coupon, error) {
	rows, err := tx.Query(ctx, `
		SELECT c.id, c.code, c.name, c.kind, c.value, c.min_bill, c.max_uses, c.valid_from::text, c.valid_to::text, c.is_active, `+couponUses+`
		FROM pos.coupons c
		WHERE c.company_id = $1 AND ($2::uuid IS NULL OR c.id = $2) AND ($3 = '' OR upper(c.code) = upper($3))
		ORDER BY c.code`, companyID, nullUUID(only), code)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Coupon, error) {
		var c Coupon
		return c, r.Scan(&c.ID, &c.Code, &c.Name, &c.Kind, &c.Value, &c.MinBill, &c.MaxUses, &c.ValidFrom, &c.ValidTo, &c.IsActive, &c.Uses)
	})
}

// couponFor finds a usable coupon by code on a day (locking it, so two tills cannot take its last use) and what it
// gives on a bill of subtotal.
func couponFor(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, code string, day time.Time, subtotal dec.Decimal) (Coupon, dec.Decimal, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return Coupon{}, dec.Zero, apperr.Validation("coupon_required", "type the coupon code")
	}
	var cid uuid.UUID
	err := tx.QueryRow(ctx, `SELECT id FROM pos.coupons WHERE company_id = $1 AND upper(code) = upper($2) FOR UPDATE`, companyID, code).Scan(&cid)
	if err == pgx.ErrNoRows {
		return Coupon{}, dec.Zero, apperr.Validation("coupon_not_found", "no coupon has the code %s", strings.ToUpper(code))
	}
	if err != nil {
		return Coupon{}, dec.Zero, err
	}
	list, err := listCoupons(ctx, tx, companyID, cid, "")
	if err != nil {
		return Coupon{}, dec.Zero, err
	}
	c := list[0]
	d := day.Format("2006-01-02")
	switch {
	case !c.IsActive:
		return c, dec.Zero, apperr.Validation("coupon_inactive", "coupon %s is switched off", c.Code)
	case c.ValidFrom != nil && d < *c.ValidFrom:
		return c, dec.Zero, apperr.Validation("coupon_not_started", "coupon %s starts on %s", c.Code, *c.ValidFrom)
	case c.ValidTo != nil && d > *c.ValidTo:
		return c, dec.Zero, apperr.Validation("coupon_expired", "coupon %s ended on %s", c.Code, *c.ValidTo)
	case c.MaxUses != nil && c.Uses >= *c.MaxUses:
		return c, dec.Zero, apperr.Validation("coupon_used_up", "coupon %s is used up (%d of %d uses)", c.Code, c.Uses, *c.MaxUses)
	case c.MinBill != nil && subtotal.LessThan(*c.MinBill):
		return c, dec.Zero, apperr.Validation("coupon_min_bill", "coupon %s needs a bill of at least %s", c.Code, c.MinBill.StringFixed(2))
	}
	disc := c.Value
	if c.Kind == "percent" {
		disc = dec.Div(subtotal.Mul(c.Value), dec.I(100))
	}
	if disc.GreaterThan(subtotal) {
		disc = subtotal
	}
	return c, dec.Money(disc).Round(2), nil
}

// CheckCoupon tells the till what a code gives on a bill of subtotal (before any discount).
func (s *Service) CheckCoupon(ctx context.Context, in CouponCheck) (CouponOffer, error) {
	var out CouponOffer
	day := time.Now()
	if in.Date != "" {
		t, err := time.Parse("2006-01-02", in.Date)
		if err != nil {
			return out, apperr.Validation("bad_date", "date is YYYY-MM-DD")
		}
		day = t
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		out.Coupon, out.Discount, err = couponFor(ctx, tx, id.CompanyID, in.Code, day, dec.Money(in.Subtotal))
		return err
	})
	return out, err
}
