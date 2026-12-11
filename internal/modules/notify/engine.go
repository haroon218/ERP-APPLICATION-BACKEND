package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/ids"
)

// Event types with a default message. Rules may name any event type; these are the ones the
// rules screen offers (GET /core/notification-rules/event-types).
const (
	EventStockNegative       = "inventory.stock.negative"
	EventStockLow            = "inventory.stock.low"
	EventLotExpired          = "inventory.lot.expired"
	EventCreditLimitExceeded = "sales.credit_limit.exceeded" // docs/05 §4; the sales module does not emit it yet
	EventScheduleDone        = "reports.schedule.done"       // emitted by reports for every scheduled run, done or failed
	EventSyncConflict        = "pos.sync.conflict"
	EventShiftClosed         = "pos.shift.closed"
	EventCountPosted         = "wms.count.posted"
	EventWorkOrderDone       = "mfg.work_order.done"
)

// EventType describes an event type for the rules screen. Fields lists the payload paths a
// condition or template can use (the consumer adds "item.code"/"item.name" for item events and
// "event_type" for all).
type EventType struct {
	Type   string   `json:"type"`
	Title  string   `json:"title"` // default title template
	Body   string   `json:"body"`  // default body template
	Fields []string `json:"fields"`
}

var eventTypes = []EventType{
	{EventStockNegative, "Stock below zero: {{warning.item_name}}", "{{warning.message}}",
		[]string{"warning.item_name", "warning.before", "warning.after", "warning.warehouse_id", "move_type", "source_type", "date"}},
	{EventStockLow, "Low stock: {{item.name}}", "{{item.code}} {{item.name}}: {{on_hand}} on hand, reorder level {{reorder_level}}, suggested order {{suggested_qty}}.",
		[]string{"item.code", "item.name", "on_hand", "reorder_level", "suggested_qty"}},
	{EventLotExpired, "Lots expired", "Lots past their expiry date were blocked.", []string{}},
	{EventCreditLimitExceeded, "Credit limit exceeded: {{customer_name}}", "{{customer_name}} owes {{balance}}, over the credit limit of {{limit}}.",
		[]string{"customer_name", "balance", "limit", "doc_type", "doc_no"}},
	{EventScheduleDone, "Scheduled report {{status}}: {{name}}", "Report {{report_id}}: {{rows}} rows. {{error}}",
		[]string{"name", "report_id", "status", "rows", "error", "owner_id"}},
	{EventSyncConflict, "POS sync conflict", "A register reported a sync conflict.", []string{}},
	{EventShiftClosed, "Shift closed", "A POS shift was closed.", []string{}},
	{EventCountPosted, "Stock count posted", "A stock count was posted.", []string{}},
	{EventWorkOrderDone, "Work order finished", "A work order has finished production.", []string{}},
}

// EventTypes lists the known event types.
func EventTypes() []EventType { return append([]EventType(nil), eventTypes...) }

func defaultTemplate(eventType string) (string, string) {
	for _, t := range eventTypes {
		if t.Type == eventType {
			return t.Title, t.Body
		}
	}
	return eventType, "Event " + eventType + "."
}

// ---- payload access, conditions, templates ----

// lookupPath returns the value at a dotted path of data.
func lookupPath(data map[string]any, path string) (any, bool) {
	var cur any = data
	for _, part := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[part]; !ok {
			return nil, false
		}
	}
	return cur, true
}

// text renders a payload value as text (numbers keep their JSON form).
func text(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case json.Number:
		return x.String()
	case bool:
		if x {
			return "true"
		}
		return "false"
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func number(v any) (decimal.Decimal, bool) {
	switch x := v.(type) {
	case json.Number:
		d, err := decimal.NewFromString(x.String())
		return d, err == nil
	case string:
		d, err := decimal.NewFromString(strings.TrimSpace(x))
		return d, err == nil
	}
	return decimal.Decimal{}, false
}

// Match reports whether every condition holds on data.
func Match(conds []Condition, data map[string]any) bool {
	for _, c := range conds {
		if !matchOne(c, data) {
			return false
		}
	}
	return true
}

func matchOne(c Condition, data map[string]any) bool {
	v, ok := lookupPath(data, c.Field)
	if c.Op == "exists" {
		return ok && v != nil
	}
	if !ok {
		return false
	}
	switch c.Op {
	case "gt", "gte", "lt", "lte":
		a, ok1 := number(v)
		b, ok2 := number(c.Value)
		if !ok1 || !ok2 {
			return false
		}
		cmp := a.Cmp(b)
		switch c.Op {
		case "gt":
			return cmp > 0
		case "gte":
			return cmp >= 0
		case "lt":
			return cmp < 0
		}
		return cmp <= 0
	case "eq", "ne":
		eq := text(v) == c.Value
		if a, ok1 := number(v); ok1 {
			if b, ok2 := number(c.Value); ok2 {
				eq = a.Equal(b)
			}
		}
		return eq == (c.Op == "eq")
	case "contains":
		return strings.Contains(strings.ToLower(text(v)), strings.ToLower(c.Value))
	case "in":
		s := text(v)
		for _, opt := range strings.Split(c.Value, ",") {
			if strings.TrimSpace(opt) == s {
				return true
			}
		}
	}
	return false
}

// Render replaces each {{path}} in tpl with the value at path in data ("" when missing) and cuts
// the result to max runes.
func Render(tpl string, data map[string]any, max int) string {
	var b strings.Builder
	for {
		i := strings.Index(tpl, "{{")
		if i < 0 {
			b.WriteString(tpl)
			break
		}
		j := strings.Index(tpl[i+2:], "}}")
		if j < 0 {
			b.WriteString(tpl)
			break
		}
		b.WriteString(tpl[:i])
		path := strings.TrimSpace(tpl[i+2 : i+2+j])
		if v, ok := lookupPath(data, path); ok {
			b.WriteString(text(v))
		}
		tpl = tpl[i+2+j+2:]
	}
	out := strings.TrimSpace(b.String())
	if r := []rune(out); len(r) > max {
		out = string(r[:max-1]) + "…"
	}
	return out
}

// ---- consumer ----

// Subscribe registers the rule engine for every event type (internal/wiring).
func Subscribe(bus events.Bus, pool *pgxpool.Pool) {
	s := &Service{Pool: pool}
	bus.Subscribe("*", s.Handle)
}

// aggregateTables maps aggregate types to the table that knows their company.
var aggregateTables = map[string]string{
	"inventory.item":       "inventory.items",
	"core.report_schedule": "core.report_schedules",
	"core.warehouse":       "core.warehouses",
	"core.branch":          "core.branches",
}

// eventCompany finds the company of an event: the payload's company_id, else the company of the
// aggregate, else the company of the payload's warehouse_id (or warning.warehouse_id).
func eventCompany(ctx context.Context, tx pgx.Tx, e events.Event, data map[string]any) (uuid.UUID, error) {
	if v, ok := lookupPath(data, "company_id"); ok {
		if id, err := uuid.Parse(text(v)); err == nil {
			return id, nil
		}
	}
	var co uuid.UUID
	if table, ok := aggregateTables[e.AggregateType]; ok && e.AggregateID != uuid.Nil {
		err := tx.QueryRow(ctx, `SELECT company_id FROM `+table+` WHERE id = $1`, e.AggregateID).Scan(&co)
		if err == nil {
			return co, nil
		}
		if err != pgx.ErrNoRows {
			return uuid.Nil, err
		}
	}
	for _, path := range []string{"warehouse_id", "warning.warehouse_id"} {
		if v, ok := lookupPath(data, path); ok {
			if wh, err := uuid.Parse(text(v)); err == nil {
				err := tx.QueryRow(ctx, `SELECT company_id FROM core.warehouses WHERE id = $1`, wh).Scan(&co)
				if err == nil {
					return co, nil
				}
				if err != pgx.ErrNoRows {
					return uuid.Nil, err
				}
			}
		}
	}
	return uuid.Nil, nil
}

// enrich adds fields a template can use: event_type, and item.code/item.name for item events.
func enrich(ctx context.Context, tx pgx.Tx, e events.Event, data map[string]any) error {
	data["event_type"] = e.Type
	if e.AggregateType == "inventory.item" && e.AggregateID != uuid.Nil {
		var code, name string
		err := tx.QueryRow(ctx, `SELECT code, name FROM inventory.items WHERE id = $1`, e.AggregateID).Scan(&code, &name)
		if err == nil {
			data["item"] = map[string]any{"id": e.AggregateID.String(), "code": code, "name": name}
		} else if err != pgx.ErrNoRows {
			return err
		}
	}
	return nil
}

type recipient struct {
	userID uuid.UUID
	email  string
}

// recipients resolves a rule's users: listed users, users of the roles, and the payload user, all
// active and holding a role in the company.
func recipients(ctx context.Context, tx pgx.Tx, r Rule, companyID uuid.UUID, data map[string]any) ([]recipient, error) {
	userIDs := append([]uuid.UUID{}, r.Recipients.UserIDs...)
	if r.Recipients.PayloadUser != "" {
		if v, ok := lookupPath(data, r.Recipients.PayloadUser); ok {
			if id, err := uuid.Parse(text(v)); err == nil {
				userIDs = append(userIDs, id)
			}
		}
	}
	rows, err := tx.Query(ctx, `
		SELECT u.id, u.email::text FROM core.users u
		WHERE u.is_active AND u.deleted_at IS NULL
		  AND (u.id = ANY($1) OR EXISTS (
		        SELECT 1 FROM core.user_roles ur JOIN core.roles ro ON ro.id = ur.role_id
		        WHERE ur.user_id = u.id AND ro.code = ANY($2) AND (ur.company_id IS NULL OR ur.company_id = $3)))
		  AND EXISTS (SELECT 1 FROM core.user_roles ur WHERE ur.user_id = u.id AND (ur.company_id IS NULL OR ur.company_id = $3))
		ORDER BY u.id`, userIDs, r.Recipients.RoleCodes, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (recipient, error) {
		var x recipient
		err := row.Scan(&x.userID, &x.email)
		return x, err
	})
}

// Handle evaluates the rules of the event's type for the event's company. It runs in a savepoint
// of the dispatcher's transaction (or its own transaction when called directly), so a failure
// rolls back only this consumer and the event is retried.
func (s *Service) Handle(ctx context.Context, e events.Event) error {
	ctx = tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: e.TenantID})
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, outer pgx.Tx) error {
		tx, err := outer.Begin(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		var hasRules bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM core.notification_rules WHERE event_type = $1 AND is_active)`, e.Type).Scan(&hasRules); err != nil {
			return err
		}
		if !hasRules {
			return nil
		}
		data := map[string]any{}
		if len(e.Payload) > 0 {
			dec := json.NewDecoder(strings.NewReader(string(e.Payload)))
			dec.UseNumber()
			var v any
			if err := dec.Decode(&v); err == nil {
				if m, ok := v.(map[string]any); ok {
					data = m
				}
			}
		}
		companyID, err := eventCompany(ctx, tx, e, data)
		if err != nil || companyID == uuid.Nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+ruleCols+` FROM core.notification_rules
			WHERE event_type = $1 AND company_id = $2 AND is_active ORDER BY name, id`, e.Type, companyID)
		if err != nil {
			return err
		}
		rules, err := pgx.CollectRows(rows, scanRule)
		if err != nil {
			return err
		}
		if err := enrich(ctx, tx, e, data); err != nil {
			return err
		}
		for _, r := range rules {
			if err := s.apply(ctx, tx, e, r, companyID, data); err != nil {
				return fmt.Errorf("notify: rule %s: %w", r.ID, err)
			}
		}
		return tx.Commit(ctx)
	})
}

// apply runs one rule on one event, once.
func (s *Service) apply(ctx context.Context, tx pgx.Tx, e events.Event, r Rule, companyID uuid.UUID, data map[string]any) error {
	matched := Match(r.Condition, data)
	tag, err := tx.Exec(ctx, `INSERT INTO core.notification_events (tenant_id, event_id, rule_id, matched) VALUES ($1, $2, $3, $4)
		ON CONFLICT DO NOTHING`, e.TenantID, e.ID, r.ID, matched)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 || !matched {
		return nil // already handled, or the condition does not hold
	}
	users, err := recipients(ctx, tx, r, companyID, data)
	if err != nil {
		return err
	}
	defTitle, defBody := defaultTemplate(e.Type)
	tplTitle, tplBody := r.Title, r.Body
	if tplTitle == "" {
		tplTitle = defTitle
	}
	if tplBody == "" {
		tplBody = defBody
	}
	title, body := Render(tplTitle, data, maxTitle), Render(tplBody, data, maxBody)
	if title == "" {
		title = r.Name
	}
	has := func(ch string) bool {
		for _, c := range r.Channels {
			if c == ch {
				return true
			}
		}
		return false
	}
	sent := 0
	if has(ChannelInApp) {
		for _, u := range users {
			if _, err := tx.Exec(ctx, `
				INSERT INTO core.notifications (id, tenant_id, company_id, user_id, kind, title, body, entity, entity_id, rule_id, event_id)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
				ids.New(), e.TenantID, companyID, u.userID, e.Type, title, body, e.AggregateType, nullUUID(e.AggregateID), r.ID, e.ID); err != nil {
				return err
			}
			sent++
		}
	}
	if has(ChannelEmail) {
		seen := map[string]bool{}
		var to []string
		for _, u := range users {
			to = append(to, u.email)
		}
		to = append(to, r.Recipients.Emails...)
		sort.Strings(to)
		for _, addr := range to {
			key := strings.ToLower(addr)
			if addr == "" || seen[key] {
				continue
			}
			seen[key] = true
			if err := QueueMail(ctx, tx, Mail{CompanyID: companyID, To: addr, Subject: title, Body: body, RuleID: r.ID, EventID: e.ID}); err != nil {
				return err
			}
			sent++
		}
	}
	_, err = tx.Exec(ctx, `UPDATE core.notification_events SET recipients = $4 WHERE tenant_id = $1 AND event_id = $2 AND rule_id = $3`,
		e.TenantID, e.ID, r.ID, sent)
	return err
}
