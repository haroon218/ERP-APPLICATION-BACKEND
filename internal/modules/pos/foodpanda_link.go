package pos

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/modules/pos/foodpanda"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/ids"
)

// The link with Foodpanda: its requests to us (new order, status update), and the sender of our answers.

const foodpandaMaxBody = 1 << 20

// MountPublic registers the addresses Foodpanda calls. Each request proves itself with a token signed with the secret
// Foodpanda gave the company; an outlet that does not exist is answered like a bad token.
func MountPublic(r chi.Router, d httpx.Deps) {
	s := New(d.Pool)
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	r.With(auth.Public).Post("/foodpanda/order/{remoteId}", func(w http.ResponseWriter, r *http.Request) {
		ctx, outletID, ok := s.foodpandaCaller(r)
		if !ok {
			httpx.JSON(w, http.StatusUnauthorized, map[string]string{"message": "unauthorized"})
			return
		}
		refuse := func(why string) {
			httpx.JSON(w, http.StatusBadRequest, map[string]string{"reason": "TECHNICAL_PROBLEM", "message": why})
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, foodpandaMaxBody))
		if err != nil {
			refuse("the order is too large or was cut off")
			return
		}
		var o foodpanda.Order
		if err := json.Unmarshal(raw, &o); err != nil {
			refuse("the order cannot be read: " + err.Error())
			return
		}
		if why := o.Check(); why != "" {
			refuse(why)
			return
		}
		id, err := s.receiveFoodpanda(ctx, outletID, o, raw)
		if err != nil {
			log.Error("foodpanda order not stored", "outlet_id", outletID, "err", err)
			httpx.JSON(w, http.StatusInternalServerError, map[string]string{"message": "the order could not be stored; send it again"})
			return
		}
		httpx.JSON(w, http.StatusOK, map[string]any{"remoteResponse": map[string]string{"remoteOrderId": id.String()}})
	})
	r.With(auth.Public).Put("/foodpanda/remoteId/{remoteId}/remoteOrder/{remoteOrderId}/posOrderStatus", func(w http.ResponseWriter, r *http.Request) {
		ctx, outletID, ok := s.foodpandaCaller(r)
		if !ok {
			httpx.JSON(w, http.StatusUnauthorized, map[string]string{"message": "unauthorized"})
			return
		}
		orderID, err := uuid.Parse(chi.URLParam(r, "remoteOrderId"))
		var in struct {
			Status  string `json:"status"`
			Message string `json:"message"`
		}
		if err == nil {
			err = json.NewDecoder(http.MaxBytesReader(w, r.Body, foodpandaMaxBody)).Decode(&in)
		}
		if err != nil {
			httpx.JSON(w, http.StatusBadRequest, map[string]string{"message": "the update cannot be read"})
			return
		}
		switch err := s.updateFoodpanda(ctx, outletID, orderID, in.Status, in.Message); {
		case errors.Is(err, pgx.ErrNoRows):
			httpx.JSON(w, http.StatusNotFound, map[string]string{"message": "no such order"})
		case err != nil:
			log.Error("foodpanda update failed", "order_id", orderID, "status", in.Status, "err", err)
			httpx.JSON(w, http.StatusInternalServerError, map[string]string{"message": "try again"})
		default:
			httpx.JSON(w, http.StatusOK, map[string]string{"message": "OK"})
		}
	})
}

// foodpandaCaller finds the outlet a request names and checks its token. The context returned acts for the company.
func (s *Service) foodpandaCaller(r *http.Request) (context.Context, uuid.UUID, bool) {
	ctx := r.Context()
	var id tenancy.Identity
	var outletID uuid.UUID
	if err := s.Pool.QueryRow(ctx, `SELECT tenant_id, company_id, outlet_id FROM pos.foodpanda_outlet($1)`, chi.URLParam(r, "remoteId")).
		Scan(&id.TenantID, &id.CompanyID, &outletID); err != nil {
		return ctx, outletID, false
	}
	ctx = tenancy.WithIdentity(ctx, id)
	ok := false
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		c, err := loadFoodpanda(ctx, tx, id.CompanyID, "")
		if err != nil || c == nil || !c.active {
			return err
		}
		secret, err := foodpandaOpen(id.CompanyID, "secret", c.sealedSecret)
		ok = err == nil && foodpanda.VerifyToken(r.Header.Get("Authorization"), secret)
		return err
	})
	return ctx, outletID, ok && err == nil
}

// receiveFoodpanda stores an order once (Foodpanda sends it again when our answer is slow) and accepts it at once
// when the rule says so. It returns our id of the order.
func (s *Service) receiveFoodpanda(ctx context.Context, outletID uuid.UUID, o foodpanda.Order, raw []byte) (uuid.UUID, error) {
	var orderID uuid.UUID
	fresh := false
	auto := false
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		orderID = ids.New()
		tag, err := tx.Exec(ctx, `
			INSERT INTO pos.foodpanda_orders (id, tenant_id, company_id, outlet_id, token, code, short_code, kind, payload, is_test, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11) ON CONFLICT (company_id, token) DO NOTHING`,
			orderID, id.TenantID, id.CompanyID, outletID, o.Token, o.Code, o.ShortCode, o.Kind(), raw, o.Test, o.ExpiryDate)
		if err != nil {
			return err
		}
		if fresh = tag.RowsAffected() == 1; !fresh {
			return tx.QueryRow(ctx, `SELECT id FROM pos.foodpanda_orders WHERE company_id = $1 AND token = $2`, id.CompanyID, o.Token).Scan(&orderID)
		}
		settings, err := loadOrderSettings(ctx, tx, id.CompanyID)
		if err != nil {
			return err
		}
		auto = !o.Direct() || settings.rule(OrderFoodpanda).Accept == AcceptAuto
		return record(ctx, tx, SrcFoodpandaOrder, orderID, audit.ActionCreate, EventFoodpandaChanged, map[string]any{"order_id": orderID, "code": o.Code, "status": FoodpandaWaiting})
	})
	if err != nil || !fresh || !auto {
		return orderID, err
	}
	// Whatever stops it (a dish not matched, no open till, sold out) leaves the order waiting for a person.
	if _, err := s.DecideFoodpanda(ctx, orderID, FoodpandaDecideInput{Action: "accept"}); err != nil {
		why := problem(err)
		err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE pos.foodpanda_orders SET note = $2 WHERE id = $1 AND status = 'waiting'`, orderID, "Not accepted by itself: "+why)
			return err
		})
		return orderID, err
	}
	return orderID, nil
}

// updateFoodpanda takes a status update. Updates we do not use are acknowledged: the platform adds new ones.
func (s *Service) updateFoodpanda(ctx context.Context, outletID, orderID uuid.UUID, status, message string) error {
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		var found uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT id FROM pos.foodpanda_orders WHERE id = $1 AND outlet_id = $2`, orderID, outletID).Scan(&found); err != nil {
			return err
		}
		r, err := lockFoodpandaOrder(ctx, tx, id.CompanyID, orderID)
		if err != nil {
			return err
		}
		switch status {
		case "ORDER_CANCELLED":
			if r.status == FoodpandaCancelled || r.status == FoodpandaRejected {
				return nil
			}
			err = s.cancelFoodpanda(ctx, tx, id, r, message)
		case "ORDER_PICKED_UP":
			if r.status != FoodpandaAccepted {
				return nil
			}
			err = pickedUp(ctx, tx, id, r, false)
		case "COURIER_ARRIVED_AT_VENDOR":
			_, err = tx.Exec(ctx, `UPDATE pos.foodpanda_orders SET courier_at = coalesce(courier_at, now()) WHERE id = $1`, orderID)
		default:
			return nil
		}
		if err != nil {
			return err
		}
		return record(ctx, tx, SrcFoodpandaOrder, orderID, audit.ActionUpdate, EventFoodpandaChanged, map[string]any{"order_id": orderID, "code": r.code, "foodpanda": status})
	})
}

// ---------------------------------------------------------------------------------------------
// Sold out

// foodpandaSoldOut tells every outlet's menu on Foodpanda what is sold out now and what is back, after a change here.
// Foodpanda brings a dish back by itself at the time it was given.
func foodpandaSoldOut(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
	c, err := loadFoodpanda(ctx, tx, id.CompanyID, "")
	if err != nil || c == nil || !c.active {
		return err
	}
	outlets, err := listOutlets(ctx, tx, id.CompanyID)
	if err != nil {
		return err
	}
	// Dishes on sale only: an ingredient is not on Foodpanda's menu.
	rows, err := tx.Query(ctx, `
		WITH RECURSIVE gone(item_id, until) AS (
			SELECT item_id, coalesce(until, 'infinity') FROM pos.sold_out WHERE company_id = $1 AND (until IS NULL OR until > now())
			UNION
			SELECT b.item_id, g.until FROM gone g JOIN mfg.bom_lines l ON l.component_item_id = g.item_id AND NOT l.is_byproduct AND l.substitute_of IS NULL
				JOIN mfg.boms b ON b.id = l.bom_id AND b.company_id = $1 AND b.is_active AND b.is_default
				JOIN inventory.items i ON i.id = b.item_id AND i.item_type = 'combo'
		)
		SELECT i.id, coalesce(m.remote_key, i.code), nullif(max(g.until), 'infinity') FROM gone g JOIN inventory.items i ON i.id = g.item_id
		LEFT JOIN pos.foodpanda_items m ON m.company_id = $1 AND m.item_id = i.id AND m.remote_key NOT LIKE 'name:%'
		WHERE m.remote_key IS NOT NULL OR coalesce(i.sale_price, 0) > 0
		GROUP BY i.id, coalesce(m.remote_key, i.code) ORDER BY 2`, id.CompanyID)
	if err != nil {
		return err
	}
	type dish struct {
		item  uuid.UUID
		code  string
		until *time.Time
	}
	scan := func(r pgx.CollectableRow) (dish, error) {
		var d dish
		return d, r.Scan(&d.item, &d.code, &d.until)
	}
	gone, err := pgx.CollectRows(rows, scan)
	if err != nil {
		return err
	}
	same := func(a, b *time.Time) bool { return (a == nil) == (b == nil) && (a == nil || a.Equal(*b)) }
	for _, o := range outlets {
		if !o.IsActive || o.ChainCode == "" {
			continue
		}
		if _, err := tx.Exec(ctx, `DELETE FROM pos.foodpanda_unavailable WHERE outlet_id = $1 AND until <= now()`, o.ID); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT item_id, remote_code, until FROM pos.foodpanda_unavailable WHERE outlet_id = $1 ORDER BY remote_code`, o.ID)
		if err != nil {
			return err
		}
		told, err := pgx.CollectRows(rows, scan)
		if err != nil {
			return err
		}
		known := map[uuid.UUID]dish{}
		for _, d := range told {
			known[d.item] = d
		}
		var order []string
		off := map[string][]string{}
		for _, d := range gone {
			if k, ok := known[d.item]; ok {
				delete(known, d.item)
				if same(k.until, d.until) {
					continue
				}
			}
			until := ""
			if d.until != nil {
				until = d.until.UTC().Format(time.RFC3339)
			}
			if off[until] == nil {
				order = append(order, until)
			}
			off[until] = append(off[until], d.code)
			if _, err := tx.Exec(ctx, `INSERT INTO pos.foodpanda_unavailable (outlet_id, item_id, tenant_id, remote_code, until) VALUES ($1, $2, $3, $4, $5)
				ON CONFLICT (outlet_id, item_id) DO UPDATE SET remote_code = excluded.remote_code, until = excluded.until`, o.ID, d.item, id.TenantID, d.code, d.until); err != nil {
				return err
			}
		}
		var back []string
		for _, d := range told {
			if _, ok := known[d.item]; ok {
				back = append(back, d.code)
				if _, err := tx.Exec(ctx, `DELETE FROM pos.foodpanda_unavailable WHERE outlet_id = $1 AND item_id = $2`, o.ID, d.item); err != nil {
					return err
				}
			}
		}
		send := func(body map[string]any) error {
			body["globalEntityId"], body["type"] = o.GlobalEntityID, "ITEM"
			_, err := tx.Exec(ctx, `INSERT INTO pos.foodpanda_calls (id, tenant_id, company_id, outlet_id, kind, method, url, body, give_up_at)
				VALUES ($1, $2, $3, $4, 'availability', 'PUT', $5, $6, now() + interval '6 hours')`, ids.New(), id.TenantID, id.CompanyID, o.ID,
				"/v2/chains/"+pathPart(o.ChainCode)+"/vendors/"+pathPart(o.RemoteID)+"/catalog/items/availability", mustJSON(body))
			return err
		}
		if len(back) > 0 {
			if err := send(map[string]any{"items": back, "isAvailable": true}); err != nil {
				return err
			}
		}
		for _, until := range order {
			body := map[string]any{"items": off[until], "isAvailable": false}
			if until != "" {
				body["willBeAvailable"], body["atTimeStamp"] = "AT_TIMESTAMP", until
			}
			if err := send(body); err != nil {
				return err
			}
		}
	}
	return nil
}

// ---------------------------------------------------------------------------------------------
// Sending

var foodpandaWake = make(chan struct{}, 1)

// WakeFoodpanda has the sender look for work soon, instead of at its next round.
func WakeFoodpanda() {
	time.AfterFunc(1100*time.Millisecond, func() {
		select {
		case foodpandaWake <- struct{}{}:
		default:
		}
	})
}

// RunFoodpanda sends the answers to Foodpanda until ctx is done. The API runs it, not the worker: an order has minutes
// to be answered, and a small installation has no worker. Several may run; a lease keeps a call from going out twice.
func RunFoodpanda(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger, every time.Duration) {
	s := New(pool)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if _, err := s.SendFoodpandaDue(ctx); err != nil && ctx.Err() == nil {
			log.Warn("foodpanda answers not sent", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-foodpandaWake:
		}
	}
}

// SendFoodpandaDue sends what is due for every company and returns how many calls Foodpanda took.
func (s *Service) SendFoodpandaDue(ctx context.Context) (int, error) {
	rows, err := s.Pool.Query(ctx, `SELECT tenant_id, company_id FROM pos.foodpanda_due()`)
	if err != nil {
		return 0, err
	}
	due, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (tenancy.Identity, error) {
		var id tenancy.Identity
		return id, r.Scan(&id.TenantID, &id.CompanyID)
	})
	if err != nil {
		return 0, err
	}
	sent := 0
	var errs []error
	for _, id := range due {
		n, err := s.sendFoodpanda(tenancy.WithIdentity(ctx, id), id)
		sent += n
		errs = append(errs, err)
	}
	return sent, errors.Join(errs...)
}

type fpCall struct {
	id                uuid.UUID
	orderID           *uuid.UUID
	kind, method, url string
	body              []byte
	attempts          int
	giveUp            time.Time
}

func (s *Service) sendFoodpanda(ctx context.Context, id tenancy.Identity) (int, error) {
	var calls []fpCall
	var cl *foodpanda.Client
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		c, err := loadFoodpanda(ctx, tx, id.CompanyID, "")
		if err != nil || c == nil {
			return err
		}
		if cl, err = c.client(id.CompanyID); err != nil {
			return err
		}
		// An order's answers go in order: "ready" waits for "accepted".
		rows, err := tx.Query(ctx, `
			UPDATE pos.foodpanda_calls c SET lease_until = now() + interval '1 minute', attempts = c.attempts + 1 WHERE c.id IN (
				SELECT x.id FROM pos.foodpanda_calls x WHERE x.company_id = $1 AND x.status = 'pending' AND x.next_attempt_at <= now()
				  AND (x.lease_until IS NULL OR x.lease_until < now())
				  AND NOT EXISTS (SELECT 1 FROM pos.foodpanda_calls e WHERE e.status = 'pending' AND e.id < x.id AND e.outlet_id = x.outlet_id AND e.order_id IS NOT DISTINCT FROM x.order_id)
				ORDER BY x.id LIMIT 20 FOR UPDATE SKIP LOCKED)
			RETURNING c.id, c.order_id, c.kind, c.method, c.url, c.body, c.attempts, c.give_up_at`, id.CompanyID)
		if err != nil {
			return err
		}
		calls, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (fpCall, error) {
			var x fpCall
			return x, r.Scan(&x.id, &x.orderID, &x.kind, &x.method, &x.url, &x.body, &x.attempts, &x.giveUp)
		})
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("company %s: %w", id.CompanyID, err)
	}
	sent := 0
	for _, c := range calls {
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		_, callErr := cl.Do(cctx, c.method, c.url, c.body, nil)
		cancel()
		if err := s.settleCall(ctx, id, c, callErr); err != nil {
			return sent, err
		}
		if callErr == nil {
			sent++
			WakeFoodpanda() // the order's next answer
		}
	}
	return sent, nil
}

// settleCall writes down how a call went. What to try again follows the documentation of Update Order Status: a
// conflict while the order is still being handed to us, a limit, a failure on their side or no answer at all, every
// ten seconds or so while the order can still be answered.
func (s *Service) settleCall(ctx context.Context, id tenancy.Identity, c fpCall, callErr error) error {
	var e *foodpanda.Error
	retry := callErr != nil
	done := callErr == nil
	if errors.As(callErr, &e) {
		switch {
		case e.Status == http.StatusConflict && c.kind == "accept":
			switch e.CurrentState {
			case "", "RECEIVED", "ASSIGNED_TO_TRANSPORT", "WAITING_FOR_ACKNOWLEDGEMENT":
			case "CANCELLED":
				retry = false
			default: // further on already: an earlier try got through
				done = true
			}
		case e.Status == http.StatusConflict:
			retry = e.CurrentState == "ASSIGNED_TO_TRANSPORT" || e.CurrentState == "WAITING_FOR_ACKNOWLEDGEMENT"
		case e.Status == http.StatusUnauthorized, e.Status == http.StatusTooManyRequests, e.Status >= 500:
		default:
			retry = false
		}
	}
	wait := 10 * time.Second
	if c.kind == "availability" {
		wait = min(time.Minute<<min(c.attempts, 5), 30*time.Minute)
	}
	if retry && time.Now().Add(wait).After(c.giveUp) {
		retry = false
	}
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		switch {
		case done:
			_, err := tx.Exec(ctx, `UPDATE pos.foodpanda_calls SET status = 'sent', sent_at = now(), lease_until = NULL, last_error = NULL WHERE id = $1`, c.id)
			return err
		case retry:
			_, err := tx.Exec(ctx, `UPDATE pos.foodpanda_calls SET next_attempt_at = now() + make_interval(secs => $2), lease_until = NULL, last_error = $3 WHERE id = $1 AND status = 'pending'`,
				c.id, wait.Seconds(), callErr.Error())
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE pos.foodpanda_calls SET status = 'failed', lease_until = NULL, last_error = $2 WHERE id = $1`, c.id, callErr.Error()); err != nil {
			return err
		}
		if c.kind == "accept" && e != nil && e.CurrentState == "CANCELLED" {
			r, err := lockFoodpandaOrder(ctx, tx, id.CompanyID, *c.orderID)
			if err != nil {
				return err
			}
			return s.cancelFoodpanda(ctx, tx, id, r, "before the answer arrived")
		}
		return nil
	})
}
