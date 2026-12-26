package pos

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// The order flow of a restaurant. Each order type says whether an order waits to be accepted before it is cooked,
// how long it is given, and which roles may accept or refuse it. The kitchen can refuse a dish with a reason, take
// a step back, and mark a dish sold out; the till reads all of it from the order board.

const (
	// PermKitchenAccept accepts orders that wait; the order type's roles can narrow it.
	PermKitchenAccept = "pos.kitchen.accept"
	// PermKitchenReject refuses an order or a dish; the order type's roles can narrow it.
	PermKitchenReject = "pos.kitchen.reject"
	// PermKitchenSoldOut marks dishes sold out and puts them back.
	PermKitchenSoldOut = "pos.kitchen.sold_out"

	TicketPending  = "pending"
	TicketAccepted = "accepted"
	TicketRejected = "rejected"

	AcceptAuto   = "auto"
	AcceptManual = "manual"

	SrcOrderSettings        = "pos.order_settings"
	EventOrderSettingsSaved = "pos.order_settings.saved"
	EventTicketDecided      = "pos.kitchen.decided"
	EventKitchenRecalled    = "pos.kitchen.recalled"
	EventSoldOut            = "pos.item.sold_out"
	EventTableMoved         = "pos.table.moved"

	// recallMinutes is how long a served dish can be brought back to the Kitchen Display.
	recallMinutes = 60
)

// OrderRule is how orders of one type are handled.
type OrderRule struct {
	OrderType string `json:"order_type"` // dine_in, takeaway, delivery
	// Accept is auto (cooked at once) or manual (waits until someone accepts it).
	Accept string `json:"accept"`
	// PrepMinutes is the time an order is given when nobody says otherwise; 0 gives none.
	PrepMinutes int `json:"prep_minutes"`
	// AlertMinutes is how long an order may wait before the screens show it as late.
	AlertMinutes int `json:"alert_minutes"`
	// FreeChange lets the till take a dish back without approval while nobody has started cooking it.
	FreeChange bool `json:"free_change"`
	// AcceptRoles and RejectRoles narrow who may decide; empty means everyone who holds the permission.
	AcceptRoles []uuid.UUID `json:"accept_roles"`
	RejectRoles []uuid.UUID `json:"reject_roles"`
}

// RoleRef names a role that can be chosen in a rule.
type RoleRef struct {
	ID        uuid.UUID `json:"id"`
	Name      string    `json:"name"`
	CanAccept bool      `json:"can_accept"`
	CanReject bool      `json:"can_reject"`
}

// OrderSettings are the company's rules and reasons. Roles is read-only.
type OrderSettings struct {
	Rules         []OrderRule `json:"rules"`
	RejectReasons []string    `json:"reject_reasons"`
	VoidReasons   []string    `json:"void_reasons"`
	Roles         []RoleRef   `json:"roles"`
}

// OrderSettingsInput replaces the settings.
type OrderSettingsInput struct {
	Rules         []OrderRule `json:"rules"`
	RejectReasons []string    `json:"reject_reasons"`
	VoidReasons   []string    `json:"void_reasons"`
}

var orderTypes = []string{OrderDineIn, OrderTakeaway, OrderDelivery, OrderFoodpanda}

// errFoodpandaAccepted: Foodpanda takes no refusal after the acceptance, and its order is sold and paid as a whole.
var errFoodpandaAccepted = apperr.Conflict("foodpanda_accepted", "this Foodpanda order is accepted: call Foodpanda to change or cancel it, and it changes here by itself")

func defaultOrderSettings() OrderSettings {
	out := OrderSettings{
		RejectReasons: []string{"Sold out", "Kitchen too busy", "Closing soon", "Cannot make it that way"},
		VoidReasons:   []string{"Customer changed their mind", "Entered by mistake", "Took too long", "Not good enough"},
	}
	for _, t := range orderTypes {
		out.Rules = append(out.Rules, defaultRule(t))
	}
	return out
}

// defaultRule cooks what the restaurant's own staff take at once. A Foodpanda order waits for a person: accepting it
// is a promise to somebody outside.
func defaultRule(orderType string) OrderRule {
	r := OrderRule{OrderType: orderType, Accept: AcceptAuto, PrepMinutes: 20, AlertMinutes: 5, AcceptRoles: []uuid.UUID{}, RejectRoles: []uuid.UUID{}}
	if orderType == OrderFoodpanda {
		r.Accept, r.AlertMinutes = AcceptManual, 2
	}
	return r
}

// allRules adds the rule of an order type that was not there yet when the settings were saved.
func allRules(rules []OrderRule) []OrderRule {
	for _, t := range orderTypes {
		if !slices.ContainsFunc(rules, func(r OrderRule) bool { return r.OrderType == t }) {
			rules = append(rules, defaultRule(t))
		}
	}
	return rules
}

func (o OrderSettings) rule(orderType string) OrderRule {
	for _, r := range o.Rules {
		if r.OrderType == orderType {
			return r
		}
	}
	return OrderRule{OrderType: orderType, Accept: AcceptAuto} // a till that does not use order types
}

func loadOrderSettings(ctx context.Context, tx pgx.Tx, companyID uuid.UUID) (OrderSettings, error) {
	out := defaultOrderSettings()
	var rules []byte
	err := tx.QueryRow(ctx, `SELECT rules, reject_reasons, void_reasons FROM pos.order_settings WHERE company_id = $1`, companyID).
		Scan(&rules, &out.RejectReasons, &out.VoidReasons)
	if err == pgx.ErrNoRows {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	out.Rules = nil
	if err := json.Unmarshal(rules, &out.Rules); err != nil {
		return out, err
	}
	out.Rules = allRules(out.Rules)
	return out, nil
}

// GetOrderSettings returns the rules, the reasons and the roles a rule can name.
func (s *Service) GetOrderSettings(ctx context.Context) (OrderSettings, error) {
	var out OrderSettings
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		if out, err = loadOrderSettings(ctx, tx, id.CompanyID); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT r.id, r.name, coalesce(bool_or(p.permission IN ('*', $1)), false), coalesce(bool_or(p.permission IN ('*', $2)), false)
			FROM core.roles r LEFT JOIN core.role_permissions p ON p.role_id = r.id
			GROUP BY r.id, r.name ORDER BY r.name`, PermKitchenAccept, PermKitchenReject)
		if err != nil {
			return err
		}
		out.Roles, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (RoleRef, error) {
			var x RoleRef
			return x, r.Scan(&x.ID, &x.Name, &x.CanAccept, &x.CanReject)
		})
		return err
	})
	return out, err
}

func cleanReasons(in []string) ([]string, error) {
	out := []string{}
	for _, r := range in {
		if r = strings.TrimSpace(r); r == "" || slices.Contains(out, r) {
			continue
		}
		if len([]rune(r)) > 80 {
			return nil, apperr.Validation("reason_too_long", "a reason has at most 80 letters")
		}
		out = append(out, r)
	}
	if len(out) == 0 || len(out) > 12 {
		return nil, apperr.Validation("bad_reasons", "give between 1 and 12 reasons")
	}
	return out, nil
}

// SaveOrderSettings replaces the company's rules and reasons.
func (s *Service) SaveOrderSettings(ctx context.Context, in OrderSettingsInput) (OrderSettings, error) {
	var out OrderSettings
	var err error
	if in.RejectReasons, err = cleanReasons(in.RejectReasons); err != nil {
		return out, err
	}
	if in.VoidReasons, err = cleanReasons(in.VoidReasons); err != nil {
		return out, err
	}
	seen := map[string]bool{}
	var roleIDs []uuid.UUID
	for i := range in.Rules {
		r := &in.Rules[i]
		if !slices.Contains(orderTypes, r.OrderType) || seen[r.OrderType] {
			return out, apperr.Validation("bad_order_type", "give one rule each for dine_in, takeaway and delivery")
		}
		seen[r.OrderType] = true
		if r.Accept != AcceptAuto && r.Accept != AcceptManual {
			return out, apperr.Validation("bad_accept", "accept is auto or manual")
		}
		if r.PrepMinutes < 0 || r.PrepMinutes > 240 || r.AlertMinutes < 0 || r.AlertMinutes > 240 {
			return out, apperr.Validation("bad_minutes", "minutes are between 0 and 240")
		}
		if r.AcceptRoles == nil {
			r.AcceptRoles = []uuid.UUID{}
		}
		if r.RejectRoles == nil {
			r.RejectRoles = []uuid.UUID{}
		}
		roleIDs = append(append(roleIDs, r.AcceptRoles...), r.RejectRoles...)
	}
	if !seen[OrderDineIn] || !seen[OrderTakeaway] || !seen[OrderDelivery] {
		return out, apperr.Validation("bad_order_type", "give one rule each for dine_in, takeaway and delivery")
	}
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		if !seen[OrderFoodpanda] { // left out: it stays as it is
			now, err := loadOrderSettings(ctx, tx, id.CompanyID)
			if err != nil {
				return err
			}
			in.Rules = append(in.Rules, now.rule(OrderFoodpanda))
		}
		var unknown bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM unnest($1::uuid[]) x WHERE NOT EXISTS (SELECT 1 FROM core.roles r WHERE r.id = x))`, roleIDs).Scan(&unknown); err != nil {
			return err
		}
		if unknown {
			return apperr.Validation("role_not_found", "a chosen role does not exist any more")
		}
		rules, err := json.Marshal(in.Rules)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO pos.order_settings (company_id, tenant_id, rules, reject_reasons, void_reasons, updated_by) VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (company_id) DO UPDATE SET rules = excluded.rules, reject_reasons = excluded.reject_reasons,
				void_reasons = excluded.void_reasons, updated_by = excluded.updated_by, updated_at = now()`,
			id.CompanyID, id.TenantID, rules, in.RejectReasons, in.VoidReasons, nullUUID(id.UserID)); err != nil {
			return err
		}
		return record(ctx, tx, SrcOrderSettings, id.CompanyID, audit.ActionUpdate, EventOrderSettingsSaved, map[string]any{"rules": in.Rules})
	})
	if err != nil {
		return out, err
	}
	return s.GetOrderSettings(ctx)
}

// decider answers who may accept or refuse which order type.
type decider struct {
	settings OrderSettings
	accept   bool
	reject   bool
	all      bool // the owner and trusted callers are never narrowed by a role list
	roles    []uuid.UUID
}

func newDecider(ctx context.Context, tx pgx.Tx, id tenancy.Identity) (decider, error) {
	d := decider{accept: id.Can(PermKitchenAccept), reject: id.Can(PermKitchenReject), all: id.Permissions == nil || id.Permissions["*"]}
	var err error
	if d.settings, err = loadOrderSettings(ctx, tx, id.CompanyID); err != nil || d.all {
		return d, err
	}
	rows, err := tx.Query(ctx, `SELECT role_id FROM core.user_roles WHERE user_id = $1 AND (company_id IS NULL OR company_id = $2)`, id.UserID, id.CompanyID)
	if err != nil {
		return d, err
	}
	d.roles, err = pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	return d, err
}

func (d decider) in(list []uuid.UUID) bool {
	return d.all || len(list) == 0 || slices.ContainsFunc(d.roles, func(r uuid.UUID) bool { return slices.Contains(list, r) })
}

func (d decider) canAccept(orderType string) bool {
	return d.accept && d.in(d.settings.rule(orderType).AcceptRoles)
}

func (d decider) canReject(orderType string) bool {
	return d.reject && d.in(d.settings.rule(orderType).RejectRoles)
}

// mark says on each ticket what the caller may do with it.
func (d decider) mark(list []Ticket) {
	for i := range list {
		t := &list[i]
		t.CanAccept, t.CanReject = d.canAccept(t.OrderType), d.canReject(t.OrderType)
		if t.OrderType == OrderFoodpanda { // accepted already, and only Foodpanda can cancel it
			t.CanAccept, t.CanReject = false, false
		}
		t.AlertMinutes = d.settings.rule(t.OrderType).AlertMinutes
	}
}

// DecideInput accepts or refuses an order the kitchen has.
type DecideInput struct {
	Action      string `json:"action"`       // accept, reject
	PrepMinutes int    `json:"prep_minutes"` // accept: how long it will take; 0 uses the rule's time
	// LineIDs refuses only these dishes; empty refuses every dish still on the ticket.
	LineIDs []uuid.UUID `json:"line_ids"`
	Reason  string      `json:"reason"`
	// SoldOut also marks the refused dishes sold out for the rest of the day.
	SoldOut bool `json:"sold_out"`
}

// DecideTicket accepts a waiting order, or refuses it or some of its dishes. A dish can be refused until it is
// served; what was already cooked is written off like a dish taken back. The till is told on the order board.
func (s *Service) DecideTicket(ctx context.Context, ticketID uuid.UUID, in DecideInput) (Ticket, error) {
	var out Ticket
	in.Reason = strings.TrimSpace(in.Reason)
	switch in.Action {
	case "accept":
		if in.PrepMinutes < 0 || in.PrepMinutes > 240 {
			return out, apperr.Validation("bad_minutes", "minutes are between 0 and 240")
		}
	case "reject":
		if in.Reason == "" {
			return out, apperr.Validation("reason_required", "say why it cannot be made")
		}
	default:
		return out, apperr.Validation("bad_action", "action is accept or reject")
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		var state, orderType string
		err = tx.QueryRow(ctx, `SELECT state, coalesce(order_type, '') FROM pos.kitchen_tickets WHERE id = $1 AND company_id = $2 FOR UPDATE`, ticketID, id.CompanyID).Scan(&state, &orderType)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("kitchen ticket")
		}
		if err != nil {
			return err
		}
		d, err := newDecider(ctx, tx, id)
		if err != nil {
			return err
		}
		payload := map[string]any{"ticket_id": ticketID, "action": in.Action, "reason": in.Reason}
		if in.Action == "accept" {
			if !d.canAccept(orderType) {
				return apperr.Forbidden("accept_not_allowed", "your role cannot accept this kind of order")
			}
			if state != TicketPending {
				return apperr.Conflict("not_waiting", "this order was already %s", state)
			}
			prep := in.PrepMinutes
			if prep == 0 {
				prep = d.settings.rule(orderType).PrepMinutes
			}
			if _, err := tx.Exec(ctx, `UPDATE pos.kitchen_tickets SET state = 'accepted', decided_at = now(), decided_by = $2,
				due_at = CASE WHEN $3 > 0 THEN now() + make_interval(mins => $3) END WHERE id = $1`, ticketID, nullUUID(id.UserID), prep); err != nil {
				return err
			}
		} else {
			if !d.canReject(orderType) {
				return apperr.Forbidden("reject_not_allowed", "your role cannot refuse this kind of order")
			}
			if orderType == OrderFoodpanda {
				return errFoodpandaAccepted
			}
			lines, err := rejectLines(ctx, tx, id, ticketID, in)
			if err != nil {
				return err
			}
			payload["line_ids"] = lines
			// Nothing left to make: the order itself is refused.
			if _, err := tx.Exec(ctx, `UPDATE pos.kitchen_tickets SET state = 'rejected', decided_at = now(), decided_by = $2
				WHERE id = $1 AND state = 'pending' AND NOT EXISTS (SELECT 1 FROM pos.kitchen_lines WHERE ticket_id = $1 AND status <> 'voided')`,
				ticketID, nullUUID(id.UserID)); err != nil {
				return err
			}
		}
		list, err := loadTickets(ctx, tx, id.CompanyID, ticketFilter{ticketID: ticketID})
		if err != nil {
			return err
		}
		d.mark(list)
		out = list[0]
		return record(ctx, tx, SrcKitchen, ticketID, audit.ActionUpdate, EventTicketDecided, payload)
	})
	return out, err
}

func rejectLines(ctx context.Context, tx pgx.Tx, id tenancy.Identity, ticketID uuid.UUID, in DecideInput) ([]uuid.UUID, error) {
	rows, err := tx.Query(ctx, `
		SELECT id, item_id, qty - voided_qty, status FROM pos.kitchen_lines
		WHERE ticket_id = $1 AND (cardinality($2::uuid[]) = 0 OR id = ANY($2)) ORDER BY id FOR UPDATE`, ticketID, append([]uuid.UUID{}, in.LineIDs...))
	if err != nil {
		return nil, err
	}
	type dish struct {
		id     uuid.UUID
		itemID *uuid.UUID
		left   dec.Decimal
		status string
	}
	dishes, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (dish, error) {
		var x dish
		return x, r.Scan(&x.id, &x.itemID, &x.left, &x.status)
	})
	if err != nil {
		return nil, err
	}
	if len(in.LineIDs) > 0 && len(dishes) != len(in.LineIDs) {
		return nil, apperr.NotFound("kitchen line")
	}
	var done, items []uuid.UUID
	for _, x := range dishes {
		if x.status == "voided" || x.status == "served" {
			if len(in.LineIDs) > 0 {
				return nil, apperr.Conflict("too_late", "this dish was already %s", x.status)
			}
			continue
		}
		if _, err := voidLine(ctx, tx, id, x.id, x.left, x.status, in.Reason, nil, nil); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE pos.kitchen_lines SET rejected_at = now(), reject_reason = $2 WHERE id = $1`, x.id, in.Reason); err != nil {
			return nil, err
		}
		done = append(done, x.id)
		if x.itemID != nil {
			items = append(items, *x.itemID)
		}
	}
	if len(done) == 0 {
		return nil, apperr.Conflict("too_late", "every dish of this order was already served or taken back")
	}
	if in.SoldOut {
		if !can(ctx, PermKitchenSoldOut) {
			return nil, apperr.Forbidden("sold_out_not_allowed", "your role cannot mark dishes sold out")
		}
		for _, item := range items {
			if err := setSoldOut(ctx, tx, id, item, true); err != nil {
				return nil, err
			}
		}
		if err := foodpandaSoldOut(ctx, tx, id); err != nil {
			return nil, err
		}
	}
	return done, nil
}

// LinesInput names dishes.
type LinesInput struct {
	LineIDs []uuid.UUID `json:"line_ids"`
}

// RecallLines takes dishes one step back on the Kitchen Display, for a tap too many: served → ready → preparing →
// new. A dish served more than an hour ago stays served, and a dish taken back is sent again from the till.
func (s *Service) RecallLines(ctx context.Context, in LinesInput) ([]KitchenLine, error) {
	var out []KitchenLine
	if len(in.LineIDs) == 0 {
		return out, apperr.Validation("lines_required", "choose the dishes to bring back")
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE pos.kitchen_lines SET updated_at = now(),
				status = CASE status WHEN 'served' THEN 'ready' WHEN 'ready' THEN 'preparing' ELSE 'new' END,
				served_at = NULL,
				ready_at = CASE WHEN status = 'served' THEN ready_at END,
				started_at = CASE WHEN status = 'preparing' THEN NULL ELSE started_at END
			WHERE id = ANY($1) AND company_id = $2 AND status IN ('preparing', 'ready', 'served')
			  AND (served_at IS NULL OR served_at > now() - make_interval(mins => $3))`, in.LineIDs, id.CompanyID, recallMinutes)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return apperr.Conflict("cannot_recall", "nothing to bring back: a dish can come back until an hour after it was served")
		}
		if out, err = linesByID(ctx, tx, in.LineIDs); err != nil {
			return err
		}
		return record(ctx, tx, SrcKitchen, in.LineIDs[0], audit.ActionUpdate, EventKitchenRecalled, map[string]any{"line_ids": in.LineIDs})
	})
	return out, err
}

// Board is what a till has to know about its orders, in one call.
type Board struct {
	// Tickets are those with a dish to cook or serve, and those with a refused dish the till has not read.
	Tickets []Ticket `json:"tickets"`
	// SoldOut are the items not to sell now: those marked, and the dishes made with them.
	SoldOut     []uuid.UUID `json:"sold_out"`
	VoidReasons []string    `json:"void_reasons"`
	// RejectReasons are for whoever refuses an order.
	RejectReasons []string `json:"reject_reasons"`
	// Foodpanda are its orders that wait, are being made, or were cancelled and not read yet.
	Foodpanda []FoodpandaOrder `json:"foodpanda"`
}

// OrderBoard returns the board.
func (s *Service) OrderBoard(ctx context.Context) (Board, error) {
	var out Board
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		d, err := newDecider(ctx, tx, id)
		if err != nil {
			return err
		}
		if out.Tickets, err = loadTickets(ctx, tx, id.CompanyID, ticketFilter{unseen: true}); err != nil {
			return err
		}
		d.mark(out.Tickets)
		out.VoidReasons, out.RejectReasons = d.settings.VoidReasons, d.settings.RejectReasons
		if out.Foodpanda, err = loadFoodpandaOrders(ctx, tx, id.CompanyID, d, fpFilter{board: true}); err != nil {
			return err
		}
		out.SoldOut, err = soldOut(ctx, tx, id.CompanyID)
		return err
	})
	if out.Tickets == nil {
		out.Tickets = []Ticket{}
	}
	return out, err
}

// SeenRejects marks refused dishes as read by the till.
func (s *Service) SeenRejects(ctx context.Context, in LinesInput) (struct{}, error) {
	return struct{}{}, tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE pos.kitchen_lines SET reject_seen_at = now() WHERE id = ANY($1) AND company_id = $2 AND rejected_at IS NOT NULL AND reject_seen_at IS NULL`, in.LineIDs, id.CompanyID)
		return err
	})
}

// LinesLeft returns the kitchen lines named, so that the till can take refused dishes off a bill.
func (s *Service) LinesLeft(ctx context.Context, in LinesInput) ([]KitchenLine, error) {
	var out []KitchenLine
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := who(ctx); err != nil {
			return err
		}
		var err error
		out, err = linesByID(ctx, tx, in.LineIDs)
		return err
	})
	return out, err
}

func linesByID(ctx context.Context, tx pgx.Tx, lineIDs []uuid.UUID) ([]KitchenLine, error) {
	id, err := who(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT `+kitchenLineCols+`
		FROM pos.kitchen_lines l LEFT JOIN pos.kitchen_stations s ON s.id = l.station_id
		WHERE l.id = ANY($1) AND l.company_id = $2 ORDER BY l.ticket_id, l.line_no`, lineIDs, id.CompanyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanKitchenLine)
}

// ---------------------------------------------------------------------------------------------
// Sold out

// SoldOutInput marks an item sold out, or puts it back.
type SoldOutInput struct {
	ItemID  uuid.UUID `json:"item_id"`
	SoldOut bool      `json:"sold_out"`
	// Stays keeps it sold out until someone puts it back; otherwise it returns at 5 the next morning.
	Stays bool `json:"stays"`
}

func setSoldOut(ctx context.Context, tx pgx.Tx, id tenancy.Identity, itemID uuid.UUID, today bool) error {
	// 5 in the morning of the company's day: a restaurant's day ends after midnight.
	_, err := tx.Exec(ctx, `
		INSERT INTO pos.sold_out (company_id, item_id, tenant_id, until, created_by)
		SELECT c.id, $2, $3, CASE WHEN $4 THEN ((((now() AT TIME ZONE c.timezone) - interval '5 hours')::date + 1) + time '05:00') AT TIME ZONE c.timezone END, $5
		FROM core.companies c WHERE c.id = $1
		ON CONFLICT (company_id, item_id) DO UPDATE SET until = excluded.until, created_by = excluded.created_by, created_at = now()`,
		id.CompanyID, itemID, id.TenantID, today, nullUUID(id.UserID))
	return err
}

// SetSoldOut marks an item sold out or puts it back.
func (s *Service) SetSoldOut(ctx context.Context, in SoldOutInput) (SoldOutInput, error) {
	return in, tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM inventory.items WHERE id = $1 AND company_id = $2)`, in.ItemID, id.CompanyID).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return apperr.NotFound("item")
		}
		if in.SoldOut {
			err = setSoldOut(ctx, tx, id, in.ItemID, !in.Stays)
		} else {
			_, err = tx.Exec(ctx, `DELETE FROM pos.sold_out WHERE company_id = $1 AND item_id = $2`, id.CompanyID, in.ItemID)
		}
		if err != nil {
			return err
		}
		if err := foodpandaSoldOut(ctx, tx, id); err != nil {
			return err
		}
		return record(ctx, tx, "inventory.item", in.ItemID, audit.ActionUpdate, EventSoldOut, map[string]any{"item_id": in.ItemID, "sold_out": in.SoldOut, "stays": in.Stays})
	})
}

// soldOut returns the items marked sold out and every made-to-order dish whose recipe needs one of them.
func soldOut(ctx context.Context, tx pgx.Tx, companyID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := tx.Query(ctx, `
		WITH RECURSIVE gone(item_id) AS (
			SELECT item_id FROM pos.sold_out WHERE company_id = $1 AND (until IS NULL OR until > now())
			UNION
			SELECT b.item_id FROM gone g JOIN mfg.bom_lines l ON l.component_item_id = g.item_id AND NOT l.is_byproduct AND l.substitute_of IS NULL
				JOIN mfg.boms b ON b.id = l.bom_id AND b.company_id = $1 AND b.is_active AND b.is_default
				JOIN inventory.items i ON i.id = b.item_id AND i.item_type = 'combo'
		) SELECT item_id FROM gone ORDER BY item_id`, companyID)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if out == nil {
		out = []uuid.UUID{}
	}
	return out, err
}

// ---------------------------------------------------------------------------------------------
// Moving and joining tables

// MoveTableInput takes a table's open order to another table.
type MoveTableInput struct {
	TableID uuid.UUID `json:"table_id"`
	Label   string    `json:"label"`
}

// cartLines is the part of the register's cart document that joining two orders needs.
type cartLine struct {
	Service bool `json:"service"`
	Kot     []struct {
		ID uuid.UUID `json:"id"`
	} `json:"kot"`
}

// MoveTable moves a table's open order to another table. A free table takes the order; a table with an open order
// gets the dishes added to its own, so there is one bill. The kitchen's tickets follow.
func (s *Service) MoveTable(ctx context.Context, cartID uuid.UUID, in MoveTableInput) (HeldCart, error) {
	var out HeldCart
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+heldCols+` FROM pos.held_carts WHERE company_id = $1 AND (id = $2 OR (table_id = $3 AND status = 'held')) ORDER BY id FOR UPDATE`,
			id.CompanyID, cartID, in.TableID)
		if err != nil {
			return err
		}
		carts, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (HeldCart, error) { return scanHeld(r) })
		if err != nil {
			return err
		}
		var from, to *HeldCart
		for i := range carts {
			if carts[i].ID == cartID {
				from = &carts[i]
			} else {
				to = &carts[i]
			}
		}
		if from == nil {
			return apperr.NotFound("held cart")
		}
		if from.Status != "held" || from.TableID == nil {
			return apperr.Conflict("cart_not_held", "this order is not waiting at a table: a register has it open, or it was paid")
		}
		if *from.TableID == in.TableID {
			return apperr.Validation("same_table", "choose another table")
		}
		var doc map[string]json.RawMessage
		if err := json.Unmarshal(from.Cart, &doc); err != nil {
			return apperr.Conflict("bad_cart", "this order cannot be moved; open it at the till")
		}
		moved, tickets, err := cartDishes(doc)
		if err != nil {
			return err
		}
		keep := from.ID
		if to == nil {
			if err := checkTableFree(ctx, tx, id.CompanyID, in.TableID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE pos.held_carts SET table_id = $2, label = $3 WHERE id = $1`, from.ID, in.TableID, strings.TrimSpace(in.Label)); err != nil {
				return err
			}
		} else {
			keep = to.ID
			var into map[string]json.RawMessage
			if err := json.Unmarshal(to.Cart, &into); err != nil {
				return apperr.Conflict("bad_cart", "this order cannot be joined; open it at the till")
			}
			there, _, err := cartDishes(into)
			if err != nil {
				return err
			}
			if into["lines"], err = json.Marshal(append(there, moved...)); err != nil {
				return err
			}
			for _, k := range []string{"covers", "kots"} {
				if into[k], err = json.Marshal(cartNumber(doc[k]) + cartNumber(into[k])); err != nil {
					return err
				}
			}
			if c := string(into["customer"]); c == "" || c == "null" {
				if v, ok := doc["customer"]; ok {
					into["customer"] = v
				}
			}
			cart, err := json.Marshal(into)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE pos.held_carts SET cart = $2, customer_id = coalesce(customer_id, $3) WHERE id = $1`, to.ID, cart, from.CustomerID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE pos.held_carts SET status = 'resumed', closed_at = now(), closed_by = $2 WHERE id = $1`, from.ID, nullUUID(id.UserID)); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE pos.kitchen_tickets SET table_id = $3 WHERE company_id = $1
			AND id IN (SELECT ticket_id FROM pos.kitchen_lines WHERE company_id = $1 AND id = ANY($2))`, id.CompanyID, tickets, in.TableID); err != nil {
			return err
		}
		if out, err = scanHeld(tx.QueryRow(ctx, `SELECT `+heldCols+` FROM pos.held_carts WHERE id = $1`, keep)); err != nil {
			return err
		}
		return record(ctx, tx, SrcHeldCart, keep, audit.ActionUpdate, EventTableMoved, map[string]any{
			"held_cart_id": cartID, "from_table_id": from.TableID, "to_table_id": in.TableID, "joined": to != nil,
		})
	})
	return out, err
}

// cartDishes returns a cart's lines without its service charge (worked out again on the bill) and the kitchen lines
// they were sent as.
func cartDishes(doc map[string]json.RawMessage) ([]json.RawMessage, []uuid.UUID, error) {
	var raw []json.RawMessage
	kitchen := []uuid.UUID{}
	bad := apperr.Conflict("bad_cart", "this order cannot be moved; open it at the till")
	if len(doc["lines"]) == 0 {
		return raw, kitchen, nil
	}
	if err := json.Unmarshal(doc["lines"], &raw); err != nil {
		return nil, nil, bad
	}
	out := raw[:0:0]
	for _, r := range raw {
		var l cartLine
		if err := json.Unmarshal(r, &l); err != nil {
			return nil, nil, bad
		}
		for _, k := range l.Kot {
			kitchen = append(kitchen, k.ID)
		}
		if !l.Service {
			out = append(out, r)
		}
	}
	return out, kitchen, nil
}

func cartNumber(raw json.RawMessage) float64 {
	var n float64
	_ = json.Unmarshal(raw, &n) // absent counts as none
	return n
}

// dueAt is when an accepted order is promised, nil without a time.
func dueAt(prepMinutes int) *time.Time {
	if prepMinutes <= 0 {
		return nil
	}
	t := time.Now().Add(time.Duration(prepMinutes) * time.Minute)
	return &t
}
