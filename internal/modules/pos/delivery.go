package pos

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Order types and delivery (R3, ADR-0040). A till sale says how it is served (dine-in, takeaway,
// delivery). A delivery keeps the customer's phone and address, its zone (whose charge is a service
// item sold at its list price), its rider and status. Cash on delivery is the "cod" tender, booked to
// Cash with Riders; the rider hands it in at a till (a cash-in movement from that account).

const (
	// PermDeliveryView sees the delivery board.
	PermDeliveryView = "pos.delivery.view"
	// PermDeliveryDispatch sends orders out, marks them delivered or returned and settles riders.
	PermDeliveryDispatch = "pos.delivery.dispatch"
	// PermDeliverySetup sets up delivery zones and riders.
	PermDeliverySetup = "pos.delivery.setup"

	// TenderCOD is cash on delivery.
	TenderCOD = "cod"

	OrderDineIn   = "dine_in"
	OrderTakeaway = "takeaway"
	OrderDelivery = "delivery"

	SrcDelivery           = "pos.delivery"
	EventDeliveryChanged  = "pos.delivery.changed"
	EventRiderSettled     = "pos.rider.settled"
	EventDeliverySetupSet = "pos.delivery.setup_saved"
)

// DeliveryInput is the delivery part of a till sale.
type DeliveryInput struct {
	CustomerName string    `json:"customer_name"`
	Phone        string    `json:"phone"`
	Address      string    `json:"address"`
	ZoneID       uuid.UUID `json:"zone_id"`
	RiderID      uuid.UUID `json:"rider_id"`
	Notes        string    `json:"notes"`
}

// Zone is a delivery area with its charge.
type Zone struct {
	ID        uuid.UUID    `json:"id"`
	Name      string       `json:"name"`
	ItemID    uuid.UUID    `json:"item_id"`
	ItemCode  string       `json:"item_code"`
	Charge    dec.Decimal  `json:"charge"`
	FreeAbove *dec.Decimal `json:"free_above"`
	IsActive  bool         `json:"is_active"`
}

// ZoneInput creates or changes a zone.
type ZoneInput struct {
	Name      string       `json:"name"`
	Charge    dec.Decimal  `json:"charge"`
	FreeAbove *dec.Decimal `json:"free_above"`
	IsActive  *bool        `json:"is_active"`
}

// Rider delivers orders.
type Rider struct {
	ID       uuid.UUID `json:"id"`
	Name     string    `json:"name"`
	Phone    string    `json:"phone"`
	IsActive bool      `json:"is_active"`
	// CashDue is cash on delivery from delivered orders not yet handed in.
	CashDue dec.Decimal `json:"cash_due"`
	// Out is how many orders the rider has on the road.
	Out int `json:"out"`
}

// RiderInput creates or changes a rider.
type RiderInput struct {
	Name     string `json:"name"`
	Phone    string `json:"phone"`
	IsActive *bool  `json:"is_active"`
}

// Delivery is one delivery order.
type Delivery struct {
	ID           uuid.UUID   `json:"id"`
	InvoiceID    uuid.UUID   `json:"invoice_id"`
	DocNo        string      `json:"doc_no"`
	ShiftID      uuid.UUID   `json:"shift_id"`
	CustomerName string      `json:"customer_name"`
	Phone        string      `json:"phone"`
	Address      string      `json:"address"`
	ZoneID       uuid.UUID   `json:"zone_id"`
	ZoneName     string      `json:"zone_name"`
	RiderID      uuid.UUID   `json:"rider_id"`
	RiderName    string      `json:"rider_name"`
	Charge       dec.Decimal `json:"charge"`
	Total        dec.Decimal `json:"total"`
	CODAmount    dec.Decimal `json:"cod_amount"`
	Status       string      `json:"status"`
	Notes        string      `json:"notes"`
	CreatedAt    time.Time   `json:"created_at"`
	OutAt        *time.Time  `json:"out_at"`
	DeliveredAt  *time.Time  `json:"delivered_at"`
	ReturnedAt   *time.Time  `json:"returned_at"`
	SettledAt    *time.Time  `json:"settled_at"`
}

// DeliveryLookup is what the till fills in from a known phone number.
type DeliveryLookup struct {
	Phone        string    `json:"phone"`
	CustomerName string    `json:"customer_name"`
	Address      string    `json:"address"`
	ZoneID       uuid.UUID `json:"zone_id"`
	Orders       int       `json:"orders"`
}

func dupSetup(err error, what string) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		return apperr.Conflict("duplicate_name", "another %s already has this name", what)
	}
	return err
}

func activeFlag(p *bool) bool { return p == nil || *p }

// SaveZone creates (zoneID = Nil) or changes a delivery zone and keeps its charge item in step.
func (s *Service) SaveZone(ctx context.Context, zoneID uuid.UUID, in ZoneInput) (Zone, error) {
	var out Zone
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return out, apperr.Validation("name_required", "give the zone a name, for example Clifton")
	}
	if in.Charge.IsNegative() {
		return out, apperr.Validation("bad_charge", "the charge cannot be negative")
	}
	if in.FreeAbove != nil && !in.FreeAbove.IsPositive() {
		in.FreeAbove = nil
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		charge := dec.Money(in.Charge)
		itemName := "Delivery charge – " + in.Name
		action := audit.ActionUpdate
		if zoneID == uuid.Nil {
			action = audit.ActionCreate
			it, err := inventory.CreateItemTx(ctx, tx, inventory.ItemInput{CompanyID: id.CompanyID, Name: itemName, SalePrice: charge, ItemType: "service"})
			if err != nil {
				return err
			}
			zoneID = ids.New()
			if _, err := tx.Exec(ctx, `INSERT INTO pos.delivery_zones (id, tenant_id, company_id, name, item_id, charge, free_above, is_active)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, zoneID, id.TenantID, id.CompanyID, in.Name, it.ID, charge, in.FreeAbove, activeFlag(in.IsActive)); err != nil {
				return dupSetup(err, "zone")
			}
		} else {
			var itemID uuid.UUID
			err := tx.QueryRow(ctx, `UPDATE pos.delivery_zones SET name = $3, charge = $4, free_above = $5, is_active = $6, updated_at = now()
				WHERE id = $1 AND company_id = $2 RETURNING item_id`, zoneID, id.CompanyID, in.Name, charge, in.FreeAbove, activeFlag(in.IsActive)).Scan(&itemID)
			if err == pgx.ErrNoRows {
				return apperr.NotFound("delivery zone")
			}
			if err != nil {
				return dupSetup(err, "zone")
			}
			if _, err := tx.Exec(ctx, `UPDATE inventory.items SET name = $2, sale_price = $3, version = version + 1, updated_at = now() WHERE id = $1`,
				itemID, itemName, charge); err != nil {
				return err
			}
		}
		zones, err := listZones(ctx, tx, id.CompanyID, zoneID)
		if err != nil {
			return err
		}
		out = zones[0]
		return record(ctx, tx, SrcDelivery, zoneID, action, EventDeliverySetupSet, map[string]any{"zone_id": zoneID, "name": in.Name, "charge": charge.String()})
	})
	return out, err
}

// ListZones returns the company's delivery zones.
func (s *Service) ListZones(ctx context.Context) ([]Zone, error) {
	var out []Zone
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		out, err = listZones(ctx, tx, id.CompanyID, uuid.Nil)
		return err
	})
	return out, err
}

func listZones(ctx context.Context, tx pgx.Tx, companyID, only uuid.UUID) ([]Zone, error) {
	rows, err := tx.Query(ctx, `
		SELECT z.id, z.name, z.item_id, i.code, z.charge, z.free_above, z.is_active
		FROM pos.delivery_zones z JOIN inventory.items i ON i.id = z.item_id
		WHERE z.company_id = $1 AND ($2::uuid IS NULL OR z.id = $2) ORDER BY z.name`, companyID, nullUUID(only))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Zone, error) {
		var z Zone
		return z, r.Scan(&z.ID, &z.Name, &z.ItemID, &z.ItemCode, &z.Charge, &z.FreeAbove, &z.IsActive)
	})
}

// SaveRider creates (riderID = Nil) or changes a rider.
func (s *Service) SaveRider(ctx context.Context, riderID uuid.UUID, in RiderInput) (Rider, error) {
	var out Rider
	in.Name, in.Phone = strings.TrimSpace(in.Name), strings.TrimSpace(in.Phone)
	if in.Name == "" {
		return out, apperr.Validation("name_required", "give the rider a name")
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		action := audit.ActionUpdate
		if riderID == uuid.Nil {
			action = audit.ActionCreate
			riderID = ids.New()
			if _, err := tx.Exec(ctx, `INSERT INTO pos.riders (id, tenant_id, company_id, name, phone, is_active) VALUES ($1, $2, $3, $4, $5, $6)`,
				riderID, id.TenantID, id.CompanyID, in.Name, nullStr(in.Phone), activeFlag(in.IsActive)); err != nil {
				return dupSetup(err, "rider")
			}
		} else {
			tag, err := tx.Exec(ctx, `UPDATE pos.riders SET name = $3, phone = $4, is_active = $5, updated_at = now() WHERE id = $1 AND company_id = $2`,
				riderID, id.CompanyID, in.Name, nullStr(in.Phone), activeFlag(in.IsActive))
			if err != nil {
				return dupSetup(err, "rider")
			}
			if tag.RowsAffected() == 0 {
				return apperr.NotFound("rider")
			}
		}
		riders, err := listRiders(ctx, tx, id.CompanyID, riderID)
		if err != nil {
			return err
		}
		out = riders[0]
		return record(ctx, tx, SrcDelivery, riderID, action, EventDeliverySetupSet, map[string]any{"rider_id": riderID, "name": in.Name})
	})
	return out, err
}

// ListRiders returns the riders with the cash each one owes and the orders each has out.
func (s *Service) ListRiders(ctx context.Context) ([]Rider, error) {
	var out []Rider
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		out, err = listRiders(ctx, tx, id.CompanyID, uuid.Nil)
		return err
	})
	return out, err
}

func listRiders(ctx context.Context, tx pgx.Tx, companyID, only uuid.UUID) ([]Rider, error) {
	rows, err := tx.Query(ctx, `
		SELECT r.id, r.name, coalesce(r.phone, ''), r.is_active,
			coalesce((SELECT sum(d.cod_amount) FROM pos.deliveries d WHERE d.rider_id = r.id AND d.status = 'delivered' AND d.settled_at IS NULL), 0),
			(SELECT count(*) FROM pos.deliveries d WHERE d.rider_id = r.id AND d.status = 'out')
		FROM pos.riders r WHERE r.company_id = $1 AND ($2::uuid IS NULL OR r.id = $2) ORDER BY r.name`, companyID, nullUUID(only))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Rider, error) {
		var x Rider
		return x, r.Scan(&x.ID, &x.Name, &x.Phone, &x.IsActive, &x.CashDue, &x.Out)
	})
}

const deliveryCols = `d.id, d.invoice_id, d.doc_no, d.shift_id, d.customer_name, d.phone, d.address,
	coalesce(d.zone_id, '00000000-0000-0000-0000-000000000000'), coalesce(z.name, ''),
	coalesce(d.rider_id, '00000000-0000-0000-0000-000000000000'), coalesce(r.name, ''),
	d.charge, d.total, d.cod_amount, d.status, coalesce(d.notes, ''), d.created_at, d.out_at, d.delivered_at, d.returned_at, d.settled_at`

func scanDelivery(r pgx.CollectableRow) (Delivery, error) {
	var d Delivery
	return d, r.Scan(&d.ID, &d.InvoiceID, &d.DocNo, &d.ShiftID, &d.CustomerName, &d.Phone, &d.Address, &d.ZoneID, &d.ZoneName,
		&d.RiderID, &d.RiderName, &d.Charge, &d.Total, &d.CODAmount, &d.Status, &d.Notes, &d.CreatedAt, &d.OutAt, &d.DeliveredAt, &d.ReturnedAt, &d.SettledAt)
}

// ListDeliveries returns the board: every order still preparing or out, and the ones finished in the
// last day (status filters to one status).
func (s *Service) ListDeliveries(ctx context.Context, status string) ([]Delivery, error) {
	var out []Delivery
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+deliveryCols+`
			FROM pos.deliveries d LEFT JOIN pos.delivery_zones z ON z.id = d.zone_id LEFT JOIN pos.riders r ON r.id = d.rider_id
			WHERE d.company_id = $1 AND ($2 = '' OR d.status = $2)
			  AND (d.status IN ('preparing', 'out') OR d.updated_at > now() - interval '1 day' OR (d.status = 'delivered' AND d.settled_at IS NULL))
			ORDER BY d.created_at DESC LIMIT 300`, id.CompanyID, status)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, scanDelivery)
		return err
	})
	return out, err
}

// LookupPhone returns what the last delivery to a phone number used.
func (s *Service) LookupPhone(ctx context.Context, phone string) (DeliveryLookup, error) {
	out := DeliveryLookup{Phone: strings.TrimSpace(phone)}
	if out.Phone == "" {
		return out, apperr.Validation("phone_required", "type a phone number")
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `
			SELECT d.customer_name, d.address, coalesce(d.zone_id, '00000000-0000-0000-0000-000000000000'),
				(SELECT count(*) FROM pos.deliveries x WHERE x.company_id = $1 AND x.phone = $2)
			FROM pos.deliveries d WHERE d.company_id = $1 AND d.phone = $2 ORDER BY d.created_at DESC LIMIT 1`, id.CompanyID, out.Phone).
			Scan(&out.CustomerName, &out.Address, &out.ZoneID, &out.Orders)
		if err == pgx.ErrNoRows {
			return nil
		}
		return err
	})
	return out, err
}

// checkOrder validates a sale's order type and delivery before anything posts; it returns the order
// type to store ("" for a till that does not use them).
func checkOrder(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, in *SaleInput) (string, error) {
	ot := in.OrderType
	if ot == "" {
		switch {
		case in.Delivery != nil:
			ot = OrderDelivery
		case in.TableID != uuid.Nil:
			ot = OrderDineIn
		}
	}
	switch ot {
	case "", OrderDineIn, OrderTakeaway, OrderDelivery:
	default:
		return "", apperr.Validation("bad_order_type", "order type is dine_in, takeaway or delivery")
	}
	if in.Covers < 0 {
		return "", apperr.Validation("bad_covers", "guests cannot be negative")
	}
	if in.TableID != uuid.Nil {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pos.tables WHERE id = $1 AND company_id = $2)`, in.TableID, companyID).Scan(&ok); err != nil {
			return "", err
		}
		if !ok {
			return "", apperr.Validation("table_not_found", "the table does not exist")
		}
	}
	hasCOD := false
	for _, t := range in.Tenders {
		if t.Method == TenderCOD {
			hasCOD = true
		}
	}
	if ot != OrderDelivery {
		if in.Delivery != nil {
			return "", apperr.Validation("bad_order_type", "delivery details belong to a delivery order")
		}
		if hasCOD {
			return "", apperr.Validation("bad_payment_method", "cash on delivery is only for delivery orders")
		}
		return ot, nil
	}
	d := in.Delivery
	if d == nil {
		return "", apperr.Validation("delivery_required", "a delivery order needs the customer's phone and address")
	}
	d.Phone, d.Address, d.CustomerName = strings.TrimSpace(d.Phone), strings.TrimSpace(d.Address), strings.TrimSpace(d.CustomerName)
	if d.Phone == "" {
		return "", apperr.Validation("phone_required", "a delivery needs the customer's phone number")
	}
	if d.Address == "" {
		return "", apperr.Validation("address_required", "a delivery needs the address")
	}
	if d.ZoneID != uuid.Nil {
		var active bool
		err := tx.QueryRow(ctx, `SELECT is_active FROM pos.delivery_zones WHERE id = $1 AND company_id = $2`, d.ZoneID, companyID).Scan(&active)
		if err == pgx.ErrNoRows || (err == nil && !active) {
			return "", apperr.Validation("zone_not_found", "the delivery zone does not exist or is switched off")
		}
		if err != nil {
			return "", err
		}
	}
	if d.RiderID != uuid.Nil {
		var active bool
		err := tx.QueryRow(ctx, `SELECT is_active FROM pos.riders WHERE id = $1 AND company_id = $2`, d.RiderID, companyID).Scan(&active)
		if err == pgx.ErrNoRows || (err == nil && !active) {
			return "", apperr.Validation("rider_not_found", "the rider does not exist or is switched off")
		}
		if err != nil {
			return "", err
		}
	}
	return ot, nil
}

// recordOrder stores the order type on the invoice and, for a delivery, its delivery row.
func recordOrder(ctx context.Context, tx pgx.Tx, id tenancy.Identity, sh Shift, in SaleInput, orderType string, res sales.SaleResult) error {
	if orderType == "" {
		return nil
	}
	var covers *int
	if in.Covers > 0 {
		covers = &in.Covers
	}
	if _, err := tx.Exec(ctx, `UPDATE sales.invoices SET order_type = $3, table_id = $4, covers = $5
		WHERE id = $1 AND doc_date = (SELECT k.doc_date FROM sales.invoice_keys k WHERE k.id = $1) AND company_id = $2`,
		res.ID, id.CompanyID, orderType, nullUUID(in.TableID), covers); err != nil {
		return err
	}
	if orderType != OrderDelivery {
		return nil
	}
	d := in.Delivery
	cod := dec.Zero
	for _, t := range in.Tenders {
		if t.Method == TenderCOD {
			cod = cod.Add(dec.Money(t.Amount))
		}
	}
	charge := dec.Zero
	if d.ZoneID != uuid.Nil {
		var zoneItem uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT item_id FROM pos.delivery_zones WHERE id = $1`, d.ZoneID).Scan(&zoneItem); err != nil {
			return err
		}
		for _, l := range res.Lines {
			if l.ItemID == zoneItem {
				charge = charge.Add(l.LineTotal).Add(l.TaxAmount)
			}
		}
	}
	// A rider named at the till may still wait for the food: the order stays preparing until dispatched.
	status := "preparing"
	var outAt *time.Time
	delID := ids.New()
	if _, err := tx.Exec(ctx, `
		INSERT INTO pos.deliveries (id, tenant_id, company_id, invoice_id, doc_no, shift_id, customer_id, customer_name, phone, address,
			zone_id, rider_id, charge, total, cod_amount, status, notes, out_at, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19)`,
		delID, id.TenantID, id.CompanyID, res.ID, res.DocNo, sh.ID, nullUUID(in.CustomerID), d.CustomerName, d.Phone, d.Address,
		nullUUID(d.ZoneID), nullUUID(d.RiderID), charge, res.Total, cod, status, nullStr(strings.TrimSpace(d.Notes)), outAt, nullUUID(id.UserID)); err != nil {
		return err
	}
	return record(ctx, tx, SrcDelivery, delID, audit.ActionCreate, EventDeliveryChanged, map[string]any{
		"delivery_id": delID, "invoice_id": res.ID, "status": status, "cod_amount": cod.String(),
	})
}

// DeliveryAction moves an order along: dispatch (with a rider), delivered, or returned (the receipt is
// voided in the same transaction; a reason is required).
type DeliveryAction struct {
	Action        string    `json:"action"` // dispatch, delivered, returned
	RiderID       uuid.UUID `json:"rider_id"`
	Reason        string    `json:"reason"`
	OverrideToken string    `json:"override_token"`
}

// MoveDelivery applies an action to a delivery.
func (s *Service) MoveDelivery(ctx context.Context, deliveryID uuid.UUID, in DeliveryAction) (Delivery, error) {
	var out Delivery
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		var status string
		var riderID *uuid.UUID
		var invoiceID uuid.UUID
		err = tx.QueryRow(ctx, `SELECT status, rider_id, invoice_id FROM pos.deliveries WHERE id = $1 AND company_id = $2 FOR UPDATE`,
			deliveryID, id.CompanyID).Scan(&status, &riderID, &invoiceID)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("delivery")
		}
		if err != nil {
			return err
		}
		switch in.Action {
		case "dispatch":
			if status != "preparing" && status != "out" {
				return apperr.Conflict("bad_status", "a %s order cannot be sent out", status)
			}
			rider := in.RiderID
			if rider == uuid.Nil && riderID != nil {
				rider = *riderID
			}
			if rider == uuid.Nil {
				return apperr.Validation("rider_required", "choose the rider who takes the order")
			}
			var active bool
			err := tx.QueryRow(ctx, `SELECT is_active FROM pos.riders WHERE id = $1 AND company_id = $2`, rider, id.CompanyID).Scan(&active)
			if err == pgx.ErrNoRows || (err == nil && !active) {
				return apperr.Validation("rider_not_found", "the rider does not exist or is switched off")
			}
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE pos.deliveries SET status = 'out', rider_id = $2, out_at = coalesce(out_at, now()), updated_at = now() WHERE id = $1`,
				deliveryID, rider); err != nil {
				return err
			}
		case "delivered":
			if status != "out" {
				return apperr.Conflict("bad_status", "only an order that is out can be delivered (this one is %s)", status)
			}
			if _, err := tx.Exec(ctx, `UPDATE pos.deliveries SET status = 'delivered', delivered_at = now(), updated_at = now() WHERE id = $1`, deliveryID); err != nil {
				return err
			}
		case "returned":
			if status != "preparing" && status != "out" {
				return apperr.Conflict("bad_status", "a %s order cannot come back", status)
			}
			in.Reason = strings.TrimSpace(in.Reason)
			if in.Reason == "" {
				return apperr.Validation("reason_required", "say why the order came back")
			}
			// The food and the money (cash on delivery included) come back with the receipt's void.
			if err := s.undoSaleTx(ctx, tx, VoidInput{InvoiceID: invoiceID, Reason: "Delivery returned: " + in.Reason, OverrideToken: in.OverrideToken}); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE pos.deliveries SET status = 'returned', returned_at = now(), return_reason = $2, updated_at = now() WHERE id = $1`,
				deliveryID, in.Reason); err != nil {
				return err
			}
		default:
			return apperr.Validation("bad_action", "action is dispatch, delivered or returned")
		}
		if err := foodpandaDelivery(ctx, tx, id, invoiceID, in.Action); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+deliveryCols+`
			FROM pos.deliveries d LEFT JOIN pos.delivery_zones z ON z.id = d.zone_id LEFT JOIN pos.riders r ON r.id = d.rider_id
			WHERE d.id = $1`, deliveryID)
		if err != nil {
			return err
		}
		if out, err = pgx.CollectExactlyOneRow(rows, scanDelivery); err != nil {
			return err
		}
		return record(ctx, tx, SrcDelivery, deliveryID, audit.ActionUpdate, EventDeliveryChanged, map[string]any{
			"delivery_id": deliveryID, "action": in.Action, "status": out.Status,
		})
	})
	return out, err
}

// SettleInput hands a rider's cash in at a till.
type SettleInput struct {
	ShiftID uuid.UUID `json:"shift_id"`
}

// Settlement is what a rider handed in.
type Settlement struct {
	RiderID    uuid.UUID    `json:"rider_id"`
	Amount     dec.Decimal  `json:"amount"`
	Orders     int          `json:"orders"`
	Movement   CashMovement `json:"movement"`
	DrawerCash dec.Decimal  `json:"drawer_cash"`
}

// SettleRider puts the cash on delivery of a rider's delivered, unsettled orders into a till's drawer:
// a cash-in movement from Cash with Riders (debit cash, credit Cash with Riders).
func (s *Service) SettleRider(ctx context.Context, riderID uuid.UUID, in SettleInput) (Settlement, error) {
	out := Settlement{RiderID: riderID}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		var name string
		err = tx.QueryRow(ctx, `SELECT name FROM pos.riders WHERE id = $1 AND company_id = $2 FOR UPDATE`, riderID, id.CompanyID).Scan(&name)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("rider")
		}
		if err != nil {
			return err
		}
		var delIDs []uuid.UUID
		var docs []string
		rows, err := tx.Query(ctx, `SELECT id, doc_no, cod_amount FROM pos.deliveries
			WHERE rider_id = $1 AND company_id = $2 AND status = 'delivered' AND settled_at IS NULL ORDER BY created_at FOR UPDATE`, riderID, id.CompanyID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var did uuid.UUID
			var doc string
			var cod dec.Decimal
			if err := rows.Scan(&did, &doc, &cod); err != nil {
				rows.Close()
				return err
			}
			delIDs, docs = append(delIDs, did), append(docs, doc)
			out.Amount = out.Amount.Add(cod)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(delIDs) == 0 {
			return apperr.Conflict("nothing_to_settle", "%s has no delivered orders to settle", name)
		}
		out.Orders = len(delIDs)
		var movementID *uuid.UUID
		if out.Amount.IsPositive() {
			riderAcc, err := acct.AccountForRole(ctx, tx, id.CompanyID, acct.RoleRiderCash)
			if err != nil {
				return err
			}
			reason := "Rider " + name + ": " + strings.Join(docs, ", ")
			if len(reason) > 200 {
				reason = reason[:200]
			}
			if out.Movement, err = moveCashTx(ctx, tx, CashMovementInput{ShiftID: in.ShiftID, Kind: "in", AccountID: riderAcc, Reason: reason},
				out.Amount, SrcDelivery, riderID); err != nil {
				return err
			}
			out.DrawerCash = out.Movement.DrawerCash
			movementID = &out.Movement.ID
		}
		if _, err := tx.Exec(ctx, `UPDATE pos.deliveries SET settled_at = now(), settled_movement_id = $2, updated_at = now() WHERE id = ANY($1)`,
			delIDs, movementID); err != nil {
			return err
		}
		return record(ctx, tx, SrcDelivery, riderID, audit.ActionPost, EventRiderSettled, map[string]any{
			"rider_id": riderID, "amount": out.Amount.String(), "orders": out.Orders, "shift_id": in.ShiftID,
		})
	})
	return out, err
}
