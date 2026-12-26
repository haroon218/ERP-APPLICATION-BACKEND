package pos

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/pos/foodpanda"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Foodpanda orders. An order arrives waiting. Accepting it sends the kitchen its ticket, sells the dishes in the
// outlet's open shift (stock, ingredients and accounts as for any receipt) and tells Foodpanda; refusing it needs one
// of Foodpanda's reasons. What Foodpanda collects is owed by the customer "Foodpanda" until its payout is recorded.

// OrderFoodpanda is the order type of Foodpanda's tickets and of its rule in the order settings.
const OrderFoodpanda = "foodpanda"

// States of a Foodpanda order.
const (
	FoodpandaWaiting   = "waiting"
	FoodpandaAccepted  = "accepted"
	FoodpandaPickedUp  = "picked_up"
	FoodpandaRejected  = "rejected"
	FoodpandaCancelled = "cancelled"
)

// FoodpandaLine is a dish of the order.
type FoodpandaLine struct {
	Name      string      `json:"name"`
	Detail    string      `json:"detail"` // extras and the customer's wish
	Qty       dec.Decimal `json:"qty"`
	Amount    dec.Decimal `json:"amount"`
	RemoteKey string      `json:"remote_key"`
	ItemID    *uuid.UUID  `json:"item_id"` // null: not matched to an item yet
	ItemName  string      `json:"item_name"`
	SoldOut   bool        `json:"sold_out"`
	// Extras are toppings that are not items here: they are sold as part of the dish and take nothing from stock.
	Extras []FoodpandaExtra `json:"extras"`
}

// FoodpandaExtra is a topping without an item.
type FoodpandaExtra struct {
	Name      string `json:"name"`
	RemoteKey string `json:"remote_key"`
}

// FoodpandaOrder is an order as the screens show it.
type FoodpandaOrder struct {
	ID         uuid.UUID  `json:"id"`
	OutletName string     `json:"outlet_name"`
	Code       string     `json:"code"`
	ShortCode  string     `json:"short_code"`
	Kind       string     `json:"kind"`   // own_delivery, vendor_delivery, pickup
	Status     string     `json:"status"` // waiting, accepted, picked_up, rejected, cancelled
	Test       bool       `json:"test"`
	PreOrder   bool       `json:"pre_order"`
	ReceivedAt time.Time  `json:"received_at"`
	ExpiresAt  *time.Time `json:"expires_at"` // waiting: Foodpanda cancels it after this
	WantedAt   *time.Time `json:"wanted_at"`
	Customer   string     `json:"customer"`
	Phone      string     `json:"phone"`
	Address    string     `json:"address"`
	Comment    string     `json:"comment"`
	Paid       bool       `json:"paid"` // online
	// Total is what the restaurant sells it for: the dishes less its own share of discounts, with the delivery fee
	// when it delivers. Collect is the cash its staff take: from the customer, or from the Foodpanda rider.
	Total         dec.Decimal     `json:"total"`
	OwnDiscount   dec.Decimal     `json:"own_discount"`
	CustomerPays  dec.Decimal     `json:"customer_pays"`
	Collect       dec.Decimal     `json:"collect"`
	Lines         []FoodpandaLine `json:"lines"`
	CanAccept     bool            `json:"can_accept"`
	CanReject     bool            `json:"can_reject"`
	RejectReasons []string        `json:"reject_reasons"`
	RejectReason  string          `json:"reject_reason"`
	ReadyAt       *time.Time      `json:"ready_at"`
	CourierAt     *time.Time      `json:"courier_at"`
	PickedUpAt    *time.Time      `json:"picked_up_at"`
	CancelledAt   *time.Time      `json:"cancelled_at"`
	TicketID      *uuid.UUID      `json:"ticket_id"`
	TicketNo      *int            `json:"ticket_no"`
	InvoiceID     *uuid.UUID      `json:"invoice_id"`
	DocNo         string          `json:"doc_no"`
	Note          string          `json:"note"` // something to look at
	// Told is how far the last answer got: "", pending, sent, failed; ToldError why not.
	Told      string `json:"told"`
	ToldError string `json:"told_error"`
	Unseen    bool   `json:"unseen"` // cancelled, and nobody has read it
}

// foodpandaIdentity is the module acting for the company: whoever may accept an order need not be a cashier.
func foodpandaIdentity(ctx context.Context, id tenancy.Identity) context.Context {
	return tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: id.TenantID, CompanyID: id.CompanyID, UserID: id.UserID})
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // plain maps and structs only
	}
	return b
}

func pathPart(s string) string { return url.PathEscape(s) }

// remoteKey names a dish of the platform: its remote code, or its name when the menu there has none.
func remoteKey(code, name string) string {
	if code = strings.TrimSpace(code); code != "" {
		return code
	}
	return "name:" + strings.ToLower(strings.TrimSpace(name))
}

type fpItem struct {
	id      uuid.UUID
	name    string
	soldOut bool
}

// fpSold is one line of the sale.
type fpSold struct {
	itemID uuid.UUID
	qty    dec.Decimal
	gross  dec.Decimal
	disc   dec.Decimal
	note   string
}

// fpBill is what an order comes to for the restaurant.
type fpBill struct {
	sold      []fpSold // empty while a dish is not matched
	amounts   []dec.Decimal
	goods     dec.Decimal
	discount  dec.Decimal // the restaurant's share
	fees      dec.Decimal // the delivery fee, when the restaurant delivers
	total     dec.Decimal
	unmatched []string
	note      string
}

type fpTopping struct {
	name, key string
	qty       dec.Decimal // for the whole line
	price     dec.Decimal // of one
}

func flatToppings(list []foodpanda.Topping, qty dec.Decimal) []fpTopping {
	var out []fpTopping
	for _, t := range list {
		q := t.Quantity.Decimal
		if !q.IsPositive() {
			q = dec.I(1)
		}
		q = q.Mul(qty)
		out = append(out, fpTopping{name: strings.TrimSpace(t.Name), key: remoteKey(t.RemoteCode, t.Name), qty: q, price: t.Price.Decimal})
		out = append(out, flatToppings(t.Children, q)...)
	}
	return out
}

// foodpandaBill works out the sale. The platform's documentation does not say whether a product's paidPrice holds its
// toppings, or whether prices hold the tax, and its own examples differ; the order's total settles it:
// grandTotal + discounts − fees is what the dishes cost the customer.
func foodpandaBill(o foodpanda.Order, items map[string]fpItem) fpBill {
	var b fpBill
	target, vendor, unsaid := o.Price.GrandTotal.Decimal, dec.Zero, false
	for _, f := range o.Price.DeliveryFees {
		target = target.Sub(f.Value.Decimal)
		b.fees = b.fees.Add(f.Value.Decimal)
	}
	for _, d := range o.Discounts {
		target = target.Add(d.Amount.Decimal)
		if len(d.Sponsorships) == 0 {
			vendor, unsaid = vendor.Add(d.Amount.Decimal), unsaid || d.Amount.IsPositive()
		}
		for _, s := range d.Sponsorships {
			if s.Sponsor == "VENDOR" {
				vendor = vendor.Add(s.Amount.Decimal)
			}
		}
	}
	paid, tops := make([]dec.Decimal, len(o.Products)), make([]dec.Decimal, len(o.Products))
	flat := make([][]fpTopping, len(o.Products))
	sumPaid, sumTops := dec.Zero, dec.Zero
	for i, p := range o.Products {
		paid[i], tops[i], flat[i] = p.PaidPrice.Decimal, dec.Zero, flatToppings(p.Toppings, p.Quantity.Decimal)
		for _, t := range flat[i] {
			tops[i] = tops[i].Add(t.price.Mul(t.qty))
		}
		sumPaid, sumTops = sumPaid.Add(paid[i]), sumTops.Add(tops[i])
	}
	vat := o.Price.VatTotal.Decimal
	type guess struct {
		withTops bool
		sum      dec.Decimal
	}
	near := dec.S("0.05")
	best := guess{false, sumPaid}
	for _, g := range []guess{{true, sumPaid.Add(sumTops)}, {false, sumPaid.Add(vat)}, {true, sumPaid.Add(sumTops).Add(vat)}} {
		if target.Sub(best.sum).Abs().LessThanOrEqual(near) {
			break
		}
		if target.Sub(g.sum).Abs().LessThan(target.Sub(best.sum).Abs()) {
			best = g
		}
	}
	gross := paid
	if best.withTops {
		for i := range gross {
			gross[i] = gross[i].Add(tops[i])
		}
	}
	diff := target.Sub(best.sum)
	switch {
	case diff.Abs().GreaterThan(dec.I(1)):
		b.note = "Foodpanda's total and its dishes differ by " + diff.StringFixed(2) + ": check the amount"
	case unsaid:
		b.note = "Foodpanda does not say who pays the discount: counted as the restaurant's"
	}
	if best.sum.IsPositive() {
		gross = dec.Allocate(dec.Money(best.sum), gross) // the tax, when prices came without it
	}
	b.amounts, b.goods = gross, dec.Money(best.sum)
	b.discount = dec.Money(vendor)
	if b.discount.GreaterThan(b.goods) {
		b.discount = b.goods
	}
	if o.Kind() != foodpanda.VendorDelivery || b.fees.IsNegative() {
		b.fees = dec.Zero
	}
	b.total = b.goods.Sub(b.discount).Add(b.fees)

	for i, p := range o.Products {
		it, ok := items[remoteKey(p.RemoteCode, p.Name)]
		if !ok {
			b.unmatched = append(b.unmatched, p.Name)
			continue
		}
		dish := fpSold{itemID: it.id, qty: p.Quantity.Decimal, gross: gross[i], note: strings.TrimSpace(p.Comment)}
		var extras []fpSold
		for _, t := range flat[i] {
			if x, ok := items[t.key]; ok {
				amt := dec.Money(t.price.Mul(t.qty))
				if amt.GreaterThan(dish.gross) {
					amt = dec.Zero // inside the dish's price
				}
				dish.gross = dish.gross.Sub(amt)
				extras = append(extras, fpSold{itemID: x.id, qty: t.qty, gross: amt, note: "With " + p.Name})
			}
		}
		b.sold = append(append(b.sold, dish), extras...)
	}
	if len(b.unmatched) > 0 {
		b.sold = nil
		return b
	}
	if b.discount.IsPositive() {
		weights := make([]dec.Decimal, len(b.sold))
		for i := range b.sold {
			weights[i] = b.sold[i].gross
		}
		for i, d := range dec.Allocate(b.discount, weights) {
			b.sold[i].disc = d
		}
	}
	return b
}

// collect is the cash the restaurant's staff take for the order.
func (b fpBill) collect(o foodpanda.Order, courierPays bool) dec.Decimal {
	amt := dec.Zero
	switch kind := o.Kind(); {
	case kind == foodpanda.OwnDelivery:
		if courierPays {
			amt = o.Price.PayRestaurant.Decimal
		}
	case o.Payment.Status == "paid":
	case kind == foodpanda.VendorDelivery && o.Price.CollectFromCustomer != nil:
		amt = o.Price.CollectFromCustomer.Decimal
	default:
		amt = o.Price.GrandTotal.Decimal
	}
	if amt.IsNegative() {
		return dec.Zero
	}
	return minDec(dec.Money(amt), b.total)
}

// foodpandaItems finds the items of the orders' dishes and toppings: as matched by hand, else by item code.
func foodpandaItems(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, orders []foodpanda.Order) (map[string]fpItem, error) {
	keys := map[string]bool{}
	for _, o := range orders {
		for _, p := range o.Products {
			keys[remoteKey(p.RemoteCode, p.Name)] = true
			for _, t := range flatToppings(p.Toppings, dec.I(1)) {
				keys[t.key] = true
			}
		}
	}
	list := make([]string, 0, len(keys))
	for k := range keys {
		list = append(list, k)
	}
	gone, err := soldOut(ctx, tx, companyID)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT ON (k.key) k.key, i.id, i.name FROM unnest($2::text[]) k(key)
		LEFT JOIN pos.foodpanda_items m ON m.company_id = $1 AND m.remote_key = k.key
		JOIN inventory.items i ON i.company_id = $1 AND i.deleted_at IS NULL AND i.status = 'active'
			AND (i.id = m.item_id OR (m.item_id IS NULL AND lower(i.code) = lower(k.key)))
		ORDER BY k.key, i.id`, companyID, list)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]fpItem{}
	for rows.Next() {
		var k string
		var x fpItem
		if err := rows.Scan(&k, &x.id, &x.name); err != nil {
			return nil, err
		}
		x.soldOut = slices.Contains(gone, x.id)
		out[k] = x
	}
	return out, rows.Err()
}

func lineDetail(p foodpanda.Product, sep string) string {
	var parts []string
	for _, t := range flatToppings(p.Toppings, dec.I(1)) {
		n := t.name
		if !t.qty.Equal(dec.I(1)) {
			n = t.qty.String() + " × " + n
		}
		parts = append(parts, n)
	}
	if c := strings.TrimSpace(p.Comment); c != "" {
		parts = append(parts, c)
	}
	return strings.Join(parts, sep)
}

type fpFilter struct {
	id     uuid.UUID
	board  bool // waiting, being made, and cancelled ones nobody has read
	status string
	limit  int
}

// loadFoodpandaOrders reads orders as the caller may see and decide them, newest first (the board: oldest first).
func loadFoodpandaOrders(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, d decider, f fpFilter) ([]FoodpandaOrder, error) {
	cfg, err := loadFoodpanda(ctx, tx, companyID, "")
	if err != nil || cfg == nil {
		return []FoodpandaOrder{}, err
	}
	if f.limit <= 0 {
		f.limit = 50
	}
	rows, err := tx.Query(ctx, `
		SELECT o.id, l.name, o.code, o.short_code, o.kind, o.status, o.is_test, o.received_at, o.expires_at, o.payload, coalesce(o.reject_reason, ''),
			o.ready_at, o.courier_at, o.picked_up_at, o.cancelled_at, o.status = 'cancelled' AND o.cancel_seen_at IS NULL,
			o.ticket_id, k.ticket_no, o.invoice_id, coalesce(v.doc_no, ''), coalesce(o.note, ''), coalesce(c.status, ''), coalesce(c.last_error, '')
		FROM pos.foodpanda_orders o JOIN pos.foodpanda_outlets l ON l.id = o.outlet_id
		LEFT JOIN pos.kitchen_tickets k ON k.id = o.ticket_id
		LEFT JOIN sales.invoice_keys ik ON ik.id = o.invoice_id
		LEFT JOIN sales.invoices v ON v.id = ik.id AND v.doc_date = ik.doc_date
		LEFT JOIN LATERAL (SELECT status, last_error FROM pos.foodpanda_calls c WHERE c.order_id = o.id ORDER BY c.created_at DESC, c.id DESC LIMIT 1) c ON true
		WHERE o.company_id = $1 AND ($2::uuid IS NULL OR o.id = $2) AND ($3 = '' OR o.status = $3)
		  AND (NOT $4 OR (o.received_at > now() - interval '18 hours'
		       AND (o.status IN ('waiting', 'accepted') OR (o.status = 'cancelled' AND o.cancel_seen_at IS NULL))))
		ORDER BY o.received_at DESC, o.id DESC LIMIT $5`, companyID, nullUUID(f.id), f.status, f.board, f.limit)
	if err != nil {
		return nil, err
	}
	out := []FoodpandaOrder{}
	var docs []foodpanda.Order
	for rows.Next() {
		var x FoodpandaOrder
		var payload []byte
		var o foodpanda.Order
		if err := rows.Scan(&x.ID, &x.OutletName, &x.Code, &x.ShortCode, &x.Kind, &x.Status, &x.Test, &x.ReceivedAt, &x.ExpiresAt, &payload, &x.RejectReason,
			&x.ReadyAt, &x.CourierAt, &x.PickedUpAt, &x.CancelledAt, &x.Unseen, &x.TicketID, &x.TicketNo, &x.InvoiceID, &x.DocNo, &x.Note, &x.Told, &x.ToldError); err != nil {
			rows.Close()
			return nil, err
		}
		if err := json.Unmarshal(payload, &o); err != nil {
			rows.Close()
			return nil, err
		}
		out, docs = append(out, x), append(docs, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(out) == 0 {
		return out, err
	}
	items, err := foodpandaItems(ctx, tx, companyID, docs)
	if err != nil {
		return nil, err
	}
	for i := range out {
		x, o := &out[i], docs[i]
		b := foodpandaBill(o, items)
		x.PreOrder, x.WantedAt, x.Paid = o.PreOrder, o.WantedAt(), o.Payment.Status == "paid"
		x.Customer = strings.TrimSpace(o.Customer.FirstName + " " + o.Customer.LastName)
		x.Phone, x.Comment = o.Customer.MobilePhone, strings.TrimSpace(o.Comments.CustomerComment)
		if x.Kind == foodpanda.VendorDelivery && o.Delivery != nil && o.Delivery.Address != nil {
			x.Address = o.Delivery.Address.String()
		}
		x.Total, x.OwnDiscount, x.CustomerPays, x.Collect = b.total, b.discount, dec.Money(o.Price.GrandTotal.Decimal), b.collect(o, cfg.courierPays)
		if x.Note == "" {
			x.Note = b.note
		}
		for j, p := range o.Products {
			key := remoteKey(p.RemoteCode, p.Name)
			l := FoodpandaLine{Name: p.Name, Detail: lineDetail(p, ", "), Qty: p.Quantity.Decimal, Amount: b.amounts[j], RemoteKey: key, Extras: []FoodpandaExtra{}}
			if it, ok := items[key]; ok {
				l.ItemID, l.ItemName, l.SoldOut = &it.id, it.name, it.soldOut
			}
			for _, t := range flatToppings(p.Toppings, dec.I(1)) {
				if it, ok := items[t.key]; !ok {
					l.Extras = append(l.Extras, FoodpandaExtra{Name: t.name, RemoteKey: t.key})
				} else if it.soldOut {
					l.SoldOut = true
				}
			}
			x.Lines = append(x.Lines, l)
		}
		x.RejectReasons = []string{}
		if x.Status == FoodpandaWaiting {
			x.CanAccept = d.canAccept(OrderFoodpanda)
			if o.Direct() {
				x.CanReject, x.RejectReasons = d.canReject(OrderFoodpanda), foodpanda.RejectReasons(x.Kind, x.Paid, x.Test)
			}
		}
	}
	if f.board {
		slices.Reverse(out)
	}
	return out, nil
}

// ListFoodpandaOrders lists the latest orders, newest first.
func (s *Service) ListFoodpandaOrders(ctx context.Context, status string, limit int) ([]FoodpandaOrder, error) {
	var out []FoodpandaOrder
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		d, err := newDecider(ctx, tx, id)
		if err != nil {
			return err
		}
		out, err = loadFoodpandaOrders(ctx, tx, id.CompanyID, d, fpFilter{status: status, limit: limit})
		return err
	})
	return out, err
}

// fpRow is a locked order.
type fpRow struct {
	id, outletID, terminalID uuid.UUID
	status, kind, code       string
	shortCode                string
	test                     bool
	expiresAt                *time.Time
	order                    foodpanda.Order
	ticketID, invoiceID      *uuid.UUID
	readyAt                  *time.Time
}

func lockFoodpandaOrder(ctx context.Context, tx pgx.Tx, companyID, orderID uuid.UUID) (fpRow, error) {
	var r fpRow
	var payload []byte
	err := tx.QueryRow(ctx, `SELECT o.id, o.outlet_id, l.terminal_id, o.status, o.kind, o.code, o.short_code, o.is_test, o.expires_at, o.payload, o.ticket_id, o.invoice_id, o.ready_at
		FROM pos.foodpanda_orders o JOIN pos.foodpanda_outlets l ON l.id = o.outlet_id WHERE o.id = $1 AND o.company_id = $2 FOR UPDATE OF o`, orderID, companyID).
		Scan(&r.id, &r.outletID, &r.terminalID, &r.status, &r.kind, &r.code, &r.shortCode, &r.test, &r.expiresAt, &payload, &r.ticketID, &r.invoiceID, &r.readyAt)
	if err == pgx.ErrNoRows {
		return r, apperr.NotFound("Foodpanda order")
	}
	if err != nil {
		return r, err
	}
	return r, json.Unmarshal(payload, &r.order)
}

func (r fpRow) label() string {
	n := r.shortCode
	if n == "" {
		n = r.code
	}
	l := "Foodpanda #" + n
	if r.test {
		l = "TEST " + l
	}
	return l
}

// tell queues an answer for Foodpanda. An empty address means Foodpanda does not want it for this order.
func (r fpRow) tell(ctx context.Context, tx pgx.Tx, id tenancy.Identity, kind, target string, body any, within time.Duration) error {
	if target == "" {
		return nil
	}
	var b []byte
	if body != nil {
		b = mustJSON(body)
	}
	// A moment later than now: Foodpanda refuses an answer that arrives before we have acknowledged the order.
	_, err := tx.Exec(ctx, `INSERT INTO pos.foodpanda_calls (id, tenant_id, company_id, outlet_id, order_id, kind, method, url, body, next_attempt_at, give_up_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, now() + interval '1 second', now() + make_interval(secs => $10))`,
		ids.New(), id.TenantID, id.CompanyID, r.outletID, r.id, kind, http.MethodPost, target, b, within.Seconds())
	return err
}

// FoodpandaDecideInput accepts or refuses an order.
type FoodpandaDecideInput struct {
	Action      string `json:"action"`       // accept, reject
	PrepMinutes int    `json:"prep_minutes"` // accept: 0 keeps the time Foodpanda gave, else the rule's
	Reason      string `json:"reason"`       // reject: one of the order's reject_reasons
	Message     string `json:"message"`
	// Lines are the dishes (their places in the order, from 0) that are not available, with ITEM_UNAVAILABLE.
	Lines []int `json:"lines"`
	// SoldOut also marks those dishes sold out for the rest of the day, here and on Foodpanda.
	SoldOut bool `json:"sold_out"`
}

// DecideFoodpanda accepts or refuses a waiting order.
func (s *Service) DecideFoodpanda(ctx context.Context, orderID uuid.UUID, in FoodpandaDecideInput) (FoodpandaOrder, error) {
	return s.withFoodpandaOrder(ctx, orderID, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity, d decider, r fpRow) error {
		if r.status != FoodpandaWaiting {
			return apperr.Conflict("not_waiting", "this order was already %s", strings.ReplaceAll(r.status, "_", " "))
		}
		switch in.Action {
		case "accept":
			if in.PrepMinutes < 0 || in.PrepMinutes > 240 {
				return apperr.Validation("bad_minutes", "minutes are between 0 and 240")
			}
			if !d.canAccept(OrderFoodpanda) {
				return apperr.Forbidden("accept_not_allowed", "your role cannot accept Foodpanda orders")
			}
			return s.acceptFoodpanda(ctx, tx, id, d.settings.rule(OrderFoodpanda), r, in.PrepMinutes)
		case "reject":
			if !d.canReject(OrderFoodpanda) {
				return apperr.Forbidden("reject_not_allowed", "your role cannot refuse Foodpanda orders")
			}
			return rejectFoodpanda(ctx, tx, id, r, in)
		}
		return apperr.Validation("bad_action", "action is accept or reject")
	})
}

func (s *Service) withFoodpandaOrder(ctx context.Context, orderID uuid.UUID, fn func(context.Context, pgx.Tx, tenancy.Identity, decider, fpRow) error) (FoodpandaOrder, error) {
	var out FoodpandaOrder
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		r, err := lockFoodpandaOrder(ctx, tx, id.CompanyID, orderID)
		if err != nil {
			return err
		}
		d, err := newDecider(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := fn(ctx, tx, id, d, r); err != nil {
			return err
		}
		list, err := loadFoodpandaOrders(ctx, tx, id.CompanyID, d, fpFilter{id: orderID})
		if err != nil {
			return err
		}
		out = list[0]
		return record(ctx, tx, SrcFoodpandaOrder, orderID, audit.ActionUpdate, EventFoodpandaChanged, map[string]any{
			"order_id": orderID, "code": out.Code, "status": out.Status, "reason": out.RejectReason, "invoice_id": out.InvoiceID})
	})
	if err == nil {
		WakeFoodpanda()
	}
	return out, err
}

func (s *Service) acceptFoodpanda(ctx context.Context, tx pgx.Tx, id tenancy.Identity, rule OrderRule, r fpRow, prep int) error {
	now := time.Now()
	o := r.order
	if o.Direct() && r.expiresAt != nil && now.After(*r.expiresAt) {
		return apperr.Conflict("order_expired", "too late: Foodpanda has cancelled this order because nobody answered in time")
	}
	cfg, err := loadFoodpanda(ctx, tx, id.CompanyID, "")
	if err != nil {
		return err
	}
	items, err := foodpandaItems(ctx, tx, id.CompanyID, []foodpanda.Order{o})
	if err != nil {
		return err
	}
	b := foodpandaBill(o, items)
	if len(b.unmatched) > 0 {
		return apperr.Conflict("dish_not_matched", "choose which item this is first: %s", strings.Join(b.unmatched, ", "))
	}
	var shiftID uuid.UUID
	var till string
	err = tx.QueryRow(ctx, `SELECT t.name, coalesce(s.id, '00000000-0000-0000-0000-000000000000') FROM pos.terminals t
		LEFT JOIN pos.shifts s ON s.terminal_id = t.id AND s.status = 'open' WHERE t.id = $1`, r.terminalID).Scan(&till, &shiftID)
	if err != nil {
		return err
	}
	if shiftID == uuid.Nil {
		return apperr.Conflict("till_closed", "open a shift on %s first: Foodpanda orders are sold in it", till)
	}

	// The kitchen's ticket.
	wanted := o.WantedAt()
	minutes := prep
	if minutes == 0 {
		minutes = rule.PrepMinutes
	}
	due := dueAt(minutes)
	if prep == 0 && wanted != nil && r.kind != foodpanda.VendorDelivery {
		due = wanted
	}
	ticket := TicketInput{ShiftID: shiftID, OrderType: OrderFoodpanda, Label: r.label(), agreed: true, due: due}
	for i, p := range o.Products {
		detail := lineDetail(p, "\n")
		if c := strings.TrimSpace(o.Comments.CustomerComment); c != "" && i == 0 {
			detail = strings.TrimSpace(detail + "\nWhole order: " + c)
		}
		ticket.Lines = append(ticket.Lines, KitchenLineInput{ItemID: items[remoteKey(p.RemoteCode, p.Name)].id, Name: p.Name, Detail: detail, Qty: p.Quantity.Decimal})
	}
	sys := foodpandaIdentity(ctx, id)
	k, err := s.SendTicket(sys, ticket)
	if err != nil {
		return err
	}

	// The sale. A test order is cooked by nobody and paid by nobody: it only shows that the connection works.
	var invoiceID *uuid.UUID
	if !r.test {
		res, err := s.sellFoodpanda(sys, tx, cfg, shiftID, r, b)
		if err != nil {
			return err
		}
		invoiceID = &res.ID
	}
	if _, err := tx.Exec(ctx, `UPDATE pos.foodpanda_orders SET status = 'accepted', decided_at = now(), decided_by = $2, ticket_id = $3, invoice_id = $4, note = $5 WHERE id = $1`,
		r.id, nullUUID(id.UserID), k.ID, invoiceID, nullStr(b.note)); err != nil {
		return err
	}
	if !o.Direct() {
		return nil // accepted on Foodpanda's own device already
	}

	// Foodpanda wants a time at least two minutes ahead: for the rider and the customer who collects, when it is
	// ready; for the restaurant's own delivery, when it arrives.
	ready := now.Add(time.Duration(max(minutes, 5)) * time.Minute)
	at := ready
	if r.kind == foodpanda.VendorDelivery {
		at = ready.Add(20 * time.Minute)
	}
	if wanted != nil && (prep == 0 || r.kind == foodpanda.OwnDelivery || wanted.After(at)) {
		at = *wanted
	}
	if soonest := now.Add(3 * time.Minute); at.Before(soonest) {
		at = soonest
	}
	return r.tell(ctx, tx, id, "accept", o.CallbackURLs.Accepted, map[string]any{
		"status": "order_accepted", "acceptanceTime": at.UTC().Format(time.RFC3339), "remoteOrderId": r.id.String()}, 5*time.Minute)
}

// sellFoodpanda posts the order's receipt at Foodpanda's prices.
func (s *Service) sellFoodpanda(ctx context.Context, tx pgx.Tx, cfg *foodpandaConfig, shiftID uuid.UUID, r fpRow, b fpBill) (SaleResult, error) {
	o := r.order
	sold := b.sold
	if b.fees.IsPositive() {
		sold = append(sold, fpSold{itemID: cfg.feeItemID, qty: dec.I(1), gross: dec.Money(b.fees)})
	}
	in := SaleInput{ShiftID: shiftID, CustomerID: cfg.customerID, ClientUUID: r.id, OrderType: OrderTakeaway, OverrideCredit: true,
		Notes: r.label() + " " + r.code}
	collect := b.collect(o, cfg.courierPays)
	method := "cash"
	if r.kind == foodpanda.VendorDelivery {
		method, in.OrderType = TenderCOD, OrderDelivery
		in.Delivery = &DeliveryInput{CustomerName: strings.TrimSpace(o.Customer.FirstName + " " + o.Customer.LastName), Phone: o.Customer.MobilePhone, Address: "See Foodpanda", Notes: o.Comments.CustomerComment}
		if o.Delivery != nil && o.Delivery.Address != nil {
			if a := o.Delivery.Address.String(); a != "" {
				in.Delivery.Address = a
			}
		}
		if strings.TrimSpace(in.Delivery.Phone) == "" {
			in.Delivery.Phone = r.label()
		}
	}
	if collect.IsPositive() {
		in.Tenders = []sales.Tender{{Method: method, Amount: collect, Reference: r.code}}
	}
	post := func(t pgx.Tx, scale []dec.Decimal) (SaleResult, error) {
		in.Lines = nil
		for i, l := range sold {
			gross, disc := l.gross, l.disc
			if scale != nil {
				gross, disc = gross.Mul(scale[i]), dec.Money(disc.Mul(scale[i]))
			}
			price := dec.Div(gross, l.qty)
			in.Lines = append(in.Lines, sales.SaleLine{ItemID: l.itemID, Qty: l.qty, UnitPrice: &price, Discount: disc, Note: l.note}.AsAgreed())
		}
		return s.sellTx(ctx, t, in, sellOpts{})
	}
	sp, err := tx.Begin(ctx)
	if err != nil {
		return SaleResult{}, err
	}
	defer func() { _ = sp.Rollback(ctx) }()
	res, err := post(sp, nil)
	if err != nil {
		return res, err
	}
	if !res.Tax.IsPositive() || res.Total.Sub(b.total).Abs().LessThan(dec.I(1)) {
		return res, sp.Commit(ctx)
	}
	// The company adds tax on top of its prices; Foodpanda's prices hold it. Take it out and post again.
	scale := make([]dec.Decimal, len(sold))
	for i, l := range sold {
		scale[i] = dec.I(1)
		if got := res.Lines[i].LineTotal.Add(res.Lines[i].TaxAmount); got.IsPositive() {
			scale[i] = dec.Div(l.gross.Sub(l.disc), got)
		}
	}
	if err := sp.Rollback(ctx); err != nil {
		return res, err
	}
	return post(tx, scale)
}

func rejectFoodpanda(ctx context.Context, tx pgx.Tx, id tenancy.Identity, r fpRow, in FoodpandaDecideInput) error {
	o := r.order
	if !o.Direct() {
		return apperr.Conflict("accepted_on_device", "this order was accepted on Foodpanda's device; only Foodpanda can cancel it")
	}
	if !slices.Contains(foodpanda.RejectReasons(r.kind, o.Payment.Status == "paid", r.test), in.Reason) {
		return apperr.Validation("reason_required", "choose one of Foodpanda's reasons for this kind of order")
	}
	in.Message = strings.TrimSpace(in.Message)
	body := map[string]any{"status": "order_rejected", "reason": in.Reason}
	if in.Message != "" {
		body["message"] = in.Message
	}
	if in.Reason == "ITEM_UNAVAILABLE" && len(in.Lines) > 0 {
		items, err := foodpandaItems(ctx, tx, id.CompanyID, []foodpanda.Order{o})
		if err != nil {
			return err
		}
		var gone []map[string]string
		for _, i := range in.Lines {
			if i < 0 || i >= len(o.Products) {
				return apperr.Validation("bad_line", "the order has no such dish")
			}
			p := o.Products[i]
			if p.ID != "" {
				gone = append(gone, map[string]string{"id": p.ID, "type": "PRODUCT"})
			}
			if it, ok := items[remoteKey(p.RemoteCode, p.Name)]; ok && in.SoldOut {
				if !can(ctx, PermKitchenSoldOut) {
					return apperr.Forbidden("sold_out_not_allowed", "your role cannot mark dishes sold out")
				}
				if err := setSoldOut(ctx, tx, id, it.id, true); err != nil {
					return err
				}
			}
		}
		if len(gone) > 0 {
			body["unavailableItems"] = gone
		}
		if in.SoldOut {
			if err := foodpandaSoldOut(ctx, tx, id); err != nil {
				return err
			}
		}
	}
	reason := in.Reason
	if in.Message != "" {
		reason += ": " + in.Message
	}
	if _, err := tx.Exec(ctx, `UPDATE pos.foodpanda_orders SET status = 'rejected', decided_at = now(), decided_by = $2, reject_reason = $3, note = NULL WHERE id = $1`,
		r.id, nullUUID(id.UserID), reason); err != nil {
		return err
	}
	return r.tell(ctx, tx, id, "reject", o.CallbackURLs.Rejected, body, 5*time.Minute)
}

// HandOverFoodpanda marks an accepted order as collected (by the rider or the customer) or sent out.
func (s *Service) HandOverFoodpanda(ctx context.Context, orderID uuid.UUID) (FoodpandaOrder, error) {
	return s.withFoodpandaOrder(ctx, orderID, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity, _ decider, r fpRow) error {
		if r.status != FoodpandaAccepted {
			return apperr.Conflict("not_accepted", "only an accepted order can be handed over; this one is %s", strings.ReplaceAll(r.status, "_", " "))
		}
		return pickedUp(ctx, tx, id, r, true)
	})
}

// pickedUp closes the order; tell says so to Foodpanda, which it wants for orders its own riders do not carry.
func pickedUp(ctx context.Context, tx pgx.Tx, id tenancy.Identity, r fpRow, tell bool) error {
	if _, err := tx.Exec(ctx, `UPDATE pos.foodpanda_orders SET status = 'picked_up', picked_up_at = now(), ready_at = coalesce(ready_at, now()) WHERE id = $1`, r.id); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE pos.kitchen_lines SET status = 'served', served_at = now(), started_at = coalesce(started_at, now()), ready_at = coalesce(ready_at, now()), updated_at = now()
		WHERE ticket_id = $1 AND status IN ('new', 'preparing', 'ready')`, r.ticketID); err != nil {
		return err
	}
	if !tell || r.kind == foodpanda.OwnDelivery || r.order.CallbackURLs == nil {
		return nil
	}
	return r.tell(ctx, tx, id, "picked_up", r.order.CallbackURLs.PickedUp, map[string]any{"status": "order_picked_up"}, 15*time.Minute)
}

// SeenFoodpanda marks a cancelled order as read.
func (s *Service) SeenFoodpanda(ctx context.Context, orderID uuid.UUID) (FoodpandaOrder, error) {
	return s.withFoodpandaOrder(ctx, orderID, func(ctx context.Context, tx pgx.Tx, _ tenancy.Identity, _ decider, r fpRow) error {
		_, err := tx.Exec(ctx, `UPDATE pos.foodpanda_orders SET cancel_seen_at = now() WHERE id = $1 AND status = 'cancelled'`, r.id)
		return err
	})
}

// RetellFoodpanda sends an answer that did not get through again.
func (s *Service) RetellFoodpanda(ctx context.Context, orderID uuid.UUID) (FoodpandaOrder, error) {
	return s.withFoodpandaOrder(ctx, orderID, func(ctx context.Context, tx pgx.Tx, _ tenancy.Identity, _ decider, r fpRow) error {
		tag, err := tx.Exec(ctx, `UPDATE pos.foodpanda_calls SET status = 'pending', next_attempt_at = now(), lease_until = NULL, give_up_at = now() + interval '5 minutes'
			WHERE order_id = $1 AND status = 'failed'`, r.id)
		if err == nil && tag.RowsAffected() == 0 {
			return apperr.Conflict("nothing_to_send", "Foodpanda has every answer of this order")
		}
		return err
	})
}

// foodpandaReady tells Foodpanda's rider when the last dish of an order is ready. Called when dishes move.
func foodpandaReady(ctx context.Context, tx pgx.Tx, id tenancy.Identity, lineIDs []uuid.UUID) error {
	rows, err := tx.Query(ctx, `
		SELECT o.id FROM pos.foodpanda_orders o WHERE o.company_id = $2 AND o.status = 'accepted' AND o.ready_at IS NULL
		  AND o.ticket_id IN (SELECT ticket_id FROM pos.kitchen_lines WHERE id = ANY($1))
		  AND NOT EXISTS (SELECT 1 FROM pos.kitchen_lines l WHERE l.ticket_id = o.ticket_id AND l.status IN ('new', 'preparing'))`, lineIDs, id.CompanyID)
	if err != nil {
		return err
	}
	done, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return err
	}
	for _, o := range done {
		r, err := lockFoodpandaOrder(ctx, tx, id.CompanyID, o)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE pos.foodpanda_orders SET ready_at = now() WHERE id = $1`, o); err != nil {
			return err
		}
		if r.order.CallbackURLs == nil {
			continue
		}
		if err := r.tell(ctx, tx, id, "prepared", r.order.CallbackURLs.Prepared, nil, 15*time.Minute); err != nil {
			return err
		}
	}
	return nil
}

// foodpandaDelivery follows the restaurant's own rider: sent out is picked up; a returned order was voided there.
func foodpandaDelivery(ctx context.Context, tx pgx.Tx, id tenancy.Identity, invoiceID uuid.UUID, action string) error {
	var orderID uuid.UUID
	err := tx.QueryRow(ctx, `SELECT id FROM pos.foodpanda_orders WHERE invoice_id = $1 AND company_id = $2`, invoiceID, id.CompanyID).Scan(&orderID)
	if err == pgx.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	r, err := lockFoodpandaOrder(ctx, tx, id.CompanyID, orderID)
	if err != nil {
		return err
	}
	switch {
	case action == "dispatch" && r.status == FoodpandaAccepted:
		return pickedUp(ctx, tx, id, r, true)
	case action == "returned" && r.status != FoodpandaCancelled:
		_, err = tx.Exec(ctx, `UPDATE pos.foodpanda_orders SET status = 'cancelled', cancelled_at = now(), cancel_seen_at = now(), note = 'Came back: the sale was cancelled' WHERE id = $1`, orderID)
	}
	return err
}

// cancelFoodpanda takes a cancelled order out of the kitchen and out of the books. What was cooked is written off.
func (s *Service) cancelFoodpanda(ctx context.Context, tx pgx.Tx, id tenancy.Identity, r fpRow, why string) error {
	reason := "Cancelled by Foodpanda"
	if why = strings.TrimSpace(why); why != "" {
		reason += ": " + why
	}
	if len(reason) > 300 {
		reason = reason[:300]
	}
	note := reason
	switch r.status {
	case FoodpandaWaiting:
	case FoodpandaPickedUp:
		// It has left the restaurant: the sale stands until someone decides with Foodpanda who pays.
		_, err := tx.Exec(ctx, `UPDATE pos.foodpanda_orders SET note = $2 WHERE id = $1`, r.id, reason+" after it was handed over. The sale is unchanged; settle it with Foodpanda")
		return err
	case FoodpandaAccepted:
		rows, err := tx.Query(ctx, `SELECT id, qty - voided_qty, status FROM pos.kitchen_lines WHERE ticket_id = $1 AND status <> 'voided' ORDER BY id FOR UPDATE`, r.ticketID)
		if err != nil {
			return err
		}
		type dish struct {
			id     uuid.UUID
			left   dec.Decimal
			status string
		}
		dishes, err := pgx.CollectRows(rows, func(x pgx.CollectableRow) (dish, error) {
			var d dish
			return d, x.Scan(&d.id, &d.left, &d.status)
		})
		if err != nil {
			return err
		}
		if r.invoiceID != nil {
			sp, err := tx.Begin(ctx)
			if err != nil {
				return err
			}
			if err := s.undoSaleTx(foodpandaIdentity(ctx, id), sp, VoidInput{InvoiceID: *r.invoiceID, Reason: reason}); err != nil {
				_ = sp.Rollback(ctx)
				note += ". Its sale could not be cancelled (" + problem(err) + "): take a return for it"
			} else {
				if _, err := sp.Exec(ctx, `UPDATE pos.deliveries SET status = 'returned', returned_at = now(), return_reason = $2, updated_at = now() WHERE invoice_id = $1`, *r.invoiceID, reason); err != nil {
					return err
				}
				if err := sp.Commit(ctx); err != nil {
					return err
				}
			}
		}
		for _, d := range dishes {
			if r.test && (d.status == "ready" || d.status == "served") {
				d.status = "preparing" // a test order wastes nothing
			}
			if _, err := voidLine(foodpandaIdentity(ctx, id), tx, id, d.id, d.left, d.status, reason, nil, nil); err != nil {
				return err
			}
		}
	default:
		return nil
	}
	if _, err := tx.Exec(ctx, `UPDATE pos.foodpanda_calls SET status = 'failed', last_error = 'the order was cancelled' WHERE order_id = $1 AND status = 'pending'`, r.id); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE pos.foodpanda_orders SET status = 'cancelled', cancelled_at = now(), note = $2 WHERE id = $1`, r.id, note)
	return err
}

// problem is an error in words for a person.
func problem(err error) string {
	var ae *apperr.Error
	if errors.As(err, &ae) {
		if ae.Detail != "" {
			return ae.Detail
		}
		return ae.Title
	}
	return "internal error"
}
