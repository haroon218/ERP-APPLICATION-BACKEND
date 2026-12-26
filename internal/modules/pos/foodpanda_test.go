package pos_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/modules/pos/foodpanda"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/shared/ids"
)

// fakePanda stands in for the middleware: it signs in, records what it is told, and answers as set.
type fakePanda struct {
	*httptest.Server
	mu     sync.Mutex
	logins int
	calls  []pandaCall
	answer func(path string) (int, string)
}

type pandaCall struct {
	method, path string
	body         map[string]any
}

func newFakePanda(t *testing.T) *fakePanda {
	f := &fakePanda{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.URL.Path == "/v2/login" {
			_ = r.ParseForm()
			if r.Form.Get("username") != "bs-pk" || r.Form.Get("password") != "pw" || r.Form.Get("grant_type") != "client_credentials" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			f.logins++
			_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":1800,"token_type":"bearer"}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		c := pandaCall{method: r.Method, path: r.URL.Path}
		_ = json.NewDecoder(r.Body).Decode(&c.body)
		f.calls = append(f.calls, c)
		if f.answer != nil {
			code, body := f.answer(r.URL.Path)
			w.WriteHeader(code)
			_, _ = io.WriteString(w, body)
			return
		}
		_, _ = io.WriteString(w, `{"message":"Order status successfully changed."}`)
	}))
	was := foodpanda.AllowLocal
	foodpanda.AllowLocal = func() bool { return true }
	t.Cleanup(func() { f.Close(); foodpanda.AllowLocal = was })
	return f
}

func (f *fakePanda) take() []pandaCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.calls
	f.calls = nil
	return out
}

func (f *fakePanda) set(fn func(path string) (int, string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answer = fn
}

type pandaShop struct {
	*shop
	panda  *fakePanda
	api    http.Handler
	outlet pos.FoodpandaOutlet
	shift  pos.Shift
	burger inventory.Item
	cheese inventory.Item
	cust   uuid.UUID
}

func newPandaShop(t *testing.T) *pandaShop {
	t.Helper()
	ps := &pandaShop{shop: newShop(t), panda: newFakePanda(t)}
	f, s := ps.f, ps.s
	ps.burger = f.Item(inventory.ItemInput{Code: "BURGER", Name: "Zinger Burger", SalePrice: d("600")})
	ps.cheese = f.Item(inventory.ItemInput{Code: "CHEESE", Name: "Cheese slice", SalePrice: d("60")})
	f.Stock(ps.burger.ID, uuid.Nil, d("50"), d("0"), d("10000"))
	f.Stock(ps.cheese.ID, uuid.Nil, d("50"), d("0"), d("500"))
	must(s.SaveStation(f.Ctx, uuid.Nil, pos.StationInput{Name: "Kitchen"}))
	ps.shift = ps.open(t, "0")
	user, pass, secret := "bs-pk", "pw", "shh"
	set := must(s.SaveFoodpanda(f.Ctx, pos.FoodpandaSettingsInput{IsActive: true, APIURL: ps.panda.URL, Username: user, Password: &pass, Secret: &secret}))
	set = must(s.SaveFoodpandaOutlet(f.Ctx, uuid.Nil, pos.FoodpandaOutletInput{Name: "Clifton", ChainCode: "yummy-pk", VendorCode: "vndr", TerminalID: ps.term.ID}))
	ps.outlet, ps.cust = set.Outlets[0], *set.CustomerID
	r := chi.NewRouter()
	pos.MountPublic(r, httpx.Deps{Pool: f.Pool})
	ps.api = r
	return ps
}

func pandaToken(t *testing.T, secret, service string, m jwt.SigningMethod) string {
	t.Helper()
	return "Bearer " + must(jwt.NewWithClaims(m, jwt.MapClaims{"service": service}).SignedString([]byte(secret)))
}

func (ps *pandaShop) call(t *testing.T, method, path, token string, body any) (int, map[string]any) {
	t.Helper()
	b := must(json.Marshal(body))
	req := httptest.NewRequest(method, "/foodpanda"+path, bytes.NewReader(b))
	req.Header.Set("Authorization", token)
	w := httptest.NewRecorder()
	ps.api.ServeHTTP(w, req)
	out := map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

type m = map[string]any

// order is one burger ×2 with a slice of cheese each, for 1,200 + 120 = 1,320, as the documentation lays it out.
func (ps *pandaShop) order(token string, change func(o m)) m {
	in := func(min int) string {
		return time.Now().Add(time.Duration(min) * time.Minute).UTC().Format("2006-01-02T15:04:05.000Z")
	}
	cb := ps.panda.URL + "/v2/order/status/" + token
	o := m{
		"token": token, "code": "n0s1-" + token, "shortCode": "42", "createdAt": in(0), "expiryDate": in(15), "test": false, "preOrder": false,
		"comments":       m{"customerComment": "Please hurry"},
		"customer":       m{"firstName": "Sara", "lastName": "Khan", "mobilePhone": "+92 300 1234567", "email": "x"},
		"expeditionType": "delivery",
		"delivery":       m{"address": nil, "expectedDeliveryTime": nil, "riderPickupTime": in(25), "expressDelivery": false},
		"payment":        m{"status": "paid", "type": "paid"},
		"discounts":      []m{},
		"price": m{"grandTotal": "1470.00", "deliveryFees": []m{{"name": "delivery", "value": 150}}, "payRestaurant": "1320.00", "collectFromCustomer": "",
			"totalNet": "1320", "vatTotal": "0"},
		"products": []m{{"id": "P1", "name": "Zinger Burger", "remoteCode": "BURGER", "quantity": "2", "unitPrice": "600.00", "paidPrice": "1320.00", "comment": "No mayo",
			"selectedToppings": []m{{"id": "T1", "name": "Extra cheese", "remoteCode": "CHEESE", "price": "60.00", "quantity": 1, "type": "PRODUCT", "children": []m{}}}}},
		"callbackUrls":        m{"orderAcceptedUrl": cb, "orderRejectedUrl": cb, "orderPreparedUrl": ps.panda.URL + "/v2/orders/" + token + "/preparation-completed", "orderPickedUpUrl": cb},
		"newFieldNobodyKnows": m{"a": 1},
	}
	if change != nil {
		change(o)
	}
	return o
}

func (ps *pandaShop) dispatch(t *testing.T, o m) uuid.UUID {
	t.Helper()
	code, out := ps.call(t, "POST", "/order/"+ps.outlet.RemoteID, pandaToken(t, "shh", "middleware", jwt.SigningMethodHS512), o)
	if code != 200 {
		t.Fatalf("dispatch = %d %v", code, out)
	}
	return uuid.MustParse(out["remoteResponse"].(m)["remoteOrderId"].(string))
}

func (ps *pandaShop) status(t *testing.T, id uuid.UUID, status, message string) int {
	t.Helper()
	code, _ := ps.call(t, "PUT", "/remoteId/"+ps.outlet.RemoteID+"/remoteOrder/"+id.String()+"/posOrderStatus",
		pandaToken(t, "shh", "middleware", jwt.SigningMethodHS512), m{"status": status, "message": message})
	return code
}

func (ps *pandaShop) get(t *testing.T, id uuid.UUID) pos.FoodpandaOrder {
	t.Helper()
	for _, o := range must(ps.s.ListFoodpandaOrders(ps.f.Ctx, "", 50)) {
		if o.ID == id {
			return o
		}
	}
	t.Fatalf("order %s is not listed", id)
	return pos.FoodpandaOrder{}
}

func (ps *pandaShop) decide(t *testing.T, id uuid.UUID, in pos.FoodpandaDecideInput) pos.FoodpandaOrder {
	t.Helper()
	o, err := ps.s.DecideFoodpanda(ps.f.Ctx, id, in)
	if err != nil {
		t.Fatalf("%s: %v", in.Action, err)
	}
	return o
}

func (ps *pandaShop) exec(q string, args ...any) {
	ps.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, q, args...)
		return err
	})
}

// send makes everything queued due and sends it.
func (ps *pandaShop) send(t *testing.T) []pandaCall {
	t.Helper()
	for range 4 { // an order's calls go one after the other
		ps.exec(`UPDATE pos.foodpanda_calls SET next_attempt_at = now() - interval '1 second' WHERE status = 'pending'`)
		if _, err := ps.s.SendFoodpandaDue(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	return ps.panda.take()
}

func (ps *pandaShop) owes(t *testing.T, want string) {
	t.Helper()
	eq(t, "Foodpanda owes", must(ps.s.GetFoodpanda(ps.f.Ctx)).Owes, want)
	ps.f.AssertInvariants()
}

// Only Foodpanda gets in: the right secret, the algorithm it uses, and its claim.
func TestFoodpandaToken(t *testing.T) {
	ps := newPandaShop(t)
	path := "/order/" + ps.outlet.RemoteID
	for name, tok := range map[string]string{
		"none": "", "wrong secret": pandaToken(t, "other", "middleware", jwt.SigningMethodHS512),
		"wrong service": pandaToken(t, "shh", "someone", jwt.SigningMethodHS512), "wrong algorithm": pandaToken(t, "shh", "middleware", jwt.SigningMethodHS256),
	} {
		if code, _ := ps.call(t, "POST", path, tok, ps.order("a", nil)); code != 401 {
			t.Errorf("%s: %d, want 401", name, code)
		}
	}
	good := pandaToken(t, "shh", "middleware", jwt.SigningMethodHS512)
	// The example of the documentation, signed with "123".
	if !foodpanda.VerifyToken("Bearer eyJ0eXAiOiJKV1QiLCJhbGciOiJIUzUxMiJ9.eyJzZXJ2aWNlIjoibWlkZGxld2FyZSJ9.VKb-yT2Zz2e4j7R5ssXzU0Mj5MrQ7yxP1H1YRPFmlVANhOYwadSk-5GepYUBz19KASD0QjwLTWtOKLR63Y_R9g", "123") {
		t.Error("the documentation's own token is refused")
	}
	if code, _ := ps.call(t, "POST", "/order/BS-NOPE", good, ps.order("a", nil)); code != 401 {
		t.Errorf("unknown outlet: %d", code)
	}
	code, out := ps.call(t, "POST", path, good, ps.order("a", func(o m) { o["products"] = []m{} }))
	if code != 400 || out["message"] != "products are missing" {
		t.Errorf("empty order: %d %v", code, out)
	}
	if n := len(must(ps.s.ListFoodpandaOrders(ps.f.Ctx, "", 50))); n != 0 {
		t.Errorf("%d orders stored", n)
	}
	set := must(ps.s.GetFoodpanda(ps.f.Ctx))
	must(ps.s.SaveFoodpanda(ps.f.Ctx, pos.FoodpandaSettingsInput{APIURL: ps.panda.URL, Username: "bs-pk", Version: set.Version}))
	if code, _ := ps.call(t, "POST", path, good, ps.order("a", nil)); code != 401 {
		t.Errorf("switched off: %d", code)
	}
}

// An order from its arrival to the payout: accepted by a person, cooked, collected by Foodpanda's rider, paid.
func TestFoodpandaOrder(t *testing.T) {
	ps := newPandaShop(t)
	f, s := ps.f, ps.s
	id := ps.dispatch(t, ps.order("t1", nil))
	if again := ps.dispatch(t, ps.order("t1", nil)); again != id {
		t.Fatalf("sent twice: %s and %s", id, again)
	}
	o := ps.get(t, id)
	if o.Status != "waiting" || o.Kind != "own_delivery" || !o.CanAccept || !o.CanReject || !o.Paid || o.Customer != "Sara Khan" || len(o.Lines) != 1 ||
		*o.Lines[0].ItemID != ps.burger.ID || o.Lines[0].Detail != "Extra cheese, No mayo" || len(o.Lines[0].Extras) != 0 {
		t.Fatalf("order = %+v", o)
	}
	eq(t, "total", o.Total, "1320") // the delivery fee is Foodpanda's
	eq(t, "collect", o.Collect, "0")
	if b := must(s.OrderBoard(f.Ctx)); len(b.Foodpanda) != 1 || len(b.Tickets) != 0 {
		t.Fatalf("board = %+v", b)
	}
	if len(ps.send(t)) != 0 {
		t.Error("something was sent before anyone decided")
	}

	o = ps.decide(t, id, pos.FoodpandaDecideInput{Action: "accept"})
	if o.Status != "accepted" || o.TicketNo == nil || o.DocNo == "" || o.Told != "pending" || o.CanReject {
		t.Fatalf("accepted = %+v", o)
	}
	ps.owes(t, "1320")
	k := must(s.GetTicket(f.Ctx, *o.TicketID))
	if k.OrderType != "foodpanda" || k.State != "accepted" || k.Label != "Foodpanda #42" || k.DueAt == nil || k.Lines[0].Detail != "Extra cheese\nNo mayo\nWhole order: Please hurry" {
		t.Fatalf("ticket = %+v", k)
	}
	if n := count(t, f, `SELECT count(*) FROM sales.invoice_lines l JOIN sales.invoices i ON i.id = l.invoice_id AND i.doc_date = l.doc_date
		WHERE i.id = $1 AND ((l.item_id = $2 AND l.qty = 2 AND l.line_total = 1200) OR (l.item_id = $3 AND l.qty = 2 AND l.line_total = 120))`, *o.InvoiceID, ps.burger.ID, ps.cheese.ID); n != 2 {
		t.Errorf("%d of the 2 sold lines are right", n)
	}
	calls := ps.send(t)
	if len(calls) != 1 || calls[0].path != "/v2/order/status/t1" || calls[0].body["status"] != "order_accepted" || calls[0].body["remoteOrderId"] != id.String() {
		t.Fatalf("calls = %+v", calls)
	}
	if at := must(time.Parse(time.RFC3339, calls[0].body["acceptanceTime"].(string))); time.Until(at) < 24*time.Minute || time.Until(at) > 26*time.Minute {
		t.Errorf("acceptance time %s is not the rider's", at)
	}
	if o = ps.get(t, id); o.Told != "sent" {
		t.Errorf("told = %s %s", o.Told, o.ToldError)
	}

	// Accepted is a promise: neither the kitchen nor the till can take a dish out.
	_, err := s.DecideFoodpanda(f.Ctx, id, pos.FoodpandaDecideInput{Action: "reject", Reason: "TOO_BUSY"})
	wantCode(t, err, "not_waiting")
	_, err = s.DecideTicket(f.Ctx, k.ID, pos.DecideInput{Action: "reject", Reason: "x"})
	wantCode(t, err, "foodpanda_accepted")
	_, err = s.VoidKitchenLine(f.Ctx, k.Lines[0].ID, pos.KitchenVoidInput{Reason: "x"})
	wantCode(t, err, "foodpanda_accepted")
	_, err = s.SendTicket(f.Ctx, pos.TicketInput{ShiftID: ps.shift.ID, OrderType: "foodpanda", Lines: []pos.KitchenLineInput{{Name: "x", Qty: d("1")}}})
	wantCode(t, err, "bad_order_type")

	must(s.MoveLines(f.Ctx, pos.LineStatusInput{LineIDs: []uuid.UUID{k.Lines[0].ID}, Status: "ready"}))
	calls = ps.send(t)
	if len(calls) != 1 || calls[0].path != "/v2/orders/t1/preparation-completed" || ps.get(t, id).ReadyAt == nil {
		t.Fatalf("ready calls = %+v", calls)
	}
	if ps.status(t, id, "COURIER_ARRIVED_AT_VENDOR", "") != 200 || ps.get(t, id).CourierAt == nil || ps.status(t, id, "SOMETHING_NEW", "") != 200 {
		t.Error("updates are not taken")
	}
	if ps.status(t, id, "ORDER_PICKED_UP", "") != 200 || ps.get(t, id).Status != "picked_up" || must(s.GetTicket(f.Ctx, k.ID)).Lines[0].Status != "served" {
		t.Error("not picked up")
	}
	if ps.status(t, uuid.New(), "ORDER_PICKED_UP", "") != 404 {
		t.Error("an unknown order was updated")
	}
	if len(ps.send(t)) != 0 || ps.panda.logins != 1 {
		t.Errorf("Foodpanda was told what it told us, or %d sign-ins", ps.panda.logins)
	}
	ps.status(t, id, "ORDER_CANCELLED", "customer changed")
	if o = ps.get(t, id); o.Status != "picked_up" || !strings.Contains(o.Note, "after it was handed over") {
		t.Errorf("cancelled after hand-over = %+v", o)
	}
	ps.owes(t, "1320")

	// The payout: 1,000 in the bank, 320 kept.
	_, err = s.FoodpandaPayout(f.Ctx, pos.FoodpandaPayoutInput{Received: d("1000"), Commission: d("321"), Date: "2026-01-20"})
	wantCode(t, err, "more_than_owed")
	must(s.FoodpandaPayout(f.Ctx, pos.FoodpandaPayoutInput{Received: d("1000"), Commission: d("320"), Reference: "W1"}))
	ps.owes(t, "0")
	if n := count(t, f, `SELECT count(*) FROM acct.journal_lines l JOIN acct.accounts a ON a.id = l.account_id WHERE a.code = '6120' AND l.debit = 320`); n != 1 {
		t.Error("the commission is not an expense")
	}
}

// Refusing needs one of Foodpanda's reasons for that kind of order, and can mark the dish sold out on both sides.
func TestFoodpandaReject(t *testing.T) {
	ps := newPandaShop(t)
	f, s := ps.f, ps.s
	id := ps.dispatch(t, ps.order("r1", nil))
	o := ps.get(t, id)
	if slices.Contains(o.RejectReasons, "BAD_WEATHER") || slices.Contains(o.RejectReasons, "FRAUD_PRANK") || slices.Contains(o.RejectReasons, "TEST_ORDER") || !slices.Contains(o.RejectReasons, "TOO_BUSY") {
		t.Errorf("reasons = %v", o.RejectReasons)
	}
	_, err := s.DecideFoodpanda(f.Ctx, id, pos.FoodpandaDecideInput{Action: "reject", Reason: "BAD_WEATHER"})
	wantCode(t, err, "reason_required")
	o = ps.decide(t, id, pos.FoodpandaDecideInput{Action: "reject", Reason: "ITEM_UNAVAILABLE", Message: "No burgers left", Lines: []int{0}, SoldOut: true})
	if o.Status != "rejected" || o.InvoiceID != nil || o.TicketID != nil {
		t.Fatalf("refused = %+v", o)
	}
	calls := ps.send(t)
	slices.SortFunc(calls, func(a, b pandaCall) int { return strings.Compare(a.path, b.path) })
	if len(calls) != 2 {
		t.Fatalf("calls = %+v", calls)
	}
	if a := calls[0]; a.method != "PUT" || a.path != "/v2/chains/yummy-pk/vendors/"+ps.outlet.RemoteID+"/catalog/items/availability" ||
		a.body["isAvailable"] != false || a.body["willBeAvailable"] != "AT_TIMESTAMP" || a.body["globalEntityId"] != "FP_PK" || a.body["type"] != "ITEM" || a.body["items"].([]any)[0] != "BURGER" {
		t.Errorf("availability = %+v", a)
	}
	if r := calls[1].body; r["status"] != "order_rejected" || r["reason"] != "ITEM_UNAVAILABLE" || r["message"] != "No burgers left" || r["unavailableItems"].([]any)[0].(m)["id"] != "P1" {
		t.Errorf("refusal = %+v", r)
	}
	ps.owes(t, "0")

	// Sold out stops the next one until the dish is back; Foodpanda hears that once.
	id = ps.dispatch(t, ps.order("r2", nil))
	if o = ps.get(t, id); !o.Lines[0].SoldOut {
		t.Error("the sold-out dish is not marked")
	}
	_, err = s.DecideFoodpanda(f.Ctx, id, pos.FoodpandaDecideInput{Action: "accept"})
	wantCode(t, err, "sold_out")
	must(s.SetSoldOut(f.Ctx, pos.SoldOutInput{ItemID: ps.burger.ID}))
	must(s.SetSoldOut(f.Ctx, pos.SoldOutInput{ItemID: ps.burger.ID}))
	if calls = ps.send(t); len(calls) != 1 || calls[0].body["isAvailable"] != true {
		t.Errorf("back on sale = %+v", calls)
	}
	ps.decide(t, id, pos.FoodpandaDecideInput{Action: "accept"})

	// Too late: Foodpanda has given up on it.
	id = ps.dispatch(t, ps.order("r3", func(o m) { o["expiryDate"] = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339) }))
	_, err = s.DecideFoodpanda(f.Ctx, id, pos.FoodpandaDecideInput{Action: "accept"})
	wantCode(t, err, "order_expired")
}

// A cancelled order leaves the kitchen and the books.
func TestFoodpandaCancelled(t *testing.T) {
	ps := newPandaShop(t)
	f, s := ps.f, ps.s
	id := ps.dispatch(t, ps.order("c1", nil))
	o := ps.decide(t, id, pos.FoodpandaDecideInput{Action: "accept"})
	ps.owes(t, "1320")
	if ps.status(t, id, "ORDER_CANCELLED", "CUSTOMER_CHANGED_MIND") != 200 {
		t.Fatal("not taken")
	}
	ps.status(t, id, "ORDER_CANCELLED", "again")
	x := ps.get(t, id)
	if x.Status != "cancelled" || !x.Unseen || !strings.Contains(x.Note, "CUSTOMER_CHANGED_MIND") || must(s.GetTicket(f.Ctx, *o.TicketID)).Lines[0].Status != "voided" {
		t.Fatalf("cancelled = %+v", x)
	}
	ps.owes(t, "0")
	if len(ps.send(t)) != 0 {
		t.Error("an answer went out for a cancelled order")
	}
	if n := len(must(s.OrderBoard(f.Ctx)).Foodpanda); n != 1 {
		t.Errorf("%d on the board", n)
	}
	must(s.SeenFoodpanda(f.Ctx, id))
	if n := len(must(s.OrderBoard(f.Ctx)).Foodpanda); n != 0 {
		t.Errorf("%d on the board after it was read", n)
	}

	// Foodpanda says at the acceptance that it is cancelled.
	id = ps.dispatch(t, ps.order("c2", nil))
	ps.decide(t, id, pos.FoodpandaDecideInput{Action: "accept"})
	ps.panda.set(func(string) (int, string) {
		return 409, `{"code":"INVALID_REQUEST","message":"cancelled","currentState":"CANCELLED"}`
	})
	ps.send(t)
	if x = ps.get(t, id); x.Status != "cancelled" {
		t.Errorf("status = %s %s", x.Status, x.ToldError)
	}
	ps.owes(t, "0")
}

// What to send again, and what not.
func TestFoodpandaSending(t *testing.T) {
	ps := newPandaShop(t)
	id := ps.dispatch(t, ps.order("s1", nil))
	ps.decide(t, id, pos.FoodpandaDecideInput{Action: "accept"})
	for name, a := range map[string]struct {
		code int
		body string
	}{
		"server error": {502, ``}, "not acknowledged yet": {409, `{"code":"INVALID_REQUEST","currentState":"WAITING_FOR_ACKNOWLEDGEMENT"}`}, "limit": {429, ``},
	} {
		ps.panda.set(func(string) (int, string) { return a.code, a.body })
		if n := len(ps.send(t)); n != 4 {
			t.Errorf("%s: sent %d times, want 4", name, n)
		}
		if o := ps.get(t, id); o.Told != "pending" || o.ToldError == "" {
			t.Errorf("%s: %s %q", name, o.Told, o.ToldError)
		}
	}
	ps.panda.set(func(string) (int, string) { return 400, `{"code":"INVALID_ORDER_STATUS","message":"no"}` })
	if n := len(ps.send(t)); n != 1 {
		t.Errorf("a refused call was sent %d times", n)
	}
	if o := ps.get(t, id); o.Told != "failed" || !strings.Contains(o.ToldError, "INVALID_ORDER_STATUS") {
		t.Errorf("told = %s %q", o.Told, o.ToldError)
	}
	must(ps.s.RetellFoodpanda(ps.f.Ctx, id))
	// Further on already: an earlier try got through although its answer was lost.
	ps.panda.set(func(string) (int, string) {
		return 409, `{"code":"INVALID_REQUEST","currentState":"WAITING_FOR_TRANSPORT"}`
	})
	ps.send(t)
	if o := ps.get(t, id); o.Told != "sent" {
		t.Errorf("told = %s %q", o.Told, o.ToldError)
	}
	// The access token goes nowhere but to Foodpanda.
	foodpanda.AllowLocal = func() bool { return false }
	for _, u := range []string{"https://evil.example/v2", "http://x.restaurant-partners.com/", "https://restaurant-partners.com.evil.example/", "https://a@x.restaurant-partners.com/", "http://localhost/"} {
		if foodpanda.ValidURL(u) {
			t.Errorf("%s is allowed", u)
		}
	}
	if !foodpanda.ValidURL("https://integration-middleware.eu.restaurant-partners.com/v2/order/status/x") {
		t.Error("Foodpanda's own address is refused")
	}
}

// The rule accepts by itself when it can, and leaves the rest to a person; roles narrow who decides.
func TestFoodpandaRules(t *testing.T) {
	ps := newPandaShop(t)
	f, s := ps.f, ps.s
	set := must(s.GetOrderSettings(f.Ctx))
	ruleFor(&set, "foodpanda").Accept = pos.AcceptAuto
	must(s.SaveOrderSettings(f.Ctx, pos.OrderSettingsInput{Rules: set.Rules, RejectReasons: set.RejectReasons, VoidReasons: set.VoidReasons}))
	if o := ps.get(t, ps.dispatch(t, ps.order("a1", nil))); o.Status != "accepted" {
		t.Fatalf("not accepted by itself: %+v", o)
	}
	// A dish Foodpanda has no code for.
	unknown := func(o m) {
		p := o["products"].([]m)[0]
		p["remoteCode"], p["name"] = nil, "Mighty Zinger"
		p["selectedToppings"].([]m)[0]["remoteCode"] = ""
	}
	id := ps.dispatch(t, ps.order("a2", unknown))
	o := ps.get(t, id)
	if o.Status != "waiting" || !strings.Contains(o.Note, "Mighty Zinger") || o.Lines[0].ItemID != nil || o.Lines[0].RemoteKey != "name:mighty zinger" || o.Lines[0].Extras[0].Name != "Extra cheese" {
		t.Fatalf("unknown dish = %+v", o)
	}
	must(s.MatchFoodpanda(f.Ctx, pos.FoodpandaMatchInput{RemoteKey: o.Lines[0].RemoteKey, ItemID: ps.burger.ID}))
	if o = ps.decide(t, id, pos.FoodpandaDecideInput{Action: "accept", PrepMinutes: 40}); o.Note != "" {
		t.Errorf("note = %q", o.Note)
	}
	ps.owes(t, "2640")
	if o = ps.get(t, ps.dispatch(t, ps.order("a3", unknown))); o.Status != "accepted" {
		t.Error("the match is not remembered")
	}

	// Accepted on Foodpanda's device before it came: taken whatever the rule says, and nobody is told.
	ruleFor(&set, "foodpanda").Accept = pos.AcceptManual
	role, chef := ps.cashier(t, pos.PermKitchenAccept, pos.PermKitchenReject)
	_ = role
	must(s.SaveOrderSettings(f.Ctx, pos.OrderSettingsInput{Rules: set.Rules, RejectReasons: set.RejectReasons, VoidReasons: set.VoidReasons}))
	ps.send(t)
	o = ps.get(t, ps.dispatch(t, ps.order("a4", func(o m) { delete(o, "callbackUrls") })))
	if o.Status != "accepted" || o.Told != "" || len(ps.send(t)) != 0 {
		t.Errorf("indirect = %+v", o)
	}
	// Someone who may accept but not sell can accept: the sale is Foodpanda's.
	id = ps.dispatch(t, ps.order("a5", nil))
	if _, err := s.DecideFoodpanda(chef, id, pos.FoodpandaDecideInput{Action: "accept"}); err != nil {
		t.Fatalf("the kitchen cannot accept: %v", err)
	}
	_, waiter := ps.cashier(t, pos.PermKitchenSend)
	id = ps.dispatch(t, ps.order("a6", nil))
	_, err := s.DecideFoodpanda(waiter, id, pos.FoodpandaDecideInput{Action: "accept"})
	wantCode(t, err, "accept_not_allowed")
	other := ids.New()
	ps.exec(`INSERT INTO core.roles (id, tenant_id, code, name) VALUES ($1, $2, 'boss', 'Boss')`, other, f.TenantID)
	ruleFor(&set, "foodpanda").AcceptRoles = []uuid.UUID{other}
	must(s.SaveOrderSettings(f.Ctx, pos.OrderSettingsInput{Rules: set.Rules, RejectReasons: set.RejectReasons, VoidReasons: set.VoidReasons}))
	_, err = s.DecideFoodpanda(chef, id, pos.FoodpandaDecideInput{Action: "accept"})
	wantCode(t, err, "accept_not_allowed")

	// No open shift: nothing to sell in.
	must(s.CloseShift(f.Ctx, pos.CloseShiftInput{ShiftID: ps.shift.ID, Denominations: []pos.Denomination{{Value: d("1"), Count: 0}}}))
	_, err = s.DecideFoodpanda(f.Ctx, id, pos.FoodpandaDecideInput{Action: "accept"})
	wantCode(t, err, "till_closed")
}

// The three kinds of order, who pays whom, discounts, and a test order.
func TestFoodpandaMoney(t *testing.T) {
	ps := newPandaShop(t)
	f, s := ps.f, ps.s
	accept := func(token string, change func(o m)) pos.FoodpandaOrder {
		t.Helper()
		return ps.decide(t, ps.dispatch(t, ps.order(token, change)), pos.FoodpandaDecideInput{Action: "accept"})
	}
	drawer := func(want string) {
		t.Helper()
		eq(t, "cash sales", tenderOf(must(s.XReport(f.Ctx, ps.shift.ID)), "cash").Amount, want)
		f.AssertInvariants()
	}

	// The restaurant delivers and collects cash: its fee is its own, half of the discount is Foodpanda's.
	o := accept("v1", func(o m) {
		o["delivery"] = m{"riderPickupTime": nil, "expectedDeliveryTime": time.Now().Add(50 * time.Minute).UTC().Format(time.RFC3339),
			"address": m{"street": "Zamzama", "number": "12", "city": "Karachi", "flatNumber": "4", "deliveryInstructions": nil}}
		o["payment"] = m{"status": "pending", "type": "cash"}
		o["discounts"] = []m{{"name": "Deal", "amount": "200.00", "sponsorships": []m{{"sponsor": "PLATFORM", "amount": "100"}, {"sponsor": "VENDOR", "amount": "100"}}}}
		o["price"] = m{"grandTotal": "1270.00", "deliveryFees": []m{{"name": "delivery", "value": 150}}, "payRestaurant": "0", "collectFromCustomer": "1270.00"}
	})
	eq(t, "total", o.Total, "1370") // 1,320 − 100 + 150
	eq(t, "own discount", o.OwnDiscount, "100")
	eq(t, "collect", o.Collect, "1270")
	ps.owes(t, "100")
	ds := must(s.ListDeliveries(f.Ctx, ""))
	if len(ds) != 1 || ds[0].Address != "Flat 4, 12 Zamzama, Karachi" {
		t.Fatalf("delivery = %+v", ds)
	}
	eq(t, "cash on delivery", ds[0].CODAmount, "1270")
	rider := must(s.SaveRider(f.Ctx, uuid.Nil, pos.RiderInput{Name: "Ali", Phone: "0300"}))
	ps.send(t)
	must(s.MoveDelivery(f.Ctx, ds[0].ID, pos.DeliveryAction{Action: "dispatch", RiderID: rider.ID}))
	if c := ps.send(t); len(c) != 1 || c[0].body["status"] != "order_picked_up" || ps.get(t, o.ID).Status != "picked_up" {
		t.Errorf("sent out = %+v", c)
	}

	// The customer collects and pays at the counter; prices came without their toppings.
	o = accept("p1", func(o m) {
		o["expeditionType"], o["delivery"] = "pickup", nil
		o["pickup"] = m{"pickupTime": time.Now().Add(20 * time.Minute).UTC().Format(time.RFC3339)}
		o["payment"] = m{"status": "pending", "type": "cash"}
		o["price"] = m{"grandTotal": "1320.00", "deliveryFees": []m{}}
		o["products"].([]m)[0]["paidPrice"] = "1200.00"
	})
	eq(t, "pickup total", o.Total, "1320")
	drawer("1320")
	ps.owes(t, "100")
	ps.send(t)
	must(s.HandOverFoodpanda(f.Ctx, o.ID))
	if c := ps.send(t); len(c) != 1 || c[0].body["status"] != "order_picked_up" {
		t.Errorf("handed over = %+v", c)
	}

	// Foodpanda's rider pays when the company says so.
	set := must(s.GetFoodpanda(f.Ctx))
	must(s.SaveFoodpanda(f.Ctx, pos.FoodpandaSettingsInput{IsActive: true, APIURL: ps.panda.URL, Username: "bs-pk", CourierPays: true, Version: set.Version}))
	o = accept("o1", nil)
	eq(t, "rider pays", o.Collect, "1320")
	drawer("2640")
	ps.owes(t, "100")

	// Cancelled before it was collected: the cash that was never taken leaves the drawer's count by itself.
	ps.status(t, o.ID, "ORDER_CANCELLED", "gone")
	if x := ps.get(t, o.ID); x.Status != "cancelled" || strings.Contains(x.Note, "could not") {
		t.Errorf("cancelled cash order = %+v", x)
	}
	if cash := must(s.XReport(f.Ctx, ps.shift.ID)).ExpectedCash; !cash.Equal(d("1320")) {
		t.Errorf("expected cash = %s, want 1320", cash)
	}
	ps.owes(t, "100")
	// The same with cash on delivery and a discount Foodpanda pays part of.
	o = accept("v2", func(o m) {
		o["delivery"] = m{"riderPickupTime": nil, "address": m{"street": "Zamzama"}}
		o["payment"] = m{"status": "pending", "type": "cash"}
		o["discounts"] = []m{{"name": "Deal", "amount": "200.00", "sponsorships": []m{{"sponsor": "PLATFORM", "amount": "200"}}}}
		o["price"] = m{"grandTotal": "1120.00", "deliveryFees": []m{}}
	})
	eq(t, "collect with their discount", o.Collect, "1120")
	ps.owes(t, "300")
	ps.status(t, o.ID, "ORDER_CANCELLED", "gone")
	if x := ps.get(t, o.ID); x.Status != "cancelled" || strings.Contains(x.Note, "could not") {
		t.Errorf("cancelled COD order = %+v", x)
	}
	ps.owes(t, "100")

	// A test order is cooked and sold by nobody.
	stock := func() int {
		return count(t, f, `SELECT count(*) FROM sales.invoices WHERE company_id = $1`, f.CompanyID)
	}
	n := stock()
	o = accept("x1", func(o m) { o["test"] = true })
	if o.InvoiceID != nil || stock() != n || must(s.GetTicket(f.Ctx, *o.TicketID)).Label != "TEST Foodpanda #42" {
		t.Errorf("test order = %+v", o)
	}
	drawer("2640")
}
