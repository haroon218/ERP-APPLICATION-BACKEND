package pos

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/parties"
	"github.com/erp/erp/internal/modules/pos/foodpanda"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Foodpanda: the connection, the outlets, matching dishes, opening and pausing, and what it owes.

const (
	// PermFoodpandaManage connects Foodpanda, matches dishes, pauses an outlet and records payouts.
	PermFoodpandaManage = "pos.foodpanda.manage"

	SrcFoodpanda          = "pos.foodpanda"
	SrcFoodpandaOrder     = "pos.foodpanda_order"
	EventFoodpandaSaved   = "pos.foodpanda.saved"
	EventFoodpandaChanged = "pos.foodpanda_order.changed"
	EventFoodpandaSettled = "pos.foodpanda.settled"

	// FoodpandaPath is where Foodpanda's requests arrive: the "base URL" of the integration.
	FoodpandaPath = "/api/v1/foodpanda"
	// foodpandaTestURL is the staging service, for the test orders every integration starts with.
	foodpandaTestURL = "https://integration-middleware.stg.restaurant-partners.com"
)

// foodpandaHTTP sends no redirect on: the access token goes to the address asked for and nowhere else.
var foodpandaHTTP = &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// FoodpandaSettings is the company's connection. The password and the secret are never returned.
type FoodpandaSettings struct {
	IsActive    bool   `json:"is_active"`
	APIURL      string `json:"api_url"`
	Username    string `json:"username"`
	HasPassword bool   `json:"has_password"`
	HasSecret   bool   `json:"has_secret"`
	// CourierPays: the Foodpanda rider pays the restaurant in cash when collecting. Otherwise Foodpanda owes it.
	CourierPays bool              `json:"courier_pays"`
	BasePath    string            `json:"base_path"`
	CustomerID  *uuid.UUID        `json:"customer_id"`
	Owes        dec.Decimal       `json:"owes"` // what Foodpanda owes now, before its commission
	Outlets     []FoodpandaOutlet `json:"outlets"`
	Version     int               `json:"version"`
}

// FoodpandaSettingsInput saves the connection.
type FoodpandaSettingsInput struct {
	IsActive    bool    `json:"is_active"`
	APIURL      string  `json:"api_url"`
	Username    string  `json:"username"`
	Password    *string `json:"password,omitempty"` // left out: unchanged; "": removed
	Secret      *string `json:"secret,omitempty"`
	CourierPays bool    `json:"courier_pays"`
	Version     int     `json:"version"`
}

// FoodpandaOutlet is one restaurant on Foodpanda.
type FoodpandaOutlet struct {
	ID             uuid.UUID `json:"id"`
	Name           string    `json:"name"`
	RemoteID       string    `json:"remote_id"` // give it to Foodpanda
	ChainCode      string    `json:"chain_code"`
	VendorCode     string    `json:"vendor_code"`
	GlobalEntityID string    `json:"global_entity_id"`
	TerminalID     uuid.UUID `json:"terminal_id"`
	TerminalName   string    `json:"terminal_name"`
	IsActive       bool      `json:"is_active"`
}

// FoodpandaOutletInput creates or changes an outlet.
type FoodpandaOutletInput struct {
	Name           string    `json:"name"`
	ChainCode      string    `json:"chain_code"`
	VendorCode     string    `json:"vendor_code"`
	GlobalEntityID string    `json:"global_entity_id"`
	TerminalID     uuid.UUID `json:"terminal_id"`
	IsActive       *bool     `json:"is_active"`
}

type foodpandaConfig struct {
	active, courierPays      bool
	apiURL, username         string
	sealedPass, sealedSecret string
	customerID, feeItemID    uuid.UUID
	version                  int
}

func loadFoodpanda(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, lock string) (*foodpandaConfig, error) {
	var c foodpandaConfig
	err := tx.QueryRow(ctx, `SELECT is_active, courier_pays, api_url, username, coalesce(password, ''), coalesce(secret, ''), customer_id, fee_item_id, version
		FROM pos.foodpanda_settings WHERE company_id = $1 `+lock, companyID).
		Scan(&c.active, &c.courierPays, &c.apiURL, &c.username, &c.sealedPass, &c.sealedSecret, &c.customerID, &c.feeItemID, &c.version)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return &c, err
}

func foodpandaAAD(companyID uuid.UUID, field string) []byte {
	return []byte(SrcFoodpanda + ":" + field + ":" + companyID.String())
}

func foodpandaOpen(companyID uuid.UUID, field, sealed string) (string, error) {
	if sealed == "" {
		return "", nil
	}
	keys, err := fiscalKeys()
	if err != nil {
		return "", err
	}
	b, _, err := keys.Open(sealed, foodpandaAAD(companyID, field))
	return string(b), err
}

func (c *foodpandaConfig) client(companyID uuid.UUID) (*foodpanda.Client, error) {
	pass, err := foodpandaOpen(companyID, "password", c.sealedPass)
	if err != nil {
		return nil, err
	}
	if c.username == "" || pass == "" {
		return nil, apperr.Validation("credentials_required", "enter the username and password Foodpanda gave you")
	}
	return &foodpanda.Client{BaseURL: c.apiURL, Username: c.username, Password: pass, HTTP: foodpandaHTTP}, nil
}

// GetFoodpanda returns the connection and the outlets.
func (s *Service) GetFoodpanda(ctx context.Context) (FoodpandaSettings, error) {
	out := FoodpandaSettings{APIURL: foodpandaTestURL, BasePath: FoodpandaPath, Outlets: []FoodpandaOutlet{}}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		c, err := loadFoodpanda(ctx, tx, id.CompanyID, "")
		if err != nil || c == nil {
			return err
		}
		out.IsActive, out.APIURL, out.Username, out.CourierPays, out.Version = c.active, c.apiURL, c.username, c.courierPays, c.version
		out.HasPassword, out.HasSecret, out.CustomerID = c.sealedPass != "", c.sealedSecret != "", &c.customerID
		open, err := acct.ListOpenItems(ctx, tx, id.CompanyID, c.customerID, acct.SideAR, false)
		if err != nil {
			return err
		}
		for _, o := range open {
			out.Owes = out.Owes.Add(o.Open)
		}
		out.Outlets, err = listOutlets(ctx, tx, id.CompanyID)
		return err
	})
	return out, err
}

func listOutlets(ctx context.Context, tx pgx.Tx, companyID uuid.UUID) ([]FoodpandaOutlet, error) {
	rows, err := tx.Query(ctx, `SELECT o.id, o.name, o.remote_id, o.chain_code, o.vendor_code, o.global_entity_id, o.terminal_id, t.name, o.is_active
		FROM pos.foodpanda_outlets o JOIN pos.terminals t ON t.id = o.terminal_id WHERE o.company_id = $1 ORDER BY o.name, o.id`, companyID)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (FoodpandaOutlet, error) {
		var x FoodpandaOutlet
		return x, r.Scan(&x.ID, &x.Name, &x.RemoteID, &x.ChainCode, &x.VendorCode, &x.GlobalEntityID, &x.TerminalID, &x.TerminalName, &x.IsActive)
	})
	if out == nil {
		out = []FoodpandaOutlet{}
	}
	return out, err
}

// SaveFoodpanda saves the connection. The first time it also makes the customer whose account shows what Foodpanda
// owes, and the item delivery fees are sold as.
func (s *Service) SaveFoodpanda(ctx context.Context, in FoodpandaSettingsInput) (FoodpandaSettings, error) {
	in.APIURL, in.Username = strings.TrimRight(strings.TrimSpace(in.APIURL), "/"), strings.TrimSpace(in.Username)
	if in.APIURL == "" {
		in.APIURL = foodpandaTestURL
	}
	if !foodpanda.ValidURL(in.APIURL) {
		return FoodpandaSettings{}, apperr.Validation("bad_api_url", "the address must be the one Foodpanda gave you: https://….restaurant-partners.com")
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		old, err := loadFoodpanda(ctx, tx, id.CompanyID, "FOR UPDATE")
		if err != nil {
			return err
		}
		c := foodpandaConfig{}
		if old != nil {
			c = *old
		}
		if in.Version != c.version {
			return apperr.Conflict("version_conflict", "the Foodpanda settings were changed by someone else; reload them")
		}
		seal := func(field string, v *string, to *string) error {
			if v == nil {
				return nil
			}
			*to = ""
			if t := strings.TrimSpace(*v); t != "" {
				keys, err := fiscalKeys()
				if err != nil {
					return err
				}
				if *to, err = keys.Seal([]byte(t), foodpandaAAD(id.CompanyID, field)); err != nil {
					return err
				}
			}
			return nil
		}
		if err := seal("password", in.Password, &c.sealedPass); err != nil {
			return err
		}
		if err := seal("secret", in.Secret, &c.sealedSecret); err != nil {
			return err
		}
		if in.IsActive && (in.Username == "" || c.sealedPass == "" || c.sealedSecret == "") {
			return apperr.Validation("credentials_required", "the username, the password and the secret from Foodpanda are needed before it can be switched on")
		}
		if old == nil {
			sys := foodpandaIdentity(ctx, id)
			p, err := parties.CreateTx(sys, tx, parties.Input{CompanyID: id.CompanyID, Name: "Foodpanda", IsCustomer: true})
			if err != nil {
				return err
			}
			it, err := inventory.CreateItemTx(sys, tx, inventory.ItemInput{CompanyID: id.CompanyID, Name: "Foodpanda delivery fee", ItemType: "service"})
			if err != nil {
				return err
			}
			c.customerID, c.feeItemID = p.ID, it.ID
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO pos.foodpanda_settings (company_id, tenant_id, is_active, api_url, username, password, secret, customer_id, fee_item_id, courier_pays, updated_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
			ON CONFLICT (company_id) DO UPDATE SET is_active = excluded.is_active, api_url = excluded.api_url, username = excluded.username, password = excluded.password,
				secret = excluded.secret, courier_pays = excluded.courier_pays, updated_by = excluded.updated_by, updated_at = now(), version = pos.foodpanda_settings.version + 1`,
			id.CompanyID, id.TenantID, in.IsActive, in.APIURL, in.Username, nullStr(c.sealedPass), nullStr(c.sealedSecret), c.customerID, c.feeItemID, in.CourierPays, nullUUID(id.UserID)); err != nil {
			return err
		}
		return record(ctx, tx, SrcFoodpanda, id.CompanyID, audit.ActionUpdate, EventFoodpandaSaved, map[string]any{
			"is_active": in.IsActive, "api_url": in.APIURL, "username": in.Username, "courier_pays": in.CourierPays,
			"password_changed": in.Password != nil, "secret_changed": in.Secret != nil,
		})
	})
	if err != nil {
		return FoodpandaSettings{}, err
	}
	return s.GetFoodpanda(ctx)
}

// SaveFoodpandaOutlet creates an outlet (outletID zero) or changes it.
func (s *Service) SaveFoodpandaOutlet(ctx context.Context, outletID uuid.UUID, in FoodpandaOutletInput) (FoodpandaSettings, error) {
	in.Name, in.ChainCode, in.VendorCode, in.GlobalEntityID = strings.TrimSpace(in.Name), strings.TrimSpace(in.ChainCode), strings.TrimSpace(in.VendorCode), strings.TrimSpace(in.GlobalEntityID)
	if in.Name == "" {
		return FoodpandaSettings{}, apperr.Validation("name_required", "give the outlet a name")
	}
	if in.GlobalEntityID == "" {
		in.GlobalEntityID = "FP_PK"
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		if c, err := loadFoodpanda(ctx, tx, id.CompanyID, ""); err != nil {
			return err
		} else if c == nil {
			return apperr.Conflict("not_connected", "save the Foodpanda connection first")
		}
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pos.terminals WHERE id = $1 AND company_id = $2)`, in.TerminalID, id.CompanyID).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return apperr.Validation("terminal_required", "choose the till whose shift takes the orders")
		}
		action := audit.ActionUpdate
		if outletID == uuid.Nil {
			action, outletID = audit.ActionCreate, ids.New()
			b := make([]byte, 10)
			if _, err := rand.Read(b); err != nil {
				return err
			}
			remote := "BS-" + base32.StdEncoding.EncodeToString(b)
			if _, err := tx.Exec(ctx, `INSERT INTO pos.foodpanda_outlets (id, tenant_id, company_id, name, remote_id, chain_code, vendor_code, global_entity_id, terminal_id, is_active)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`, outletID, id.TenantID, id.CompanyID, in.Name, remote, in.ChainCode, in.VendorCode, in.GlobalEntityID, in.TerminalID, activeFlag(in.IsActive)); err != nil {
				return err
			}
		} else {
			tag, err := tx.Exec(ctx, `UPDATE pos.foodpanda_outlets SET name = $3, chain_code = $4, vendor_code = $5, global_entity_id = $6, terminal_id = $7, is_active = $8, updated_at = now()
				WHERE id = $1 AND company_id = $2`, outletID, id.CompanyID, in.Name, in.ChainCode, in.VendorCode, in.GlobalEntityID, in.TerminalID, activeFlag(in.IsActive))
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return apperr.NotFound("outlet")
			}
		}
		return record(ctx, tx, SrcFoodpanda, outletID, action, EventFoodpandaSaved, map[string]any{"outlet": in.Name, "chain_code": in.ChainCode, "vendor_code": in.VendorCode})
	})
	if err != nil {
		return FoodpandaSettings{}, err
	}
	return s.GetFoodpanda(ctx)
}

// FoodpandaMatchInput says which item a dish on Foodpanda is.
type FoodpandaMatchInput struct {
	RemoteKey string    `json:"remote_key"`
	ItemID    uuid.UUID `json:"item_id"`
}

// MatchFoodpanda remembers which item a dish is, for this order and every later one.
func (s *Service) MatchFoodpanda(ctx context.Context, in FoodpandaMatchInput) (FoodpandaMatchInput, error) {
	in.RemoteKey = strings.TrimSpace(in.RemoteKey)
	if in.RemoteKey == "" {
		return in, apperr.Validation("dish_required", "choose the dish to match")
	}
	return in, tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO pos.foodpanda_items (company_id, remote_key, tenant_id, item_id, created_by)
			SELECT company_id, $3, tenant_id, id, $4 FROM inventory.items WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL
			ON CONFLICT (company_id, remote_key) DO UPDATE SET item_id = excluded.item_id, created_by = excluded.created_by, created_at = now()`,
			in.ItemID, id.CompanyID, in.RemoteKey, nullUUID(id.UserID))
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return apperr.NotFound("item")
		}
		return record(ctx, tx, SrcFoodpanda, in.ItemID, audit.ActionUpdate, EventFoodpandaSaved, map[string]any{"dish": in.RemoteKey, "item_id": in.ItemID})
	})
}

func (s *Service) foodpandaClient(ctx context.Context, outletID uuid.UUID) (*foodpanda.Client, FoodpandaOutlet, error) {
	var cl *foodpanda.Client
	var outlet FoodpandaOutlet
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		c, err := loadFoodpanda(ctx, tx, id.CompanyID, "")
		if err != nil {
			return err
		}
		if c == nil {
			return apperr.NotFound("Foodpanda connection")
		}
		if cl, err = c.client(id.CompanyID); err != nil || outletID == uuid.Nil {
			return err
		}
		list, err := listOutlets(ctx, tx, id.CompanyID)
		if err != nil {
			return err
		}
		for _, o := range list {
			if o.ID == outletID {
				outlet = o
				if o.ChainCode == "" {
					return apperr.Validation("chain_required", "enter the outlet's chain code first")
				}
				return nil
			}
		}
		return apperr.NotFound("outlet")
	})
	return cl, outlet, err
}

func foodpandaFailed(err error) error {
	if err == nil {
		return nil
	}
	return apperr.Conflict("foodpanda_refused", "%s", err.Error())
}

// FoodpandaCheck is the outcome of trying the credentials.
type FoodpandaCheck struct {
	OK bool `json:"ok"`
}

// CheckFoodpanda signs in with the saved credentials.
func (s *Service) CheckFoodpanda(ctx context.Context) (FoodpandaCheck, error) {
	cl, _, err := s.foodpandaClient(ctx, uuid.Nil)
	if err != nil {
		return FoodpandaCheck{}, err
	}
	if _, err := cl.Login(ctx); err != nil {
		return FoodpandaCheck{}, foodpandaFailed(err)
	}
	return FoodpandaCheck{OK: true}, nil
}

// FoodpandaStore is whether an outlet takes orders on Foodpanda now, as Foodpanda reports it.
type FoodpandaStore struct {
	State        string     `json:"availabilityState"` // OPEN, CLOSED_UNTIL, CLOSED_TODAY, CLOSED, INACTIVE, UNKNOWN
	States       []string   `json:"availabilityStates"`
	Changeable   bool       `json:"changeable"`
	ClosedUntil  *time.Time `json:"closedUntil"`
	ClosedReason string     `json:"closedReason"`
	Reasons      []string   `json:"closingReasons"`
	Minutes      []int      `json:"closingMinutes"`
	PlatformKey  string     `json:"platformKey"`
	RestaurantID string     `json:"platformRestaurantId"`
}

func (o FoodpandaOutlet) storePath() string {
	return "/v2/chains/" + pathPart(o.ChainCode) + "/remoteVendors/" + pathPart(o.RemoteID) + "/availability"
}

// GetFoodpandaStore asks Foodpanda whether the outlet is open. Foodpanda may still be working it out: an empty list.
func (s *Service) GetFoodpandaStore(ctx context.Context, outletID uuid.UUID) ([]FoodpandaStore, error) {
	cl, outlet, err := s.foodpandaClient(ctx, outletID)
	if err != nil {
		return nil, err
	}
	out := []FoodpandaStore{}
	_, err = cl.Do(ctx, http.MethodGet, outlet.storePath(), nil, &out)
	return out, foodpandaFailed(err)
}

// FoodpandaStoreInput opens the outlet, closes it for some minutes, or for today.
type FoodpandaStoreInput struct {
	State   string `json:"state"`   // OPEN, CLOSED_UNTIL, CLOSED_TODAY
	Minutes int    `json:"minutes"` // CLOSED_UNTIL
	Reason  string `json:"reason"`
}

// SetFoodpandaStore opens or pauses the outlet on Foodpanda.
func (s *Service) SetFoodpandaStore(ctx context.Context, outletID uuid.UUID, in FoodpandaStoreInput) ([]FoodpandaStore, error) {
	list, err := s.GetFoodpandaStore(ctx, outletID)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, apperr.Conflict("not_known_yet", "Foodpanda has not answered yet whether this outlet is open; try again in a few seconds")
	}
	cl, outlet, err := s.foodpandaClient(ctx, outletID)
	if err != nil {
		return nil, err
	}
	for _, st := range list {
		if !st.Changeable {
			return nil, apperr.Conflict("not_changeable", "Foodpanda does not let this outlet change its status now; ask Foodpanda")
		}
		body := map[string]any{"availabilityState": in.State, "platformKey": st.PlatformKey, "platformRestaurantId": st.RestaurantID}
		switch in.State {
		case "OPEN":
		case "CLOSED_UNTIL", "CLOSED_TODAY":
			if in.Reason == "" {
				in.Reason = "OTHER"
			}
			body["closedReason"] = in.Reason
			if in.State == "CLOSED_UNTIL" {
				if in.Minutes <= 0 {
					return nil, apperr.Validation("minutes_required", "say for how many minutes")
				}
				body["closingMinutes"] = in.Minutes
			}
		default:
			return nil, apperr.Validation("bad_state", "state is OPEN, CLOSED_UNTIL or CLOSED_TODAY")
		}
		if _, err := cl.Do(ctx, http.MethodPut, outlet.storePath(), mustJSON(body), nil); err != nil {
			return nil, foodpandaFailed(err)
		}
	}
	if err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		return record(ctx, tx, SrcFoodpanda, outletID, audit.ActionUpdate, EventFoodpandaSaved, map[string]any{"state": in.State, "minutes": in.Minutes, "reason": in.Reason})
	}); err != nil {
		return nil, err
	}
	return s.GetFoodpandaStore(ctx, outletID)
}

// FoodpandaPayoutInput records a payout: what arrived, and what Foodpanda kept as its commission and fees.
type FoodpandaPayoutInput struct {
	Date       string      `json:"date"`
	Received   dec.Decimal `json:"received"`
	Method     string      `json:"method"` // default bank
	AccountID  uuid.UUID   `json:"account_id"`
	Commission dec.Decimal `json:"commission"`
	Reference  string      `json:"reference"`
}

// FoodpandaPayout posts a payout: bank and commission expense against what Foodpanda owes, oldest orders first.
func (s *Service) FoodpandaPayout(ctx context.Context, in FoodpandaPayoutInput) (FoodpandaSettings, error) {
	in.Received, in.Commission = dec.Money(in.Received), dec.Money(in.Commission)
	if in.Received.IsNegative() || in.Commission.IsNegative() || in.Received.Add(in.Commission).IsZero() {
		return FoodpandaSettings{}, apperr.Validation("bad_amount", "enter what was received and what Foodpanda kept")
	}
	if in.Method == "" {
		in.Method = "bank"
	}
	date, err := parseDate(in.Date)
	if err != nil {
		return FoodpandaSettings{}, err
	}
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		if date.IsZero() {
			if err := tx.QueryRow(ctx, `SELECT (now() AT TIME ZONE timezone)::date FROM core.companies WHERE id = $1`, id.CompanyID).Scan(&date); err != nil {
				return err
			}
		}
		c, err := loadFoodpanda(ctx, tx, id.CompanyID, "FOR UPDATE")
		if err != nil {
			return err
		}
		if c == nil {
			return apperr.NotFound("Foodpanda connection")
		}
		open, err := acct.ListOpenItems(ctx, tx, id.CompanyID, c.customerID, acct.SideAR, true)
		if err != nil {
			return err
		}
		owes := dec.Zero
		for _, o := range open {
			owes = owes.Add(o.Open)
		}
		if total := in.Received.Add(in.Commission); total.GreaterThan(owes) {
			return apperr.Validation("more_than_owed", "this adds up to %s, but Foodpanda owes %s", total.StringFixed(2), owes.StringFixed(2))
		}
		pay := acct.PaymentInput{CompanyID: id.CompanyID, Date: date, Direction: "in", PartyID: c.customerID, Method: in.Method, Reference: in.Reference}
		if in.Received.IsPositive() {
			p := pay
			p.Amount, p.AccountID, p.Notes = in.Received, in.AccountID, "Foodpanda payout"
			if _, err := acct.PostPayment(ctx, tx, p); err != nil {
				return err
			}
		}
		if in.Commission.IsPositive() {
			p := pay
			p.Amount, p.Role, p.Notes = in.Commission, sales.RoleCommissionExpense, "Commission and fees kept by Foodpanda"
			if _, err := acct.PostPayment(ctx, tx, p); err != nil {
				return err
			}
		}
		return record(ctx, tx, SrcFoodpanda, id.CompanyID, audit.ActionPost, EventFoodpandaSettled, map[string]any{
			"received": in.Received.String(), "commission": in.Commission.String(), "reference": in.Reference})
	})
	if err != nil {
		return FoodpandaSettings{}, err
	}
	return s.GetFoodpanda(ctx)
}
