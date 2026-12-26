// Package foodpanda speaks Delivery Hero's POS "Integration Middleware" protocol, which carries Foodpanda orders to a
// point of sale (pos-plugin-api and pos-middleware-api, version 1.0.0): the order as it is sent, the token that proves
// a request came from Delivery Hero, the reasons an order can be refused with, and the client for the calls back.
package foodpanda

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/erp/erp/internal/shared/dec"
)

// Num is an amount or a quantity: the platform sends strings, numbers, "" and null for the same field.
type Num struct{ dec.Decimal }

// UnmarshalJSON reads any of those; empty is zero.
func (n *Num) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(strings.Trim(string(b), `"`))
	if s == "" || s == "null" {
		n.Decimal = dec.Zero
		return nil
	}
	return n.Decimal.UnmarshalJSON([]byte(s))
}

// Order is a dispatched order. Fields the platform adds later are ignored, as its rules ask.
type Order struct {
	Token     string    `json:"token"`
	Code      string    `json:"code"`
	ShortCode string    `json:"shortCode"`
	CreatedAt time.Time `json:"createdAt"`
	// ExpiryDate is until when the order can be accepted or refused.
	ExpiryDate *time.Time `json:"expiryDate"`
	Test       bool       `json:"test"`
	PreOrder   bool       `json:"preOrder"`
	Comments   struct {
		CustomerComment string `json:"customerComment"`
	} `json:"comments"`
	Customer struct {
		FirstName   string `json:"firstName"`
		LastName    string `json:"lastName"`
		MobilePhone string `json:"mobilePhone"`
	} `json:"customer"`
	ExpeditionType string `json:"expeditionType"` // pickup, delivery
	Delivery       *struct {
		Address              *Address   `json:"address"`
		ExpectedDeliveryTime *time.Time `json:"expectedDeliveryTime"`
		RiderPickupTime      *time.Time `json:"riderPickupTime"`
	} `json:"delivery"`
	Pickup *struct {
		PickupTime *time.Time `json:"pickupTime"`
		PickupCode string     `json:"pickupCode"`
	} `json:"pickup"`
	Payment struct {
		Status string `json:"status"` // pending, paid
		Type   string `json:"type"`
	} `json:"payment"`
	Price struct {
		GrandTotal   Num `json:"grandTotal"`
		VatTotal     Num `json:"vatTotal"`
		DeliveryFees []struct {
			Name  string `json:"name"`
			Value Num    `json:"value"`
		} `json:"deliveryFees"`
		// PayRestaurant is what the courier gives the restaurant when collecting (own delivery only).
		PayRestaurant       Num  `json:"payRestaurant"`
		CollectFromCustomer *Num `json:"collectFromCustomer"`
	} `json:"price"`
	Discounts    []Discount    `json:"discounts"` // includes the discounts of the products
	Products     []Product     `json:"products"`
	CallbackURLs *CallbackURLs `json:"callbackUrls"`
}

// CallbackURLs are where the order's answers go. One that is missing must not be called.
type CallbackURLs struct {
	Accepted string `json:"orderAcceptedUrl"`
	Rejected string `json:"orderRejectedUrl"`
	PickedUp string `json:"orderPickedUpUrl"`
	Prepared string `json:"orderPreparedUrl"`
}

// Address is where the restaurant itself delivers to.
type Address struct {
	Street       string `json:"street"`
	Number       string `json:"number"`
	Building     string `json:"building"`
	Entrance     string `json:"entrance"`
	Floor        string `json:"floor"`
	Flat         string `json:"flatNumber"`
	Company      string `json:"company"`
	Area         string `json:"deliveryArea"`
	MainArea     string `json:"deliveryMainArea"`
	City         string `json:"city"`
	Postcode     string `json:"postcode"`
	Instructions string `json:"deliveryInstructions"`
}

func (a Address) String() string {
	var parts []string
	add := func(prefix, v string) {
		if v = strings.TrimSpace(v); v != "" {
			parts = append(parts, prefix+v)
		}
	}
	add("", a.Company)
	add("Flat ", a.Flat)
	add("Floor ", a.Floor)
	add("Entrance ", a.Entrance)
	add("", a.Building)
	add("", strings.TrimSpace(a.Number+" "+a.Street))
	add("", a.Area)
	if a.MainArea != a.Area {
		add("", a.MainArea)
	}
	add("", strings.TrimSpace(a.City+" "+a.Postcode))
	add("", a.Instructions)
	return strings.Join(parts, ", ")
}

// Discount and who pays for it.
type Discount struct {
	Name         string `json:"name"`
	Amount       Num    `json:"amount"`
	Sponsorships []struct {
		Sponsor string `json:"sponsor"` // PLATFORM, VENDOR, THIRD_PARTY
		Amount  Num    `json:"amount"`
	} `json:"sponsorships"`
}

// Product is a dish. RemoteCode is the restaurant's own code, as set on the platform's menu.
type Product struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	RemoteCode string    `json:"remoteCode"`
	Quantity   Num       `json:"quantity"`
	UnitPrice  Num       `json:"unitPrice"`
	PaidPrice  Num       `json:"paidPrice"`
	Comment    string    `json:"comment"`
	Toppings   []Topping `json:"selectedToppings"`
}

// Topping is an extra or a chosen variant; they nest up to five deep.
type Topping struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	RemoteCode string    `json:"remoteCode"`
	Price      Num       `json:"price"`
	Quantity   Num       `json:"quantity"`
	Children   []Topping `json:"children"`
}

// Kinds of order.
const (
	OwnDelivery    = "own_delivery"    // a Foodpanda rider collects it
	VendorDelivery = "vendor_delivery" // the restaurant delivers it
	Pickup         = "pickup"          // the customer collects it
)

// Kind tells them apart the way the platform's documentation does.
func (o Order) Kind() string {
	switch {
	case o.ExpeditionType == "pickup":
		return Pickup
	case o.Delivery != nil && o.Delivery.RiderPickupTime != nil:
		return OwnDelivery
	default:
		return VendorDelivery
	}
}

// Check says what is wrong with an order, or "".
func (o Order) Check() string {
	switch {
	case o.Token == "":
		return "token is missing"
	case o.ExpeditionType != "pickup" && o.ExpeditionType != "delivery":
		return "expeditionType must be pickup or delivery"
	case len(o.Products) == 0:
		return "products are missing"
	}
	for i, p := range o.Products {
		if strings.TrimSpace(p.Name) == "" || !p.Quantity.IsPositive() {
			return fmt.Sprintf("product %d needs a name and a quantity above zero", i+1)
		}
		if p.PaidPrice.IsNegative() {
			return fmt.Sprintf("product %d has a negative price", i+1)
		}
	}
	return ""
}

// WantedAt is when the order should be ready (delivered, for vendor delivery); nil means as soon as possible.
func (o Order) WantedAt() *time.Time {
	switch o.Kind() {
	case Pickup:
		if o.Pickup != nil {
			return o.Pickup.PickupTime
		}
	case OwnDelivery:
		return o.Delivery.RiderPickupTime
	case VendorDelivery:
		if o.Delivery != nil {
			return o.Delivery.ExpectedDeliveryTime
		}
	}
	return nil
}

// reasons are those that may refuse an order before it is accepted, by kind of order (Update Order Status).
// MOV_NOT_REACHED is another platform's.
var reasons = []struct {
	code  string
	kinds string
}{
	{"ITEM_UNAVAILABLE", "all"}, {"TOO_BUSY", "all"}, {"CLOSED", "all"}, {"NO_PICKER", "all"},
	{"NO_COURIER", VendorDelivery}, {"BAD_WEATHER", VendorDelivery}, {"OUTSIDE_DELIVERY_AREA", VendorDelivery}, {"ADDRESS_INCOMPLETE_MISSTATED", VendorDelivery},
	{"CARD_READER_NOT_AVAILABLE", VendorDelivery + " " + Pickup},
	{"MENU_ACCOUNT_SETTINGS", "all"}, {"FRAUD_PRANK", "all"}, {"BLACKLISTED", "all"}, {"TECHNICAL_PROBLEM", "all"}, {"WILL_NOT_WORK_WITH_PLATFORM", "all"},
}

// RejectReasons are the reasons an order can be refused with before it is accepted.
func RejectReasons(kind string, paid, test bool) []string {
	var out []string
	if test {
		out = append(out, "TEST_ORDER")
	}
	for _, r := range reasons {
		if r.kinds != "all" && !strings.Contains(r.kinds, kind) {
			continue
		}
		if paid && (r.code == "CARD_READER_NOT_AVAILABLE" || r.code == "FRAUD_PRANK") {
			continue // not for orders paid online
		}
		out = append(out, r.code)
	}
	return out
}

// VerifyToken checks the bearer token of a request from the platform: a JWT signed HS512 with the secret that came
// with the credentials, carrying service = middleware.
func VerifyToken(header, secret string) bool {
	tok, ok := strings.CutPrefix(header, "Bearer ")
	if !ok || secret == "" {
		return false
	}
	claims := jwt.MapClaims{}
	t, err := jwt.ParseWithClaims(strings.TrimSpace(tok), claims, func(*jwt.Token) (any, error) { return []byte(secret), nil }, jwt.WithValidMethods([]string{"HS512"}))
	return err == nil && t.Valid && claims["service"] == "middleware"
}

// AllowLocal lets the API address be http on this machine, for a stand-in server outside production.
var AllowLocal = func() bool { return false }

// ValidURL reports whether u is an address of Delivery Hero's middleware: the access token goes nowhere else.
func ValidURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	if u.Scheme == "https" && (u.Port() == "" || u.Port() == "443") && strings.HasSuffix(h, ".restaurant-partners.com") {
		return true
	}
	return AllowLocal() && (h == "localhost" || h == "127.0.0.1")
}

// Client calls the middleware with one set of credentials.
type Client struct {
	BaseURL, Username, Password string
	HTTP                        *http.Client
}

var (
	tokensMu sync.Mutex
	tokens   = map[string]cachedToken{}
)

type cachedToken struct {
	value string
	until time.Time
}

// Error is an answer other than success.
type Error struct {
	Status       int
	Code         string
	Message      string
	CurrentState string // of an order, on 409
}

func (e *Error) Error() string {
	s := fmt.Sprintf("Foodpanda answered %d", e.Status)
	if e.Code != "" {
		s += " " + e.Code
	}
	if e.Message != "" {
		s += ": " + e.Message
	}
	return s
}

func (c *Client) key() string { return c.BaseURL + "\x00" + c.Username + "\x00" + c.Password }

// Login returns an access token, kept until shortly before it expires.
func (c *Client) Login(ctx context.Context) (string, error) {
	tokensMu.Lock()
	t := tokens[c.key()]
	tokensMu.Unlock()
	if t.value != "" && time.Now().Before(t.until) {
		return t.value, nil
	}
	form := url.Values{"username": {c.Username}, "password": {c.Password}, "grant_type": {"client_credentials"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.BaseURL, "/")+"/v2/login", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var out struct {
		AccessToken string  `json:"access_token"`
		ExpiresIn   float64 `json:"expires_in"`
	}
	if _, err := c.send(req, &out); err != nil {
		return "", err
	}
	if out.AccessToken == "" {
		return "", errors.New("the sign-in at Foodpanda gave no access token")
	}
	life := time.Duration(out.ExpiresIn)*time.Second - time.Minute
	tokensMu.Lock()
	tokens[c.key()] = cachedToken{value: strings.TrimSpace(out.AccessToken), until: time.Now().Add(life)}
	tokensMu.Unlock()
	return strings.TrimSpace(out.AccessToken), nil
}

// Do sends an authorised request. target is an address from an order, or a path under BaseURL. It returns the status.
func (c *Client) Do(ctx context.Context, method, target string, body []byte, out any) (int, error) {
	if strings.HasPrefix(target, "/") {
		target = strings.TrimRight(c.BaseURL, "/") + target
	}
	if !ValidURL(target) {
		return 0, &Error{Status: 400, Message: "not an address of Foodpanda's order service: " + target}
	}
	tok, err := c.Login(ctx)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	status, err := c.send(req, out)
	if status == http.StatusUnauthorized { // sign in again next time
		tokensMu.Lock()
		delete(tokens, c.key())
		tokensMu.Unlock()
	}
	return status, err
}

func (c *Client) send(req *http.Request, out any) (int, error) {
	res, err := c.HTTP.Do(req)
	if err != nil {
		return 0, fmt.Errorf("no answer from Foodpanda: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return res.StatusCode, err
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		e := &Error{Status: res.StatusCode}
		var p struct {
			Code         string `json:"code"`
			Message      string `json:"message"`
			CurrentState string `json:"currentState"`
		}
		if json.Unmarshal(b, &p) == nil {
			e.Code, e.Message, e.CurrentState = p.Code, p.Message, p.CurrentState
		}
		return res.StatusCode, e
	}
	if out != nil && len(b) > 0 {
		return res.StatusCode, json.Unmarshal(b, out)
	}
	return res.StatusCode, nil
}

// Direct reports whether the restaurant answers the order itself. Without an address to accept at, it was accepted on
// Delivery Hero's own device before it came (indirect integration).
func (o Order) Direct() bool { return o.CallbackURLs != nil && o.CallbackURLs.Accepted != "" }
