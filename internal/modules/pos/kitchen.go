package pos

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Kitchens (R4, ADR-0041). Stations with routes by item or category; tickets kept on the server, numbered per
// company and business day; each line has a station and a status (new → preparing → ready → served). Taking back
// a dish the kitchen already has needs pos.kitchen.void (or a supervisor's approval) and is logged.

const (
	// PermKitchenView sees the Kitchen Display.
	PermKitchenView = "pos.kitchen.view"
	// PermKitchenSend sends tickets from the till.
	PermKitchenSend = "pos.kitchen.send"
	// PermKitchenPrepare moves lines along on the Kitchen Display.
	PermKitchenPrepare = "pos.kitchen.prepare"
	// PermKitchenVoid takes back a dish the kitchen already has.
	PermKitchenVoid = "pos.kitchen.void"
	// PermKitchenSetup sets up stations and their routes.
	PermKitchenSetup = "pos.kitchen.setup"

	SrcKitchen          = "pos.kitchen"
	EventKitchenSent    = "pos.kitchen.sent"
	EventKitchenMoved   = "pos.kitchen.moved"
	EventKitchenVoided  = "pos.kitchen.voided"
	EventKitchenStation = "pos.kitchen.station_saved"
)

var kitchenOrder = map[string]int{"new": 0, "preparing": 1, "ready": 2, "served": 3}

// Station is a kitchen station with the categories and items routed to it.
type Station struct {
	ID          uuid.UUID   `json:"id"`
	Name        string      `json:"name"`
	Sort        int         `json:"sort"`
	IsActive    bool        `json:"is_active"`
	CategoryIDs []uuid.UUID `json:"category_ids"`
	ItemIDs     []uuid.UUID `json:"item_ids"`
}

// StationInput creates or changes a station; the routes replace the station's routes. A category or item routed
// to another station moves here.
type StationInput struct {
	Name        string      `json:"name"`
	Sort        int         `json:"sort"`
	IsActive    *bool       `json:"is_active"`
	CategoryIDs []uuid.UUID `json:"category_ids"`
	ItemIDs     []uuid.UUID `json:"item_ids"`
}

// KitchenLineInput is one dish sent from the till.
type KitchenLineInput struct {
	ItemID uuid.UUID   `json:"item_id"`
	Name   string      `json:"name"`
	Detail string      `json:"detail"`
	Qty    dec.Decimal `json:"qty"`
	UOM    string      `json:"uom"`
}

// TicketInput sends new dishes to the kitchen.
type TicketInput struct {
	ShiftID   uuid.UUID          `json:"shift_id"`
	TableID   uuid.UUID          `json:"table_id"`
	Label     string             `json:"label"`
	OrderType string             `json:"order_type"`
	Covers    int                `json:"covers"`
	Lines     []KitchenLineInput `json:"lines"`

	// agreed and due are set for an order accepted already (Foodpanda): it does not wait, and has its own time.
	agreed bool
	due    *time.Time
}

// KitchenLine is a dish on a ticket.
type KitchenLine struct {
	ID          uuid.UUID   `json:"id"`
	LineNo      int         `json:"line_no"`
	StationID   *uuid.UUID  `json:"station_id"`
	StationName string      `json:"station_name"`
	ItemID      *uuid.UUID  `json:"item_id"`
	Name        string      `json:"name"`
	Detail      string      `json:"detail"`
	Qty         dec.Decimal `json:"qty"`
	UOM         string      `json:"uom"`
	VoidedQty   dec.Decimal `json:"voided_qty"`
	Status      string      `json:"status"`
	StartedAt   *time.Time  `json:"started_at"`
	ReadyAt     *time.Time  `json:"ready_at"`
	ServedAt    *time.Time  `json:"served_at"`
	// RejectReason is why the kitchen refused the dish; RejectUnread while the till has not read it.
	RejectReason string `json:"reject_reason"`
	RejectUnread bool   `json:"reject_unread"`
}

// Ticket is a kitchen ticket with its lines.
type Ticket struct {
	ID           uuid.UUID     `json:"id"`
	TicketNo     int           `json:"ticket_no"`
	BusinessDate string        `json:"business_date"`
	TerminalID   uuid.UUID     `json:"terminal_id"`
	TableID      *uuid.UUID    `json:"table_id"`
	TableCode    string        `json:"table_code"`
	Label        string        `json:"label"`
	OrderType    string        `json:"order_type"`
	Covers       int           `json:"covers"`
	CreatedAt    time.Time     `json:"created_at"`
	CreatedBy    string        `json:"created_by"`
	State        string        `json:"state"` // pending, accepted, rejected
	DueAt        *time.Time    `json:"due_at"`
	AlertMinutes int           `json:"alert_minutes"`
	CanAccept    bool          `json:"can_accept"` // the caller may accept or refuse this order
	CanReject    bool          `json:"can_reject"`
	Lines        []KitchenLine `json:"lines"`
}

// LineStatusInput moves dishes along on the Kitchen Display.
type LineStatusInput struct {
	LineIDs []uuid.UUID `json:"line_ids"`
	Status  string      `json:"status"`
}

// KitchenVoidInput takes back some or all of a dish the kitchen already has.
type KitchenVoidInput struct {
	Qty           dec.Decimal `json:"qty"`
	Reason        string      `json:"reason"`
	OverrideToken string      `json:"override_token"`
}

// SaveStation creates (stationID = Nil) or changes a station and its routes.
func (s *Service) SaveStation(ctx context.Context, stationID uuid.UUID, in StationInput) (Station, error) {
	var out Station
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return out, apperr.Validation("name_required", "give the station a name, for example Kitchen or Bar")
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		action := audit.ActionUpdate
		if stationID == uuid.Nil {
			action = audit.ActionCreate
			stationID = ids.New()
			if _, err := tx.Exec(ctx, `INSERT INTO pos.kitchen_stations (id, tenant_id, company_id, name, sort, is_active) VALUES ($1, $2, $3, $4, $5, $6)`,
				stationID, id.TenantID, id.CompanyID, in.Name, in.Sort, activeFlag(in.IsActive)); err != nil {
				return dupSetup(err, "station")
			}
		} else {
			tag, err := tx.Exec(ctx, `UPDATE pos.kitchen_stations SET name = $3, sort = $4, is_active = $5, updated_at = now() WHERE id = $1 AND company_id = $2`,
				stationID, id.CompanyID, in.Name, in.Sort, activeFlag(in.IsActive))
			if err != nil {
				return dupSetup(err, "station")
			}
			if tag.RowsAffected() == 0 {
				return apperr.NotFound("kitchen station")
			}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM pos.kitchen_routes WHERE station_id = $1
			OR (company_id = $2 AND (category_id = ANY($3) OR item_id = ANY($4)))`, stationID, id.CompanyID, in.CategoryIDs, in.ItemIDs); err != nil {
			return err
		}
		for _, c := range in.CategoryIDs {
			if _, err := tx.Exec(ctx, `INSERT INTO pos.kitchen_routes (id, tenant_id, company_id, station_id, category_id)
				SELECT $1, $2, $3, $4, $5 WHERE EXISTS (SELECT 1 FROM inventory.item_categories WHERE id = $5)`, ids.New(), id.TenantID, id.CompanyID, stationID, c); err != nil {
				return err
			}
		}
		for _, it := range in.ItemIDs {
			if _, err := tx.Exec(ctx, `INSERT INTO pos.kitchen_routes (id, tenant_id, company_id, station_id, item_id)
				SELECT $1, $2, $3, $4, $5 WHERE EXISTS (SELECT 1 FROM inventory.items WHERE id = $5 AND company_id = $3)`, ids.New(), id.TenantID, id.CompanyID, stationID, it); err != nil {
				return err
			}
		}
		list, err := listStations(ctx, tx, id.CompanyID, stationID)
		if err != nil {
			return err
		}
		out = list[0]
		return record(ctx, tx, SrcKitchen, stationID, action, EventKitchenStation, map[string]any{
			"station_id": stationID, "name": in.Name, "categories": len(out.CategoryIDs), "items": len(out.ItemIDs),
		})
	})
	return out, err
}

// ListStations returns the company's kitchen stations with their routes.
func (s *Service) ListStations(ctx context.Context) ([]Station, error) {
	var out []Station
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		out, err = listStations(ctx, tx, id.CompanyID, uuid.Nil)
		return err
	})
	return out, err
}

func listStations(ctx context.Context, tx pgx.Tx, companyID, only uuid.UUID) ([]Station, error) {
	rows, err := tx.Query(ctx, `
		SELECT s.id, s.name, s.sort, s.is_active,
			coalesce(array_agg(r.category_id) FILTER (WHERE r.category_id IS NOT NULL), '{}'),
			coalesce(array_agg(r.item_id) FILTER (WHERE r.item_id IS NOT NULL), '{}')
		FROM pos.kitchen_stations s LEFT JOIN pos.kitchen_routes r ON r.station_id = s.id
		WHERE s.company_id = $1 AND ($2::uuid IS NULL OR s.id = $2)
		GROUP BY s.id ORDER BY s.sort, s.name`, companyID, nullUUID(only))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Station, error) {
		var x Station
		return x, r.Scan(&x.ID, &x.Name, &x.Sort, &x.IsActive, &x.CategoryIDs, &x.ItemIDs)
	})
}

// SendTicket numbers a kitchen ticket and routes each dish to its station: the item's own route, else its
// category's, else the first active station (none when the company has no stations).
func (s *Service) SendTicket(ctx context.Context, in TicketInput) (Ticket, error) {
	var out Ticket
	if len(in.Lines) == 0 {
		return out, apperr.Validation("lines_required", "nothing new to send to the kitchen")
	}
	for i := range in.Lines {
		l := &in.Lines[i]
		l.Name, l.Detail, l.UOM = strings.TrimSpace(l.Name), strings.TrimSpace(l.Detail), strings.TrimSpace(l.UOM)
		if l.Name == "" || !l.Qty.IsPositive() {
			return out, apperr.Validation("bad_line", "line %d needs a dish and a quantity above zero", i+1)
		}
	}
	switch in.OrderType {
	case "", OrderDineIn, OrderTakeaway, OrderDelivery:
	case OrderFoodpanda:
		if !in.agreed {
			return out, apperr.Validation("bad_order_type", "Foodpanda orders come from Foodpanda")
		}
	default:
		return out, apperr.Validation("bad_order_type", "order type is dine_in, takeaway or delivery")
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		sh, err := lockShift(ctx, tx, id.CompanyID, in.ShiftID, "FOR SHARE")
		if err != nil {
			return err
		}
		if err := requireOpen(sh); err != nil {
			return err
		}
		if in.TableID != uuid.Nil {
			var ok bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pos.tables WHERE id = $1 AND company_id = $2)`, in.TableID, id.CompanyID).Scan(&ok); err != nil {
				return err
			}
			if !ok {
				return apperr.Validation("table_not_found", "the table does not exist")
			}
		}
		gone, err := soldOut(ctx, tx, id.CompanyID)
		if err != nil {
			return err
		}
		for _, l := range in.Lines {
			if slices.Contains(gone, l.ItemID) {
				return apperr.Conflict("sold_out", "%s is sold out: take it off the order, or put it back on sale", l.Name)
			}
		}
		settings, err := loadOrderSettings(ctx, tx, id.CompanyID)
		if err != nil {
			return err
		}
		rule, state := settings.rule(in.OrderType), TicketAccepted
		due := dueAt(rule.PrepMinutes)
		if in.agreed {
			due = in.due
		} else if rule.Accept == AcceptManual {
			state, due = TicketPending, nil
		}
		// One numbering per company and day: the lock keeps two tills from taking the same number.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('pos.kitchen_tickets:' || $1::text))`, id.CompanyID); err != nil {
			return err
		}
		var no int
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(ticket_no), 0) + 1 FROM pos.kitchen_tickets WHERE company_id = $1 AND business_date = $2`,
			id.CompanyID, sh.BusinessDate).Scan(&no); err != nil {
			return err
		}
		ticketID := ids.New()
		var covers *int
		if in.Covers > 0 {
			covers = &in.Covers
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO pos.kitchen_tickets (id, tenant_id, company_id, business_date, ticket_no, terminal_id, shift_id, table_id, label, order_type, covers, created_by, state, due_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`,
			ticketID, id.TenantID, id.CompanyID, sh.BusinessDate, no, sh.TerminalID, sh.ID, nullUUID(in.TableID), strings.TrimSpace(in.Label),
			nullStr(in.OrderType), covers, nullUUID(id.UserID), state, due); err != nil {
			return err
		}
		var fallback *uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT id FROM pos.kitchen_stations WHERE company_id = $1 AND is_active ORDER BY sort, name LIMIT 1`, id.CompanyID).Scan(&fallback); err != nil && err != pgx.ErrNoRows {
			return err
		}
		for i, l := range in.Lines {
			station := fallback
			if l.ItemID != uuid.Nil {
				var routed *uuid.UUID
				err := tx.QueryRow(ctx, `
					SELECT r.station_id FROM pos.kitchen_routes r JOIN pos.kitchen_stations s ON s.id = r.station_id AND s.is_active
					WHERE r.company_id = $1 AND (r.item_id = $2 OR r.category_id = (SELECT category_id FROM inventory.items WHERE id = $2))
					ORDER BY (r.item_id IS NULL) LIMIT 1`, id.CompanyID, l.ItemID).Scan(&routed)
				if err != nil && err != pgx.ErrNoRows {
					return err
				}
				if routed != nil {
					station = routed
				}
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO pos.kitchen_lines (id, tenant_id, company_id, ticket_id, line_no, station_id, item_id, name, detail, qty, uom)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
				ids.New(), id.TenantID, id.CompanyID, ticketID, i+1, station, nullUUID(l.ItemID), l.Name, l.Detail, dec.Qty(l.Qty), l.UOM); err != nil {
				return err
			}
		}
		tickets, err := loadTickets(ctx, tx, id.CompanyID, ticketFilter{ticketID: ticketID})
		if err != nil {
			return err
		}
		out = tickets[0]
		return record(ctx, tx, SrcKitchen, ticketID, audit.ActionCreate, EventKitchenSent, map[string]any{
			"ticket_id": ticketID, "ticket_no": no, "lines": len(in.Lines), "table_id": nullUUID(in.TableID), "state": state,
		})
	})
	return out, err
}

type ticketFilter struct {
	ticketID  uuid.UUID
	stationID uuid.UUID
	unseen    bool // also tickets with a refused dish the till has not read
	served    bool // also tickets whose every line is served or voided (last 12 hours)
}

func loadTickets(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, f ticketFilter) ([]Ticket, error) {
	rows, err := tx.Query(ctx, `
		SELECT t.id, t.ticket_no, t.business_date::text, t.terminal_id, t.table_id, coalesce(tb.code, ''), t.label, coalesce(t.order_type, ''),
			coalesce(t.covers, 0), t.created_at, coalesce(u.full_name, ''),
			t.state, t.due_at, `+kitchenLineCols+`
		FROM pos.kitchen_tickets t
		JOIN pos.kitchen_lines l ON l.ticket_id = t.id
		LEFT JOIN pos.kitchen_stations s ON s.id = l.station_id
		LEFT JOIN pos.tables tb ON tb.id = t.table_id
		LEFT JOIN core.users u ON u.id = t.created_by
		WHERE t.company_id = $1
		  AND ($2::uuid IS NULL OR t.id = $2)
		  AND ($3::uuid IS NULL OR l.station_id = $3)
		  AND ($2::uuid IS NOT NULL OR t.created_at > now() - interval '12 hours')
		  AND ($2::uuid IS NOT NULL OR $4 OR EXISTS (
		        SELECT 1 FROM pos.kitchen_lines o WHERE o.ticket_id = t.id AND o.status IN ('new', 'preparing', 'ready')
		          AND ($3::uuid IS NULL OR o.station_id = $3))
		       OR ($5 AND EXISTS (SELECT 1 FROM pos.kitchen_lines o WHERE o.ticket_id = t.id AND o.rejected_at IS NOT NULL AND o.reject_seen_at IS NULL)))
		ORDER BY t.created_at, t.id, l.line_no
		LIMIT 2000`, companyID, nullUUID(f.ticketID), nullUUID(f.stationID), f.served, f.unseen)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Ticket
	for rows.Next() {
		var t Ticket
		var l KitchenLine
		if err := rows.Scan(&t.ID, &t.TicketNo, &t.BusinessDate, &t.TerminalID, &t.TableID, &t.TableCode, &t.Label, &t.OrderType, &t.Covers, &t.CreatedAt, &t.CreatedBy, &t.State, &t.DueAt,
			&l.ID, &l.LineNo, &l.StationID, &l.StationName, &l.ItemID, &l.Name, &l.Detail, &l.Qty, &l.UOM, &l.VoidedQty, &l.Status,
			&l.StartedAt, &l.ReadyAt, &l.ServedAt, &l.RejectReason, &l.RejectUnread); err != nil {
			return nil, err
		}
		if n := len(out); n > 0 && out[n-1].ID == t.ID {
			out[n-1].Lines = append(out[n-1].Lines, l)
			continue
		}
		t.Lines = []KitchenLine{l}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ListTickets returns the Kitchen Display: tickets of the last 12 hours with a dish still to cook or serve
// (at one station when stationID is set; served = true also lists finished tickets).
func (s *Service) ListTickets(ctx context.Context, stationID uuid.UUID, served bool) ([]Ticket, error) {
	var out []Ticket
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		d, err := newDecider(ctx, tx, id)
		if err != nil {
			return err
		}
		out, err = loadTickets(ctx, tx, id.CompanyID, ticketFilter{stationID: stationID, served: served})
		d.mark(out)
		return err
	})
	return out, err
}

// GetTicket returns one ticket with every line.
func (s *Service) GetTicket(ctx context.Context, ticketID uuid.UUID) (Ticket, error) {
	var out Ticket
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		list, err := loadTickets(ctx, tx, id.CompanyID, ticketFilter{ticketID: ticketID})
		if err != nil {
			return err
		}
		if len(list) == 0 {
			return apperr.NotFound("kitchen ticket")
		}
		out = list[0]
		return nil
	})
	return out, err
}

// MoveLines sets the status of dishes on the Kitchen Display. A dish moves forward only (new → preparing →
// ready → served; any step may be skipped); a voided dish does not move, and an order that waits is accepted first.
// Whoever takes orders may mark a ready dish served, without pos.kitchen.prepare.
func (s *Service) MoveLines(ctx context.Context, in LineStatusInput) ([]KitchenLine, error) {
	var out []KitchenLine
	target, ok := kitchenOrder[in.Status]
	if !ok || in.Status == "new" {
		return out, apperr.Validation("bad_status", "status is preparing, ready or served")
	}
	if len(in.LineIDs) == 0 {
		return out, apperr.Validation("lines_required", "choose the dishes to move")
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		cook := id.Can(PermKitchenPrepare)
		if !cook && in.Status != "served" {
			return apperr.Forbidden("prepare_not_allowed", "only the kitchen can do this")
		}
		rows, err := tx.Query(ctx, `SELECT l.id, l.status, t.state FROM pos.kitchen_lines l JOIN pos.kitchen_tickets t ON t.id = l.ticket_id
			WHERE l.id = ANY($1) AND l.company_id = $2 ORDER BY l.id FOR UPDATE OF l`, in.LineIDs, id.CompanyID)
		if err != nil {
			return err
		}
		type cur struct {
			id     uuid.UUID
			status string
			state  string
		}
		var lines []cur
		for rows.Next() {
			var c cur
			if err := rows.Scan(&c.id, &c.status, &c.state); err != nil {
				rows.Close()
				return err
			}
			lines = append(lines, c)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(lines) != len(in.LineIDs) {
			return apperr.NotFound("kitchen line")
		}
		var moved []uuid.UUID
		for _, c := range lines {
			if c.status == "voided" || kitchenOrder[c.status] >= target {
				continue
			}
			if c.state == TicketPending {
				return apperr.Conflict("not_accepted", "accept the order first")
			}
			if !cook && c.status != "ready" {
				return apperr.Conflict("not_ready", "the kitchen has not finished this dish")
			}
			moved = append(moved, c.id)
		}
		if len(moved) > 0 {
			if _, err := tx.Exec(ctx, `
				UPDATE pos.kitchen_lines SET status = $2, updated_at = now(),
					started_at = CASE WHEN started_at IS NULL THEN now() ELSE started_at END,
					ready_at = CASE WHEN $3 >= 2 AND ready_at IS NULL THEN now() ELSE ready_at END,
					served_at = CASE WHEN $3 >= 3 THEN now() ELSE served_at END
				WHERE id = ANY($1)`, moved, in.Status, target); err != nil {
				return err
			}
			if err := record(ctx, tx, SrcKitchen, moved[0], audit.ActionUpdate, EventKitchenMoved, map[string]any{"line_ids": moved, "status": in.Status}); err != nil {
				return err
			}
			if err := foodpandaReady(ctx, tx, id, moved); err != nil {
				return err
			}
		}
		out, err = linesByID(ctx, tx, in.LineIDs)
		return err
	})
	if err == nil {
		WakeFoodpanda()
	}
	return out, err
}

const kitchenLineCols = `l.id, l.line_no, l.station_id, coalesce(s.name, ''), l.item_id, l.name, l.detail, l.qty, l.uom, l.voided_qty, l.status,
			l.started_at, l.ready_at, l.served_at, coalesce(l.reject_reason, ''), l.rejected_at IS NOT NULL AND l.reject_seen_at IS NULL`

func scanKitchenLine(r pgx.CollectableRow) (KitchenLine, error) {
	var l KitchenLine
	return l, r.Scan(&l.ID, &l.LineNo, &l.StationID, &l.StationName, &l.ItemID, &l.Name, &l.Detail, &l.Qty, &l.UOM, &l.VoidedQty, &l.Status, &l.StartedAt, &l.ReadyAt, &l.ServedAt, &l.RejectReason, &l.RejectUnread)
}

// VoidKitchenLine takes back qty of a dish the kitchen already has (all of what is left when qty is zero). It
// needs pos.kitchen.void or a supervisor's approval, and a reason; the kitchen_voids log keeps who, why and how
// far the kitchen had got. No approval is needed for a dish nobody has started when its order still waits to be
// accepted, or when the order type's rule allows free changes.
func (s *Service) VoidKitchenLine(ctx context.Context, lineID uuid.UUID, in KitchenVoidInput) (KitchenLine, error) {
	var out KitchenLine
	in.Reason = strings.TrimSpace(in.Reason)
	if in.Reason == "" {
		return out, apperr.Validation("reason_required", "say why the dish is taken back")
	}
	if in.Qty.IsNegative() {
		return out, apperr.Validation("bad_qty", "the quantity cannot be negative")
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		var qty, voided dec.Decimal
		var status, state, orderType string
		err = tx.QueryRow(ctx, `SELECT l.qty, l.voided_qty, l.status, t.state, coalesce(t.order_type, '')
			FROM pos.kitchen_lines l JOIN pos.kitchen_tickets t ON t.id = l.ticket_id WHERE l.id = $1 AND l.company_id = $2 FOR UPDATE OF l`, lineID, id.CompanyID).
			Scan(&qty, &voided, &status, &state, &orderType)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("kitchen line")
		}
		if err != nil {
			return err
		}
		if orderType == OrderFoodpanda {
			return errFoodpandaAccepted
		}
		left := qty.Sub(voided)
		take := dec.Qty(in.Qty)
		if take.IsZero() {
			take = left
		}
		if !left.IsPositive() || take.GreaterThan(left) {
			return apperr.Conflict("over_void", "only %s of this dish is left to take back", left.String())
		}
		settings, err := loadOrderSettings(ctx, tx, id.CompanyID)
		if err != nil {
			return err
		}
		var approval *auth.Override
		if status != "new" || (state != TicketPending && !settings.rule(orderType).FreeChange) {
			if approval, err = checkOrOverride(ctx, tx, PermKitchenVoid, in.OverrideToken, lineID, dec.Zero,
				"override_required", "taking back a dish the kitchen already has needs a supervisor's approval"); err != nil {
				return err
			}
		}
		var approvedBy, overrideID *uuid.UUID
		if approval != nil {
			approvedBy, overrideID = &approval.SupervisorID, &approval.ID
		}
		wasted, err := voidLine(ctx, tx, id, lineID, take, status, in.Reason, approvedBy, overrideID)
		if err != nil {
			return err
		}
		// An order that waited and has nothing left has nobody to accept it.
		if _, err := tx.Exec(ctx, `UPDATE pos.kitchen_tickets t SET state = 'rejected', decided_at = now(), decided_by = $2
			WHERE t.id = (SELECT ticket_id FROM pos.kitchen_lines WHERE id = $1) AND t.state = 'pending'
			  AND NOT EXISTS (SELECT 1 FROM pos.kitchen_lines l WHERE l.ticket_id = t.id AND l.status <> 'voided')`, lineID, nullUUID(id.UserID)); err != nil {
			return err
		}
		lines, err := linesByID(ctx, tx, []uuid.UUID{lineID})
		if err != nil {
			return err
		}
		out = lines[0]
		return record(ctx, tx, SrcKitchen, lineID, audit.ActionCancel, EventKitchenVoided, map[string]any{
			"line_id": lineID, "qty": take.String(), "write_off": wasted, "reason": in.Reason, "status_at_void": status, "approved_by": approvedBy,
		})
	})
	return out, err
}

// voidLine takes qty of a dish off its ticket, logs it and writes off what was already cooked.
func voidLine(ctx context.Context, tx pgx.Tx, id tenancy.Identity, lineID uuid.UUID, qty dec.Decimal, status, reason string, approvedBy, overrideID *uuid.UUID) (string, error) {
	if _, err := tx.Exec(ctx, `
		INSERT INTO pos.kitchen_voids (id, tenant_id, company_id, line_id, qty, reason, status_at_void, voided_by, approved_by, override_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		ids.New(), id.TenantID, id.CompanyID, lineID, qty, reason, status, nullUUID(id.UserID), approvedBy, overrideID); err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `UPDATE pos.kitchen_lines SET voided_qty = voided_qty + $2,
		status = CASE WHEN voided_qty + $2 >= qty THEN 'voided' ELSE status END, updated_at = now() WHERE id = $1`, lineID, qty); err != nil {
		return "", err
	}
	return wasteCooked(ctx, tx, lineID, qty, status, reason)
}

// wasteCooked writes off the ingredients of a dish that was already cooked when it was taken back: it was not
// sold, but the food is gone. Dishes made to order only; a bottle goes back to the fridge. It returns the
// write-off's number, empty when there is none. A refusal (stock short in a company that does not allow it, no
// recipe) must not keep the dish on the bill, so it leaves the stock as it is.
func wasteCooked(ctx context.Context, tx pgx.Tx, lineID uuid.UUID, qty dec.Decimal, status, reason string) (string, error) {
	if status != "ready" && status != "served" {
		return "", nil
	}
	var in inventory.AdjustInput
	var itemID uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT k.company_id, t.warehouse_id, k.business_date, i.id,
		       coalesce((SELECT r.code FROM inventory.reason_codes r WHERE r.company_id = k.company_id AND r.kind = 'waste' ORDER BY r.code = 'WASTE' DESC, r.code LIMIT 1), '')
		FROM pos.kitchen_lines l JOIN pos.kitchen_tickets k ON k.id = l.ticket_id JOIN pos.terminals t ON t.id = k.terminal_id
		JOIN inventory.items i ON i.id = l.item_id AND i.item_type = 'combo'
		WHERE l.id = $1`, lineID).Scan(&in.CompanyID, &in.WarehouseID, &in.Date, &itemID, &in.ReasonCode)
	if err == pgx.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	in.Notes = "Cooked, then taken back: " + reason
	in.Lines = []inventory.AdjustLine{{ItemID: itemID, Qty: qty}}
	sp, err := tx.Begin(ctx)
	if err != nil {
		return "", err
	}
	doc, err := inventory.WriteOffTx(ctx, sp, in)
	if err != nil {
		var refused *apperr.Error
		if errors.As(err, &refused) && refused.Status < 500 {
			return "", sp.Rollback(ctx)
		}
		return "", err
	}
	return doc.DocNo, sp.Commit(ctx)
}
