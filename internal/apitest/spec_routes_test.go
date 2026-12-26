package apitest

import (
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/core"
	"github.com/erp/erp/internal/modules/hr"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/modules/parties"
	"github.com/erp/erp/internal/modules/payroll"
	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/modules/reports"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/modules/templates"
	"github.com/erp/erp/internal/modules/wms"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/httpx"
)

// The route table of the OpenAPI document. One entry per mounted route, with the Go types the
// handler decodes and encodes. Keep it in step with the modules' http.go files:
// TestOpenAPICoversRouter fails when a mounted route is missing here or an entry has no route.

type secMode string

const (
	secCompany  secMode = "company"  // bearer token + X-Company-Id (the document default)
	secBearer   secMode = "bearer"   // bearer token; X-Company-Id optional
	secPublic   secMode = "public"   // no credentials
	secPlatform secMode = "platform" // X-Platform-Token or an operator's bearer token
)

type wrapMode int

const (
	wrapNone  wrapMode = iota
	wrapItems          // out is one item; the body is {items, next_cursor}
	wrapData           // out is one item; the body is {data: [...]} (wms)
)

type op struct {
	m, p    string // method, path under the group prefix
	sum     string
	desc    string
	perm    string
	sec     secMode // overrides the group's
	q       []string
	in      any    // request body (a zero value of its Go type)
	inCT    string // non-JSON request content types, comma-separated
	optBody bool   // the body may be omitted
	out     any    // response body (a zero value of its Go type); nil with outCT empty = no body
	outCT   string // non-JSON response content types, comma-separated
	wrap    wrapMode
	st      int // success status; 0 = 201 for POST, 204 for DELETE or no body, else 200
}

type group struct {
	tag, tagDesc string
	prefix       string
	sec          secMode
	ops          []op
}

// Mirrors of unexported request and response bodies. A type named module_Name becomes the
// component "module.Name".
type (
	common_IDResult struct {
		ID uuid.UUID `json:"id"`
	}
	common_StatusResult struct {
		ID     uuid.UUID `json:"id"`
		Status string    `json:"status"`
	}
	common_Status struct {
		Status string `json:"status"`
	}
	common_Reason struct {
		Reason string `json:"reason"`
	}
	common_Comment struct {
		Comment string `json:"comment"`
	}
	sales_RouteCustomersInput struct {
		CustomerIDs []uuid.UUID `json:"customer_ids"`
	}
	reports_AnyPage struct {
		Items      []any            `json:"items"`
		NextCursor string           `json:"next_cursor,omitempty"`
		Totals     any              `json:"totals,omitempty"`
		Drill      []*reports.Drill `json:"drill,omitempty"`  // per row, null where the row has no target
		Checks     []reports.Check  `json:"checks,omitempty"` // first page only
	}
	sales_CommissionPage struct {
		sales.CommissionReport
		NextCursor string `json:"next_cursor,omitempty"`
	}
	auth_LoginRequest struct {
		Tenant   string `json:"tenant"`
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	auth_RefreshRequest struct {
		RefreshToken string `json:"refresh_token"`
	}
	core_AssignRoleRequest struct {
		RoleID      uuid.UUID  `json:"role_id"`
		CompanyID   *uuid.UUID `json:"company_id"`
		BranchID    *uuid.UUID `json:"branch_id"`
		WarehouseID *uuid.UUID `json:"warehouse_id"`
	}
	inventory_ModifierItemsRequest struct {
		ItemIDs []uuid.UUID `json:"item_ids"`
	}
	inventory_CreateItemRequest struct {
		Code          string             `json:"code"`
		Name          string             `json:"name"`
		Barcode       string             `json:"barcode"`
		Unit          string             `json:"unit"`
		CostPrice     decimal.Decimal    `json:"cost_price"`
		SalePrice     decimal.Decimal    `json:"sale_price"`
		CategoryID    uuid.UUID          `json:"category_id"`
		ItemType      string             `json:"item_type"`
		ReorderLevel  *decimal.Decimal   `json:"reorder_level"`
		Lots          bool               `json:"lots"`
		Expiry        bool               `json:"expiry"`
		CostByLot     bool               `json:"cost_by_lot"`
		Valuation     string             `json:"valuation_method"`
		SecondaryUnit string             `json:"secondary_unit"`
		StdQty2PerQty decimal.Decimal    `json:"std_qty2_per_qty"`
		CountMethod   string             `json:"count_method"`
		AltUoms       []inventory.AltUom `json:"alternate_units"`
		IsSold        *bool              `json:"is_sold"`
	}
	inventory_FeatureRequest struct {
		On bool `json:"on"`
		inventory.FeatureOptions
	}
	purchase_QuickPurchaseLine struct {
		purchase.QuickPurchaseLine
		ExpiryDate string `json:"expiry_date"`
	}
	purchase_QuickPurchaseRequest struct {
		purchase.QuickPurchaseInput
		DocDate string                       `json:"doc_date"`
		DueDate string                       `json:"due_date"`
		Lines   []purchase_QuickPurchaseLine `json:"lines"`
	}
	purchase_QCRequest struct {
		purchase.QCInput
		DocDate string `json:"doc_date"`
	}
	purchase_BillReceiptsRequest struct {
		purchase.BillReceiptsInput
		DocDate string `json:"doc_date"`
		DueDate string `json:"due_date"`
	}
	purchase_CancelRequest struct {
		Reason string `json:"reason"`
		Date   string `json:"date"`
	}
	purchase_LandedCostRequest struct {
		Date    string                 `json:"doc_date"`
		Charges []purchase.ChargeInput `json:"charges"`
	}
	purchase_ReturnRequest struct {
		purchase.ReturnInput
		DocDate string `json:"doc_date"`
	}
	purchase_PayVendorRequest struct {
		purchase.PayVendorInput
		DocDate string `json:"doc_date"`
	}
	purchase_VendorLedgerPage struct {
		purchase.VendorLedger
		NextCursor string `json:"next_cursor,omitempty"`
	}
	purchase_OrderRequest struct {
		purchase.OrderInput
		DocDate      string `json:"doc_date"`
		ExpectedDate string `json:"expected_date"`
	}
	purchase_ActionRequest struct {
		Version int    `json:"version"`
		Reason  string `json:"reason"`
	}
	purchase_ReceiveLine struct {
		purchase.ReceiveLine
		ExpiryDate string `json:"expiry_date"`
	}
	purchase_ReceiveRequest struct {
		purchase.ReceiveInput
		DocDate string                 `json:"doc_date"`
		Lines   []purchase_ReceiveLine `json:"lines"`
	}
	purchase_BillGRNRequest struct {
		purchase.BillGRNInput
		DocDate string `json:"doc_date"`
		DueDate string `json:"due_date"`
	}
	purchase_RequisitionRequest struct {
		purchase.RequisitionInput
		DocDate  string `json:"doc_date"`
		NeededBy string `json:"needed_by"`
	}
	purchase_RFQRequest struct {
		purchase.RFQInput
		DocDate string `json:"doc_date"`
	}
	purchase_QuotationRequest struct {
		purchase.QuotationInput
		DocDate    string `json:"doc_date"`
		ValidUntil string `json:"valid_until"`
	}
	purchase_AwardRequest struct {
		WarehouseID uuid.UUID `json:"warehouse_id"`
		DocDate     string    `json:"doc_date"`
	}
	wms_ConfirmRequest struct {
		wms.ConfirmInput
		BinCode string `json:"bin_code"`
		Barcode string `json:"barcode"`
	}
	wms_KitResult struct {
		Kit   wms.Kit      `json:"kit"`
		Picks wms.PickPlan `json:"picks"`
	}
	templates_PrintRequest struct {
		DocType    string            `json:"doc_type"`
		ID         uuid.UUID         `json:"id"`
		Paper      string            `json:"paper"`
		TemplateID uuid.UUID         `json:"template_id"`
		Locale     string            `json:"locale"`
		Output     string            `json:"output"`
		Copies     int               `json:"copies"`
		Reprint    bool              `json:"reprint"`
		Params     map[string]string `json:"params"`
		Width      int               `json:"width"`
		CodePage   string            `json:"code_page"`
		OpenDrawer bool              `json:"open_drawer"`
	}
	templates_ShareRequest struct {
		DocType string            `json:"doc_type"`
		ID      uuid.UUID         `json:"id"`
		Channel string            `json:"channel"`
		To      string            `json:"to"`
		Paper   string            `json:"paper"`
		Message string            `json:"message"`
		Params  map[string]string `json:"params"`
	}
	templates_ShareResult struct {
		Channel string                  `json:"channel"`
		URL     string                  `json:"url,omitempty"`
		Message string                  `json:"message,omitempty"`
		Email   *templates.EmailPayload `json:"email,omitempty"`
	}
	templates_LabelsRequest struct {
		Items      []templates.LabelItem `json:"items"`
		BranchID   uuid.UUID             `json:"branch_id"`
		Paper      string                `json:"paper"`
		TemplateID uuid.UUID             `json:"template_id"`
		Locale     string                `json:"locale"`
		Output     string                `json:"output"`
	}
	templates_Builtin struct {
		DocType string `json:"doc_type"`
		Paper   string `json:"paper"`
		HTML    string `json:"html"`
		CSS     string `json:"css"`
		Note    string `json:"note"`
	}
	templates_DocTypes struct {
		DocTypes []templates.DocTypeInfo `json:"doc_types"`
		Papers   []string                `json:"papers"`
		Locales  []string                `json:"locales"`
		Helpers  []string                `json:"helpers"`
		Partials []string                `json:"partials"`
	}
	templates_DataSchema struct {
		DocType      string            `json:"doc_type"`
		Fields       []templates.Field `json:"fields"`
		Sample       map[string]any    `json:"sample"`
		Helpers      []string          `json:"helpers"`
		Partials     []string          `json:"partials"`
		Labels       map[string]string `json:"labels"`
		DefaultPaper string            `json:"default_paper"`
	}
)

// Query parameter sets. "name:type" with type uuid, int, bool, date, decimal or a|b|c; a trailing
// "!" marks it required. "limit" and "cursor" are the shared keyset parameters.
func qs(p ...string) []string { return p }

var paging = qs("limit", "cursor")

func routeGroups() []group {
	purchaseList := append(qs("vendor_id:uuid", "status", "from:date", "to:date"), paging...)
	wmsList := append(qs("warehouse_id:uuid", "status", "type", "assigned_to:uuid"), paging...)
	date := struct {
		Date time.Time `json:"date"`
	}{}
	return append([]group{
		{tag: "system", tagDesc: "Health checks.", prefix: "", sec: secPublic, ops: []op{
			{m: "GET", p: "/healthz", sum: "Liveness", out: struct {
				Status string `json:"status"`
			}{}},
			{m: "GET", p: "/readyz", sum: "Readiness (database reachable); 503 when it is not", out: struct {
				Status   string `json:"status"`
				Database string `json:"database"`
			}{}},
		}},
		{tag: "auth", tagDesc: "Sign in (with optional two-factor step), tokens, the current user, two-factor set-up, PIN and supervisor overrides.", prefix: "/api/v1", sec: secPublic, ops: []op{
			{m: "POST", p: "/auth/login", sum: "Sign in",
				desc: "Rate limited per address and per account (429 with Retry-After). All failures look the same (401). " +
					"Answers 200 with tokens, or with mfa_required and an mfa_token for POST /auth/mfa/verify (or /auth/mfa/setup when enrollment_required).",
				in: auth_LoginRequest{}, out: auth.LoginResult{}, st: 200},
			{m: "POST", p: "/auth/mfa/verify", sum: "Second sign-in step: a TOTP or recovery code", desc: "Rate limited.", in: auth.MFAVerifyRequest{}, out: auth.Tokens{}, st: 200},
			{m: "POST", p: "/auth/mfa/setup", sum: "Set up an authenticator during a sign-in that requires one", desc: "Rate limited. Then verify with a code from the new authenticator.",
				in: auth.MFATokenRequest{}, out: auth.Enrollment{}, st: 200},
			{m: "POST", p: "/auth/refresh", sum: "Rotate a refresh token", desc: "Reusing a rotated token revokes the whole token family.",
				in: auth_RefreshRequest{}, out: auth.Tokens{}, st: 200},
			{m: "POST", p: "/auth/logout", sum: "Revoke a refresh token", in: auth_RefreshRequest{}},
			{m: "GET", p: "/auth/me", sec: secBearer, sum: "The signed-in user, tenant, companies and permissions",
				desc: "With X-Company-Id the permissions are those of that company: denied_permissions lists what is taken away even from \"*\" (modules the platform switched off for the company, and platform-only permissions such as creating a company).", out: auth.Me{}},
			{m: "GET", p: "/auth/security", sec: secBearer, sum: "The caller's two-factor and PIN status", out: auth.SecurityStatus{}},
			{m: "POST", p: "/auth/mfa/enroll", sec: secBearer, sum: "Start two-factor enrollment (secret, otpauth URI, recovery codes)", out: auth.Enrollment{}, st: 200},
			{m: "POST", p: "/auth/mfa/confirm", sec: secBearer, sum: "Confirm enrollment with a first code", in: auth.CodeRequest{}, out: auth.SecurityStatus{}, st: 200},
			{m: "POST", p: "/auth/mfa/disable", sec: secBearer, sum: "Turn two-factor sign-in off (needs a code)", in: auth.CodeRequest{}},
			{m: "POST", p: "/auth/mfa/recovery-codes", sec: secBearer, sum: "Replace the recovery codes (shown once)", in: auth.CodeRequest{}, out: auth.RecoveryCodes{}, st: 200},
			{m: "POST", p: "/auth/pin", sec: secBearer, sum: "Set the first PIN (needs the password)", in: auth.SetPINRequest{}},
			{m: "PUT", p: "/auth/pin", sec: secBearer, sum: "Change the PIN (needs the current PIN)", in: auth.ChangePINRequest{}},
			{m: "POST", p: "/auth/password", sec: secBearer, sum: "Change one's own password (needs the current password)",
				desc: "Ends every other session of the user. A wrong current password counts as a failed sign-in.", in: auth.ChangePasswordRequest{}},
			{m: "POST", p: "/auth/overrides", sec: secCompany, sum: "Supervisor override: a supervisor's PIN approves one action the caller lacks",
				desc: "Returns a short-lived override_token for that action, document and amount.", in: auth.OverrideRequest{}, out: auth.OverrideGrant{}},
		}},
		{tag: "platform", tagDesc: "Operator sign-in, operator accounts and tenant provisioning.", prefix: "/api/v1", sec: secPlatform, ops: []op{
			{m: "POST", p: "/platform/auth/login", sec: secPublic, sum: "Operator sign-in (first step)", desc: "Rate limited. Operators always use two-factor sign-in.",
				in: auth.PlatformLoginRequest{}, out: auth.LoginResult{}, st: 200},
			{m: "POST", p: "/platform/auth/mfa/setup", sec: secPublic, sum: "Set up an operator's authenticator during sign-in", in: auth.MFATokenRequest{}, out: auth.Enrollment{}, st: 200},
			{m: "POST", p: "/platform/auth/mfa/verify", sec: secPublic, sum: "Operator sign-in, second step", in: auth.MFAVerifyRequest{}, out: auth.PlatformTokens{}, st: 200},
			{m: "GET", p: "/platform/auth/me", sum: "The signed-in operator", out: auth.PlatformAdmin{}},
			{m: "POST", p: "/platform/admins", sum: "Create an operator account", in: auth.PlatformAdminInput{}, out: auth.PlatformAdmin{}},
			{m: "POST", p: "/platform/tenants", sum: "Create a tenant with its first company and owner",
				desc: "Creates the tenant, company, HQ branch, MAIN warehouse, system roles, fiscal periods and the company seed data (chart of accounts, units, reason codes).",
				in:   core.ProvisionInput{}, out: core.ProvisionResult{}},
		}},
		{tag: "core", tagDesc: "Companies, users, roles, permissions and the audit log (tenant level).", prefix: "/api/v1", sec: secBearer, ops: []op{
			{m: "GET", p: "/permissions", sum: "Permission catalog", perm: core.PermRoleView, out: "", wrap: wrapItems},
			{m: "GET", p: "/companies", sum: "Companies the caller has a role in", out: core.Company{}, wrap: wrapItems},
			{m: "POST", p: "/companies", sum: "Create a company", perm: core.PermCompanyCreate,
				desc: "No tenant role holds this permission: companies are added by the platform operator (ADR-0032), so tenant callers get 403.", in: core.CompanyInput{}, out: core.Company{}},
			{m: "GET", p: "/companies/{id}", sum: "Get a company", perm: core.PermCompanyView, out: core.Company{}},
			{m: "PUT", p: "/companies/{id}", sum: "Update a company (send version)", perm: core.PermCompanyEdit,
				desc: "settings.modules is kept as stored: the module switches belong to the platform operator.", in: core.CompanyInput{}, out: core.Company{}},
			{m: "GET", p: "/users", sum: "List users", perm: core.PermUserView, q: append(qs("q"), paging...), out: core.User{}, wrap: wrapItems},
			{m: "POST", p: "/users", sum: "Create a user", perm: core.PermUserCreate, in: core.UserInput{}, out: core.User{}},
			{m: "GET", p: "/users/{id}", sum: "Get a user", perm: core.PermUserView, out: core.User{}},
			{m: "PUT", p: "/users/{id}", sum: "Update a user (send version)", perm: core.PermUserEdit, in: core.UserInput{}, out: core.User{}},
			{m: "POST", p: "/users/{id}/reset-password", sum: "Set a new password and end the user's sessions", perm: core.PermUserResetPassword,
				in: struct {
					Password string `json:"password"`
				}{}},
			{m: "GET", p: "/users/{id}/roles", sum: "Role assignments of a user", perm: core.PermUserView, out: core.RoleAssignment{}, wrap: wrapItems},
			{m: "POST", p: "/users/{id}/roles", sum: "Assign a role (company, branch or warehouse scope)", perm: core.PermUserEdit,
				in: core_AssignRoleRequest{}, out: core.RoleAssignment{}},
			{m: "DELETE", p: "/users/{id}/roles/{assignmentId}", sum: "Remove a role assignment", perm: core.PermUserEdit},
			{m: "DELETE", p: "/users/{id}/mfa", sum: "Reset a user's two-factor sign-in (lost authenticator)", perm: core.PermUserResetPassword},
			{m: "DELETE", p: "/users/{id}/pin", sum: "Clear a user's PIN", perm: core.PermUserResetPassword},
			{m: "GET", p: "/company/setup", sum: "The first steps of a new company and which are done", perm: core.PermCompanyView, out: core.CompanySetup{}},
			{m: "GET", p: "/company/modules", sum: "The company's modules and what its plan allows", perm: core.PermSettingsManage, out: core.CompanyModules{}},
			{m: "PUT", p: "/company/modules", sum: "Switch the company's modules within the plan", desc: "quick_flows is always on; a module outside the plan is refused with module_not_in_plan.", perm: core.PermSettingsManage, in: core.ModulesInput{}, out: core.CompanyModules{}},
			{m: "GET", p: "/security/mfa-policy", sum: "Who must use two-factor sign-in", perm: core.PermSettingsManage + " or " + core.PermRoleView, out: core.MFAPolicy{}},
			{m: "PUT", p: "/security/mfa-policy", sum: "Change who must use two-factor sign-in", perm: core.PermSettingsManage, in: core.MFAPolicy{}, out: core.MFAPolicy{}},
			{m: "GET", p: "/roles", sum: "List roles", perm: core.PermRoleView, out: core.Role{}, wrap: wrapItems},
			{m: "POST", p: "/roles", sum: "Create a custom role", perm: core.PermRoleCreate, in: core.RoleInput{}, out: core.Role{}},
			{m: "PUT", p: "/roles/{id}", sum: "Update a custom role (send version)", perm: core.PermRoleEdit, in: core.RoleInput{}, out: core.Role{}},
			{m: "DELETE", p: "/roles/{id}", sum: "Delete a custom role that is not in use", perm: core.PermRoleDelete},
			{m: "GET", p: "/audit/log", sum: "Audit log, newest first", perm: core.PermAuditLogView,
				q: append(qs("entity", "action", "entity_id:uuid", "user_id:uuid", "from:date", "to:date"), paging...), out: audit.Entry{}, wrap: wrapItems},
		}},
		{tag: "core", prefix: "/api/v1", sec: secCompany, ops: []op{
			{m: "GET", p: "/branches", sum: "List branches", perm: core.PermBranchView, out: core.Branch{}, wrap: wrapItems},
			{m: "POST", p: "/branches", sum: "Create a branch", perm: core.PermBranchCreate, in: core.BranchInput{}, out: core.Branch{}},
			{m: "PUT", p: "/branches/{id}", sum: "Update a branch (send version)", perm: core.PermBranchEdit, in: core.BranchInput{}, out: core.Branch{}},
			{m: "DELETE", p: "/branches/{id}", sum: "Delete a branch", perm: core.PermBranchDelete, q: qs("version:int!")},
			{m: "GET", p: "/warehouses", sum: "List warehouses", perm: core.PermWarehouseView, q: qs("branch_id:uuid"), out: core.Warehouse{}, wrap: wrapItems},
			{m: "POST", p: "/warehouses", sum: "Create a warehouse", perm: core.PermWarehouseCreate, in: core.WarehouseInput{}, out: core.Warehouse{}},
			{m: "PUT", p: "/warehouses/{id}", sum: "Update a warehouse (send version)", perm: core.PermWarehouseEdit, in: core.WarehouseInput{}, out: core.Warehouse{}},
			{m: "GET", p: "/fiscal-periods", sum: "List fiscal periods", perm: core.PermFiscalPeriodView, out: core.FiscalPeriod{}, wrap: wrapItems},
			{m: "POST", p: "/fiscal-periods/{id}/close", sum: "Close a period (soft: still open to acct.period.post_closed)", perm: core.PermFiscalPeriodClose,
				in: struct {
					Soft bool `json:"soft"`
				}{}, optBody: true, out: core.FiscalPeriod{}, st: 200},
			{m: "POST", p: "/fiscal-periods/{id}/reopen", sum: "Reopen the latest closed period", perm: core.PermFiscalPeriodReopen, out: core.FiscalPeriod{}, st: 200},
			{m: "GET", p: "/core/job-runs", sum: "Background job runs, newest first", perm: core.PermJobRunView,
				q: append(qs("job", "status"), paging...), out: core.JobRun{}, wrap: wrapItems},
		}},

		{tag: "inventory", tagDesc: "Items, units, prices, stock documents, stock queries, custom fields and CSV imports.", prefix: "/api/v1", sec: secCompany, ops: []op{
			{m: "GET", p: "/inventory/items", sum: "List items", perm: "inventory.item.view",
				q: append(qs("q", "type", "status", "deleted:bool", "sold:bool", "category_id:uuid", "template_id:uuid"), paging...), out: inventory.ItemDetail{}, wrap: wrapItems},
			{m: "POST", p: "/inventory/items", sum: "Create an item", perm: "inventory.item.create", in: inventory_CreateItemRequest{}, out: inventory.ItemDetail{}},
			{m: "GET", p: "/inventory/modifier-groups", sum: "List menu choice groups (sizes, toppings, add-ons)", perm: "inventory.item.view", q: qs("all:bool"), out: inventory.ModifierGroup{}, wrap: wrapItems},
			{m: "POST", p: "/inventory/modifier-groups", sum: "Create a menu choice group", perm: "pos.menu.manage", in: inventory.GroupInput{}, out: inventory.ModifierGroup{}},
			{m: "PUT", p: "/inventory/modifier-groups/{id}", sum: "Change a menu choice group (options left out are switched off)", perm: "pos.menu.manage", in: inventory.GroupInput{}, out: inventory.ModifierGroup{}, st: 200},
			{m: "PUT", p: "/inventory/modifier-groups/{id}/items", sum: "Set the items a choice group applies to", perm: "pos.menu.manage", in: inventory_ModifierItemsRequest{}, out: inventory_ModifierItemsRequest{}, st: 200},
			{m: "GET", p: "/inventory/deals", sum: "List deals (fixed-price bundles with choice slots)", perm: "inventory.item.view", out: inventory.Deal{}, wrap: wrapItems},
			{m: "POST", p: "/inventory/deals", sum: "Create a deal (makes its service item)", perm: "pos.menu.manage", in: inventory.DealInput{}, out: inventory.Deal{}},
			{m: "PUT", p: "/inventory/deals/{id}", sum: "Change a deal: price, window and slots (slots and parts left out are switched off)", perm: "pos.menu.manage", in: inventory.DealInput{}, out: inventory.Deal{}, st: 200},
			{m: "GET", p: "/inventory/menu", sum: "Menu choices for the till: active groups and which items use them", perm: "inventory.item.view", out: inventory.Menu{}},
			{m: "GET", p: "/inventory/serials", sum: "Find serial numbers / IMEIs", desc: "Units whose serial contains q (newest first): bill, invoice, customer and warranty end.", perm: "inventory.item.view", q: qs("q", "item_id:uuid", "limit:int"), out: inventory.SerialRow{}, wrap: wrapItems},
			{m: "GET", p: "/inventory/items/lookup", sum: "Find an item by barcode, code or scale barcode", perm: "inventory.item.view", q: qs("barcode!"), out: inventory.BarcodeHit{}},
			{m: "GET", p: "/inventory/items/{id}", sum: "Get an item", perm: "inventory.item.view", out: inventory.ItemDetail{}},
			{m: "PATCH", p: "/inventory/items/{id}", sum: "Change an item (send version)", perm: "inventory.item.edit", in: inventory.ItemPatch{}, out: inventory.ItemDetail{}},
			{m: "DELETE", p: "/inventory/items/{id}", sum: "Delete an item (soft)", perm: "inventory.item.delete", q: qs("version:int")},
			{m: "POST", p: "/inventory/items/{id}/restore", sum: "Restore a deleted item", perm: "inventory.item.delete", out: inventory.ItemDetail{}, st: 200},
			{m: "GET", p: "/inventory/items/{id}/form-schema", sum: "Item form sections for its features", perm: "inventory.item.view", out: struct {
				Sections []inventory.FormSection `json:"sections"`
			}{}},
			{m: "PUT", p: "/inventory/items/{id}/features/{feature}", sum: "Turn an item feature on or off", perm: "inventory.item.edit", in: inventory_FeatureRequest{}, out: inventory.ItemDetail{}},
			{m: "GET", p: "/inventory/items/{id}/price", sum: "Effective price for a customer, unit, quantity and date", perm: "inventory.item.view",
				q: qs("customer_id:uuid", "uom_id:uuid", "qty:decimal", "date:date"), out: inventory.Price{}},
			{m: "GET", p: "/inventory/items/{id}/uoms", sum: "Units of an item", perm: "inventory.item.view", out: inventory.ItemUomRow{}, wrap: wrapItems},
			{m: "PUT", p: "/inventory/items/{id}/uoms", sum: "Add or change an alternate unit", perm: "inventory.item.edit", in: inventory.AltUom{}, out: inventory.ItemUomRow{}, wrap: wrapItems},
			{m: "DELETE", p: "/inventory/items/{id}/uoms/{uom}", sum: "Remove an alternate unit (by unit code)", perm: "inventory.item.edit"},
			{m: "GET", p: "/inventory/items/{id}/barcodes", sum: "Barcodes of an item", desc: "Oldest first. uom is empty for the base unit.", perm: "inventory.item.view", out: inventory.BarcodeInput{}, wrap: wrapItems},
			{m: "POST", p: "/inventory/items/{id}/barcodes", sum: "Add a barcode", perm: "inventory.item.edit", in: inventory.BarcodeInput{}, out: inventory.BarcodeInput{}},
			{m: "DELETE", p: "/inventory/items/{id}/barcodes/{barcode}", sum: "Remove a barcode", perm: "inventory.item.edit"},
			{m: "GET", p: "/inventory/items/{id}/variants", sum: "Variants of a template item", perm: "inventory.item.view", out: inventory.ItemDetail{}, wrap: wrapItems},
			{m: "POST", p: "/inventory/items/{id}/variants", sum: "Generate variants", perm: "inventory.item.create", in: inventory.VariantInput{}, out: inventory.ItemDetail{}, wrap: wrapItems},
			{m: "GET", p: "/inventory/items/{id}/variant-grid", sum: "A style's variants as a size × colour grid with stock", desc: "Rows are the first attribute (size), columns the others (colour); each cell has the variant, its barcode, price and available stock in every warehouse (X6).", perm: "inventory.item.view", out: inventory.VariantGrid{}},
			{m: "PUT", p: "/inventory/items/{id}/vendors", sum: "Set a vendor of the item", perm: "inventory.item.edit", in: inventory.ItemVendorInput{}, out: inventory.ItemVendorInput{}},
			{m: "DELETE", p: "/inventory/items/{id}/vendors/{party_id}", sum: "Remove a vendor of the item", perm: "inventory.item.edit"},
			{m: "GET", p: "/inventory/categories", sum: "List categories", perm: "inventory.category.view", out: inventory.Category{}, wrap: wrapItems},
			{m: "POST", p: "/inventory/categories", sum: "Create a category", perm: "inventory.category.create", in: inventory.CategoryInput{}, out: inventory.Category{}},
			{m: "PATCH", p: "/inventory/categories/{id}", sum: "Change a category", perm: "inventory.category.edit", in: inventory.CategoryInput{}, out: inventory.Category{}},
			{m: "DELETE", p: "/inventory/categories/{id}", sum: "Delete a category", perm: "inventory.category.delete"},
			{m: "GET", p: "/inventory/brands", sum: "List brands", perm: "inventory.item.view", out: inventory.Brand{}, wrap: wrapItems},
			{m: "POST", p: "/inventory/brands", sum: "Create a brand", perm: "inventory.item.edit", in: struct {
				Name string `json:"name"`
			}{}, out: inventory.Brand{}},
			{m: "DELETE", p: "/inventory/brands/{id}", sum: "Delete a brand", perm: "inventory.item.edit"},
			{m: "GET", p: "/inventory/uoms", sum: "List units of measure", perm: "inventory.uom.view", out: inventory.Uom{}, wrap: wrapItems},
			{m: "POST", p: "/inventory/uoms", sum: "Create a unit of measure", perm: "inventory.uom.create", in: inventory.Uom{}, out: inventory.Uom{}},
			{m: "GET", p: "/inventory/attributes", sum: "List variant attributes", perm: "inventory.item.view", out: inventory.Attribute{}, wrap: wrapItems},
			{m: "GET", p: "/inventory/reason-codes", sum: "List stock reason codes", perm: "inventory.reason_code.view", out: inventory.ReasonCode{}, wrap: wrapItems},
			{m: "PUT", p: "/inventory/scale-barcode-formats", sum: "Save a scale barcode format", perm: "inventory.item.edit", in: inventory.ScaleFormat{}, out: inventory.ScaleFormat{}},
			{m: "GET", p: "/inventory/price-lists", sum: "List price lists", perm: "inventory.price_list.view", out: inventory.PriceList{}, wrap: wrapItems},
			{m: "PUT", p: "/inventory/price-lists", sum: "Create or update a price list", perm: "inventory.price_list.edit", in: inventory.PriceList{}, out: inventory.PriceList{}},
			{m: "GET", p: "/inventory/price-lists/{id}/items", sum: "Prices of a price list", perm: "inventory.price_list.view", q: qs("item_id:uuid"), out: inventory.PriceListItem{}, wrap: wrapItems},
			{m: "PUT", p: "/inventory/price-lists/{id}/items", sum: "Set a price", perm: "inventory.price_list.edit", in: inventory.PriceListItem{}, out: inventory.PriceListItem{}},
			{m: "DELETE", p: "/inventory/price-lists/{id}/items/{price_id}", sum: "Delete a price", perm: "inventory.price_list.edit"},
			{m: "GET", p: "/inventory/stale-stock", sum: "Stale batches for the day-end wastage", desc: "Batches in the warehouse whose last selling day is the date or earlier, still on the shelf (X4).", perm: "inventory.adjustment.view", q: qs("warehouse_id:uuid", "date"), out: inventory.StaleRow{}, wrap: wrapItems},
			{m: "GET", p: "/inventory/serials/{id}/history", sum: "A serial / IMEI unit's history", desc: "Every step of the unit, oldest first: bought, sold, returned, warranty claim, sent to the vendor, replaced, delivered (X7).", perm: "inventory.item.view", out: inventory.SerialEvent{}, wrap: wrapItems},
			{m: "GET", p: "/inventory/items/{id}/accessories", sum: "An item's accessories", desc: "Items the till suggests when this one is sold (X7).", perm: "inventory.item.view", out: inventory.Accessory{}, wrap: wrapItems},
			{m: "PUT", p: "/inventory/items/{id}/accessories", sum: "Set an item's accessories", desc: "Replaces the list, in the order given (at most 20; each a sold item).", perm: "inventory.item.edit", in: struct {
				AccessoryIDs []string `json:"accessory_ids"`
			}{}, out: inventory.Accessory{}, wrap: wrapItems, st: 200},
			{m: "GET", p: "/inventory/warranty-claims", sum: "Warranty claims, newest first", desc: "status: received, at_vendor, ready, delivered, cancelled, or open (the first three); q finds a serial, claim number or customer.", perm: "inventory.warranty.view", q: qs("status", "q", "limit:int"), out: inventory.WarrantyClaim{}, wrap: wrapItems},
			{m: "POST", p: "/inventory/warranty-claims", sum: "Take a unit in on a warranty claim", desc: "The unit must have been sold and have no open claim; in warranty is decided by the date received (X7).", perm: "inventory.warranty.create", in: inventory.ClaimInput{}, out: inventory.WarrantyClaim{}},
			{m: "GET", p: "/inventory/warranty-claims/{id}", sum: "A warranty claim", perm: "inventory.warranty.view", out: inventory.WarrantyClaim{}},
			{m: "POST", p: "/inventory/warranty-claims/{id}/send", sum: "Send the unit to the vendor (RMA)", desc: "The vendor defaults to the one the unit was bought from; the claim gets an RMA number.", perm: "inventory.warranty.edit", optBody: true, in: inventory.ClaimSendInput{}, out: inventory.WarrantyClaim{}, st: 200},
			{m: "POST", p: "/inventory/warranty-claims/{id}/back", sum: "Record what came back", desc: "repaired, replaced (with the new unit's serial, which takes the old unit's sale and warranty) or rejected; the claim is ready to hand back.", perm: "inventory.warranty.edit", in: inventory.ClaimBackInput{}, out: inventory.WarrantyClaim{}, st: 200},
			{m: "POST", p: "/inventory/warranty-claims/{id}/deliver", sum: "Hand the unit back to the customer", perm: "inventory.warranty.edit", optBody: true, in: inventory.ClaimStepInput{}, out: inventory.WarrantyClaim{}, st: 200},
			{m: "POST", p: "/inventory/warranty-claims/{id}/cancel", sum: "Close a claim not sent to the vendor", perm: "inventory.warranty.edit", optBody: true, in: inventory.ClaimStepInput{}, out: inventory.WarrantyClaim{}, st: 200},
			{m: "GET", p: "/inventory/markdowns", sum: "Markdowns, newest first", perm: "inventory.markdown.view", out: inventory.Markdown{}, wrap: wrapItems},
			{m: "POST", p: "/inventory/markdowns", sum: "Mark prices down", desc: "Cuts the sale price by a percent on every priced item of a season, collection, category or list of items (all that are given must match; listed styles take their variants). The old prices are kept (X6).", perm: "inventory.markdown.create", in: inventory.MarkdownInput{}, out: inventory.Markdown{}},
			{m: "GET", p: "/inventory/markdowns/{id}", sum: "A markdown with its items", perm: "inventory.markdown.view", out: inventory.Markdown{}},
			{m: "POST", p: "/inventory/markdowns/{id}/revert", sum: "Undo a markdown", desc: "Items still at the marked-down price go back to their old price.", perm: "inventory.markdown.edit", optBody: true, out: inventory.Markdown{}, st: 200},
			{m: "GET", p: "/inventory/promotions", sum: "List promotions", perm: "inventory.promotion.view", out: inventory.Promotion{}, wrap: wrapItems},
			{m: "POST", p: "/inventory/promotions", sum: "Create a promotion", perm: "inventory.promotion.create", in: inventory.Promotion{}, out: inventory.Promotion{}},
			{m: "PUT", p: "/inventory/promotions/{id}", sum: "Change a promotion", desc: "Receipts already sold keep what they were given.", perm: "inventory.promotion.edit", in: inventory.Promotion{}, out: inventory.Promotion{}},
			{m: "PUT", p: "/inventory/promotions/{id}/active", sum: "Turn a promotion on or off", perm: "inventory.promotion.edit", in: struct {
				Active bool `json:"is_active"`
			}{}},
			{m: "GET", p: "/inventory/items/{id}/pharma", sum: "A medicine's drug details", desc: "Generic name, strength, form, schedule (otc, prescription, controlled), DRAP registration and maximum retail price per base unit (X5). An item without any gets empty OTC details.", perm: "inventory.item.view", out: inventory.ItemPharma{}},
			{m: "PUT", p: "/inventory/items/{id}/pharma", sum: "Set a medicine's drug details", desc: "Prescription and controlled medicines need the doctor and patient on every sale; no sale goes above the MRP.", perm: "inventory.item.edit", in: inventory.ItemPharma{}, out: inventory.ItemPharma{}},
			{m: "GET", p: "/inventory/items/{id}/substitutes", sum: "Other brands of the same generic and strength", desc: "Active items with the same generic name and strength, most on hand first, then the cheapest.", perm: "inventory.item.view", out: inventory.Substitute{}, wrap: wrapItems},
			{m: "GET", p: "/inventory/adjustments", sum: "List stock documents", perm: "inventory.adjustment.view", q: append(qs("kind", "status"), paging...), out: inventory.Adjustment{}, wrap: wrapItems},
			{m: "POST", p: "/inventory/adjustments", sum: "Stock adjustment", perm: "inventory.adjustment.create", in: inventory.AdjustInput{}, out: inventory.Adjustment{}},
			{m: "POST", p: "/inventory/write-offs", sum: "Write off stock (damage, expiry, theft); positive quantities", perm: "inventory.adjustment.write_off", in: inventory.AdjustInput{}, out: inventory.Adjustment{}},
			{m: "POST", p: "/inventory/opening-stock", sum: "Post opening stock", perm: "inventory.opening.post", in: inventory.AdjustInput{}, out: inventory.Adjustment{}},
			{m: "GET", p: "/inventory/adjustments/{id}", sum: "Get a stock document", perm: "inventory.adjustment.view", out: inventory.Adjustment{}},
			{m: "POST", p: "/inventory/adjustments/{id}/post", sum: "Post a draft stock document", perm: "inventory.adjustment.post", in: common_Reason{}, optBody: true, out: inventory.Adjustment{}, st: 200},
			{m: "POST", p: "/inventory/adjustments/{id}/approve", sum: "Approve a stock document over the limit", perm: "inventory.adjustment.approve", in: common_Reason{}, optBody: true, out: inventory.Adjustment{}, st: 200},
			{m: "POST", p: "/inventory/adjustments/{id}/cancel", sum: "Cancel a stock document (reversal)", perm: "inventory.adjustment.cancel", in: common_Reason{}, optBody: true, out: inventory.Adjustment{}, st: 200},
			{m: "POST", p: "/inventory/weight-corrections", sum: "Correct the weight (second quantity) of a lot", perm: "inventory.adjustment.create", in: inventory.WeightCorrection{}, out: inventory.WeightResult{}},
			{m: "GET", p: "/inventory/stock", sum: "Stock summary per item", desc: "Value and avg_cost are zero without inventory.cost.view.", perm: "inventory.item.view",
				q: append(qs("q", "in_stock:bool", "warehouse_id:uuid", "category_id:uuid"), paging...), out: inventory.StockRow{}, wrap: wrapItems},
			{m: "GET", p: "/inventory/stock/expiring", sum: "Lots expiring within days (default 30)", perm: "inventory.item.view", q: qs("as_of:date", "days:int"), out: inventory.ExpiryRow{}, wrap: wrapItems},
			{m: "GET", p: "/inventory/stock/{item_id}", sum: "Stock of one item by warehouse, lot and state", perm: "inventory.item.view", q: qs("uom_id:uuid"), out: inventory.StockDetailRow{}, wrap: wrapItems},
			{m: "GET", p: "/inventory/stock-moves", sum: "Stock ledger", perm: "inventory.item.view", q: append(qs("item_id:uuid", "warehouse_id:uuid"), paging...), out: inventory.LedgerRow{}, wrap: wrapItems},
			{m: "GET", p: "/inventory/reorder-suggestions", sum: "Items at or below their reorder level", perm: "inventory.item.view", out: inventory.ReorderRow{}, wrap: wrapItems},
			{m: "POST", p: "/inventory/reorder-suggestions/refresh", sum: "Generate reorder suggestions", perm: "inventory.item.view", out: struct {
				Created int `json:"created"`
			}{}, st: 200},
			{m: "GET", p: "/core/custom-fields", sum: "Custom field definitions", perm: "core.custom_field.view", q: qs("entity"), out: inventory.CustomFieldDef{}, wrap: wrapItems},
			{m: "PUT", p: "/core/custom-fields", sum: "Create or update a custom field", perm: "core.custom_field.edit", in: inventory.CustomFieldDef{}, out: inventory.CustomFieldDef{}},
			{m: "DELETE", p: "/core/custom-fields/{id}", sum: "Delete a custom field", perm: "core.custom_field.delete"},
			{m: "POST", p: "/core/imports", sum: "Upload a CSV import (items, parties, opening_stock)", perm: "core.import.create",
				desc: "Send the CSV as the body (text/csv) with ?entity=, or as multipart/form-data with the fields entity and file.",
				q:    qs("entity:items|parties|opening_stock", "file_name"), inCT: "text/csv,multipart/form-data", out: inventory.ImportJob{}},
			{m: "GET", p: "/core/imports/{id}/preview", sum: "Validate an import and show the rows", perm: "core.import.create", out: inventory.ImportPreview{}},
			{m: "POST", p: "/core/imports/{id}/commit", sum: "Commit a validated import", perm: "core.import.create", out: inventory.ImportJob{}, st: 200},
		}},

		{tag: "parties", tagDesc: "Customers and vendors, customer groups, payment terms.", prefix: "/api/v1", sec: secCompany, ops: []op{
			{m: "GET", p: "/core/parties", sum: "List parties", perm: "core.party.view",
				q: append(qs("q", "is_customer:bool", "is_vendor:bool", "deleted:bool", "customer_group_id:uuid"), paging...), out: parties.Party{}, wrap: wrapItems},
			{m: "POST", p: "/core/parties", sum: "Create a customer or vendor", perm: "core.party.create", in: parties.Input{}, out: parties.Party{}},
			{m: "GET", p: "/core/parties/{id}", sum: "Get a party", perm: "core.party.view", out: parties.Party{}},
			{m: "PATCH", p: "/core/parties/{id}", sum: "Change a party (send version)", perm: "core.party.edit", in: parties.Patch{}, out: parties.Party{}},
			{m: "DELETE", p: "/core/parties/{id}", sum: "Delete a party (soft)", perm: "core.party.delete", q: qs("version:int")},
			{m: "POST", p: "/core/parties/{id}/restore", sum: "Restore a deleted party", perm: "core.party.delete", out: parties.Party{}, st: 200},
			{m: "POST", p: "/core/parties/{id}/addresses", sum: "Add an address", perm: "core.party.edit", in: parties.Address{}, out: parties.Address{}},
			{m: "DELETE", p: "/core/parties/{id}/addresses/{address_id}", sum: "Remove an address", perm: "core.party.edit"},
			{m: "POST", p: "/core/parties/{id}/contacts", sum: "Add a contact person", perm: "core.party.edit", in: parties.Contact{}, out: parties.Contact{}},
			{m: "DELETE", p: "/core/parties/{id}/contacts/{contact_id}", sum: "Remove a contact person", perm: "core.party.edit"},
			{m: "GET", p: "/core/customer-groups", sum: "List customer groups", perm: "core.customer.view", out: parties.CustomerGroup{}, wrap: wrapItems},
			{m: "PUT", p: "/core/customer-groups", sum: "Create or update a customer group", perm: "core.customer.edit", in: parties.CustomerGroup{}, out: parties.CustomerGroup{}},
			{m: "DELETE", p: "/core/customer-groups/{id}", sum: "Delete a customer group", perm: "core.customer.delete"},
			{m: "GET", p: "/core/payment-terms", sum: "List payment terms", perm: "core.party.view", out: parties.PaymentTerm{}, wrap: wrapItems},
			{m: "PUT", p: "/core/payment-terms", sum: "Create or update a payment term", perm: "core.party.edit", in: parties.PaymentTerm{}, out: parties.PaymentTerm{}},
		}},

		{tag: "purchase", tagDesc: "Quick Purchase, vendor bills, returns, payments, payables, orders, receipts, requisitions and RFQs. Dates in bodies are YYYY-MM-DD.", prefix: "/api/v1/purchase", sec: secCompany, ops: []op{
			{m: "POST", p: "/quick-purchases", sum: "Quick Purchase: receive, bill and optionally pay in one step", perm: "purchase.quick_purchase.create",
				desc: "Without payment the bill is on credit and due after the vendor's credit days.", in: purchase_QuickPurchaseRequest{}, out: purchase.PurchaseResult{}},
			{m: "POST", p: "/quick-purchases/preview", sum: "Preview a Quick Purchase (nothing is saved)", perm: "purchase.quick_purchase.create", in: purchase_QuickPurchaseRequest{}, out: purchase.PurchaseResult{}, st: 200},
			{m: "GET", p: "/vendor-bills", sum: "List vendor bills", perm: "purchase.bill.view", q: purchaseList, out: purchase.Bill{}, wrap: wrapItems},
			{m: "POST", p: "/vendor-bills", sum: "Bill one or more goods receipts of a vendor", perm: "purchase.bill.create", in: purchase_BillReceiptsRequest{}, out: purchase.PurchaseResult{}},
			{m: "POST", p: "/vendor-bills/from-grns", sum: "Bill one or more goods receipts of a vendor (same as POST /vendor-bills)", perm: "purchase.bill.create", in: purchase_BillReceiptsRequest{}, out: purchase.PurchaseResult{}},
			{m: "GET", p: "/vendor-bills/{id}", sum: "Get a vendor bill", perm: "purchase.bill.view", out: purchase.Bill{}},
			{m: "GET", p: "/vendor-bills/{id}/match", sum: "Three-way match of a bill", perm: "purchase.bill.view", out: purchase.Match{}},
			{m: "POST", p: "/vendor-bills/{id}/cancel", sum: "Cancel a vendor bill (reversal)", perm: "purchase.bill.cancel", in: purchase_CancelRequest{}, out: purchase.Bill{}, st: 200},
			{m: "POST", p: "/vendor-bills/{id}/landed-costs", sum: "Add landed costs to a bill", perm: "inventory.landed_cost.create", in: purchase_LandedCostRequest{}, out: purchase.LandedCost{}, wrap: wrapItems},
			{m: "GET", p: "/returns", sum: "List purchase returns", perm: "purchase.return.view", q: purchaseList, out: purchase.PurchaseReturn{}, wrap: wrapItems},
			{m: "GET", p: "/returns/{id}", sum: "Get a purchase return", perm: "purchase.return.view", out: purchase.PurchaseReturn{}},
			{m: "POST", p: "/returns", sum: "Return goods to a vendor", perm: "purchase.return.create", in: purchase_ReturnRequest{}, out: purchase.ReturnResult{}},
			{m: "POST", p: "/vendor-payments", sum: "Pay a vendor", desc: "Allocations also need acct.payment.allocate.", perm: "acct.payment.create", in: purchase_PayVendorRequest{}, out: acct.PaymentResult{}},
			{m: "GET", p: "/vendors/{id}/ledger", sum: "Vendor ledger, newest entry first", perm: "purchase.bill.view", q: append(qs("from:date", "to:date"), paging...), out: purchase_VendorLedgerPage{}},
			{m: "GET", p: "/payables", sum: "Open vendor bills (aged)", perm: "purchase.bill.view", q: append(qs("vendor_id:uuid", "as_of:date", "overdue:bool"), paging...), out: purchase.Payable{}, wrap: wrapItems},
			{m: "POST", p: "/orders", sum: "Create a purchase order", perm: "purchase.order.create", in: purchase_OrderRequest{}, out: purchase.Order{}},
			{m: "GET", p: "/orders", sum: "List purchase orders", perm: "purchase.order.view", q: purchaseList, out: purchase.Order{}, wrap: wrapItems},
			{m: "GET", p: "/orders/{id}", sum: "Get a purchase order", perm: "purchase.order.view", out: purchase.Order{}},
			{m: "PUT", p: "/orders/{id}", sum: "Change a draft purchase order", perm: "purchase.order.edit", q: qs("version:int!"), in: purchase_OrderRequest{}, out: purchase.Order{}},
			{m: "POST", p: "/orders/{id}/submit", sum: "Submit a purchase order", perm: "purchase.order.edit", in: purchase_ActionRequest{}, optBody: true, out: purchase.Order{}, st: 200},
			{m: "POST", p: "/orders/{id}/reopen", sum: "Reopen a purchase order", perm: "purchase.order.edit", in: purchase_ActionRequest{}, optBody: true, out: purchase.Order{}, st: 200},
			{m: "POST", p: "/orders/{id}/close", sum: "Close a purchase order", perm: "purchase.order.edit", in: purchase_ActionRequest{}, optBody: true, out: purchase.Order{}, st: 200},
			{m: "POST", p: "/orders/{id}/approve", sum: "Approve a purchase order", perm: purchase.PermApproveOrder, in: purchase_ActionRequest{}, optBody: true, out: purchase.Order{}, st: 200},
			{m: "POST", p: "/orders/{id}/cancel", sum: "Cancel a purchase order", perm: "purchase.order.cancel", in: purchase_ActionRequest{}, optBody: true, out: purchase.Order{}, st: 200},
			{m: "POST", p: "/orders/{id}/receive", sum: "Receive goods against an order (GRN)", desc: "qc_required on the receipt or a line holds goods in QC.", perm: "purchase.grn.create",
				in: purchase_ReceiveRequest{}, optBody: true, out: purchase.GRN{}},
			{m: "GET", p: "/grns", sum: "List goods receipts", perm: "purchase.grn.view", q: append(purchaseList, "purchase_order_id:uuid"), out: purchase.GRN{}, wrap: wrapItems},
			{m: "GET", p: "/grns/{id}", sum: "Get a goods receipt", perm: "purchase.grn.view", out: purchase.GRN{}},
			{m: "POST", p: "/grns/{id}/qc", sum: "Accept or reject goods held in QC", perm: "purchase.grn.approve", in: purchase_QCRequest{}, out: purchase.QCResult{}, st: 200},
			{m: "POST", p: "/grns/{id}/bill", sum: "Bill a goods receipt", desc: "accept_variance also needs purchase.bill.override_match.", perm: "purchase.bill.create",
				in: purchase_BillGRNRequest{}, optBody: true, out: purchase.PurchaseResult{}},
			{m: "POST", p: "/grns/{id}/cancel", sum: "Cancel a goods receipt", perm: "purchase.grn.cancel", in: purchase_CancelRequest{}, out: purchase.GRN{}, st: 200},
			{m: "GET", p: "/requisitions", sum: "List requisitions", perm: "purchase.requisition.view", q: purchaseList, out: purchase.Requisition{}, wrap: wrapItems},
			{m: "GET", p: "/requisitions/{id}", sum: "Get a requisition", perm: "purchase.requisition.view", out: purchase.Requisition{}},
			{m: "POST", p: "/requisitions", sum: "Create a requisition", perm: "purchase.requisition.create", in: purchase_RequisitionRequest{}, out: purchase.Requisition{}},
			{m: "POST", p: "/requisitions/{id}/submit", sum: "Submit a requisition", perm: "purchase.requisition.edit", in: purchase_ActionRequest{}, optBody: true, out: common_StatusResult{}, st: 200},
			{m: "POST", p: "/requisitions/{id}/close", sum: "Close a requisition", perm: "purchase.requisition.edit", in: purchase_ActionRequest{}, optBody: true, out: common_StatusResult{}, st: 200},
			{m: "POST", p: "/requisitions/{id}/approve", sum: "Approve a requisition", perm: "purchase.requisition.approve", in: purchase_ActionRequest{}, optBody: true, out: common_StatusResult{}, st: 200},
			{m: "POST", p: "/requisitions/{id}/cancel", sum: "Cancel a requisition", perm: "purchase.requisition.cancel", in: purchase_ActionRequest{}, optBody: true, out: common_StatusResult{}, st: 200},
			{m: "GET", p: "/rfqs", sum: "List requests for quotation", desc: "vendor_id lists the RFQs the vendor quoted on.", perm: "purchase.rfq.view", q: purchaseList, out: purchase.RFQ{}, wrap: wrapItems},
			{m: "GET", p: "/rfqs/{id}", sum: "Get a request for quotation", perm: "purchase.rfq.view", out: purchase.RFQ{}},
			{m: "POST", p: "/rfqs", sum: "Create a request for quotation", perm: "purchase.rfq.create", in: purchase_RFQRequest{}, out: purchase.RFQ{}},
			{m: "GET", p: "/rfqs/{id}/comparison", sum: "Compare the quotations of an RFQ", perm: "purchase.rfq.view", out: purchase.Comparison{}},
			{m: "POST", p: "/vendor-quotations", sum: "Record a vendor quotation", perm: "purchase.rfq.edit", in: purchase_QuotationRequest{}, out: purchase.Quotation{}},
			{m: "POST", p: "/vendor-quotations/{id}/award", sum: "Award a quotation: creates a purchase order", perm: "purchase.rfq.approve and purchase.order.create",
				in: purchase_AwardRequest{}, optBody: true, out: purchase.Order{}},
		}},

		{tag: "sales", tagDesc: "Quick Sale, invoices, returns, customer credit (receipts, khata, due list), installments, cash loans, goods on approval, orders and profit. Dates in bodies are YYYY-MM-DD.", prefix: "/api/v1/sales", sec: secCompany, ops: []op{
			{m: "GET", p: "/preorders", sum: "Pre-orders by pickup time", desc: "status: open, collected, cancelled (all when blank); date: the local pickup day.", perm: "sales.preorder.view", q: qs("status", "date"), out: sales.Preorder{}, wrap: wrapItems},
			{m: "POST", p: "/preorders", sum: "Take a pre-order with a deposit", desc: "The deposit is an advance on the customer's account; pickup_at is local time YYYY-MM-DDTHH:MM (X4).", perm: "sales.preorder.create", in: sales.PreorderInput{}, out: sales.Preorder{}},
			{m: "GET", p: "/preorders/{id}", sum: "A pre-order", perm: "sales.preorder.view", out: sales.Preorder{}},
			{m: "POST", p: "/preorders/{id}/collect", sum: "Hand a pre-order over", desc: "Sells it to the customer (the deposit is used first); the payments pay the rest.", perm: "sales.preorder.edit", optBody: true, in: sales.PreorderCollectInput{}, out: sales.Preorder{}, st: 200},
			{m: "POST", p: "/preorders/{id}/cancel", sum: "Cancel a pre-order", desc: "The deposit stays on the customer's account as an advance.", perm: "sales.preorder.edit", in: sales.PreorderCancelInput{}, out: sales.Preorder{}, st: 200},
			{m: "POST", p: "/quick-sales", sum: "Quick Sale", desc: "Cost and profit are zero without sales.profit.view.", perm: "sales.quick_sale.post", in: sales.SaleInput{}, out: sales.SaleResult{}},
			{m: "POST", p: "/invoices", sum: "Post a sales invoice", perm: "sales.invoice.post", in: sales.SaleInput{}, out: sales.SaleResult{}},
			{m: "GET", p: "/invoices", sum: "List invoices", perm: "sales.invoice.view", q: append(qs("kind", "customer_id:uuid", "from:date", "to:date"), paging...), out: sales.InvoiceRow{}, wrap: wrapItems},
			{m: "GET", p: "/invoices/{id}", sum: "Get an invoice", perm: "sales.invoice.view", out: sales.Invoice{}},
			{m: "POST", p: "/invoices/{id}/cancel", sum: "Cancel an invoice (reversal)", perm: "sales.invoice.cancel", in: sales.CancelInput{}, out: common_StatusResult{}, st: 200},
			{m: "POST", p: "/returns", sum: "Sales return against an invoice", perm: "sales.return.post", in: sales.ReturnInput{}, out: sales.ReturnResult{}},
			{m: "POST", p: "/returns/without-invoice", sum: "Sales return without an invoice", desc: "Cost fields are zero without sales.profit.view.",
				perm: "sales.return.post and " + sales.PermReturnWithoutInvoice, in: sales.NoInvoiceReturnInput{}, out: sales.NoInvoiceReturnResult{}},
			{m: "GET", p: "/commissions", sum: "Salesperson commissions", desc: "A profit-based base is zero without sales.profit.view.", perm: sales.PermCommissionView,
				q: append(qs("salesperson_id:uuid", "from:date", "to:date"), paging...), out: sales_CommissionPage{}},
			{m: "GET", p: "/commission-rules", sum: "Commission rules (active only unless all=true)", perm: sales.PermCommissionView, q: qs("all:bool"),
				out: sales.CommissionRule{}, wrap: wrapItems},
			{m: "POST", p: "/commission-rules", sum: "Create a commission rule", perm: sales.PermCommissionCreate, in: sales.CommissionRuleInput{}, out: sales.CommissionRule{}},
			{m: "POST", p: "/commission-rules/{id}/deactivate", sum: "Deactivate a commission rule (no body)", perm: sales.PermCommissionEdit,
				out: struct {
					ID       uuid.UUID `json:"id"`
					IsActive bool      `json:"is_active"`
				}{}, st: 200},
			{m: "POST", p: "/receipts", sum: "Receive a payment from a customer", desc: "Without allocations the oldest due bill is settled first.", perm: "acct.receipt.post", in: sales.ReceiptInput{}, out: acct.PaymentResult{}},
			{m: "GET", p: "/customers/{id}/khata", sum: "Customer account statement (khata)", perm: "reports.credit.view or acct.receipt.view", q: qs("side:ar|loan", "from:date", "to:date"), out: sales.Khata{}},
			{m: "GET", p: "/customers/{id}/outstanding", sum: "What a customer owes, with open items and credit left", perm: "reports.credit.view or acct.receipt.view", q: qs("as_of:date"), out: sales.Outstanding{}},
			{m: "GET", p: "/due", sum: "Due and overdue list (aged)", perm: "reports.credit.view", q: qs("overdue_only:bool", "side:ar|loan", "customer_id:uuid", "as_of:date"), out: sales.DueList{}},
			{m: "POST", p: "/reminders", sum: "Log a payment reminder", perm: "sales.reminder.create", in: sales.ReminderInput{}, out: common_IDResult{}},
			{m: "GET", p: "/customers/{id}/reminders", sum: "Reminders sent to a customer", perm: "sales.reminder.view", out: sales.Reminder{}, wrap: wrapItems},
			{m: "POST", p: "/write-offs", sum: "Write off a bad debt", perm: sales.PermBadDebtWriteOff, in: sales.WriteOffInput{}, out: sales.WriteOffResult{}},
			{m: "POST", p: "/invoices/{id}/installments", sum: "Split an invoice into installments", perm: "sales.installment_plan.create", in: sales.InstallmentInput{}, out: sales.PlanResult{}},
			{m: "GET", p: "/invoices/{id}/installments", sum: "Installment plan of an invoice", perm: "sales.installment_plan.view", q: qs("as_of:date"), out: sales.PlanResult{}},
			{m: "POST", p: "/installments/{id}/late-fee", sum: "Charge the late fee of an installment", perm: "sales.installment_plan.post", in: date2(), out: sales.LateFeeResult{}},
			{m: "POST", p: "/late-fees/run", sum: "Charge every late fee due as of a date", perm: "sales.installment_plan.post", in: struct {
				AsOf string `json:"as_of"`
			}{}, out: sales.LateFeeResult{}, wrap: wrapItems, st: 200},
			{m: "GET", p: "/recurring-invoices", sum: "Recurring invoices", desc: "Active first, then by the next date; at most 500.", perm: "sales.invoice.view", out: sales.Recurring{}, wrap: wrapItems},
			{m: "POST", p: "/recurring-invoices", sum: "Set an invoice to repeat", desc: "frequency: weekly, monthly, quarterly or yearly. The first invoice is made on start_date (today when empty). A line without unit_price takes the price list on the day.", perm: "sales.invoice.create", in: sales.RecurringInput{}, out: sales.Recurring{}},
			{m: "PUT", p: "/recurring-invoices/{id}/active", sum: "Pause or resume a recurring invoice", perm: "sales.invoice.create", in: struct {
				Active bool `json:"active"`
			}{}, out: sales.Recurring{}, st: 200},
			{m: "POST", p: "/recurring-invoices/run", sum: "Make every recurring invoice due as of a date", desc: "Also run daily by the worker. An invoice that cannot be made comes back with its error and is kept on the recurring invoice (last_error).", perm: "sales.invoice.create", in: struct {
				Date string `json:"date"`
			}{}, out: sales.RecurringRun{}, wrap: wrapItems, st: 200},
			{m: "POST", p: "/loans", sum: "Lend cash to a customer", perm: "sales.loan.post", in: sales.LoanInput{}, out: sales.LoanResult{}},
			{m: "GET", p: "/loans/summary", sum: "Cash lent, recovered and outstanding", perm: "reports.credit.view", q: qs("from:date", "to:date", "as_of:date"), out: sales.LoanSummary{}},
			{m: "GET", p: "/loans/{id}", sum: "Get a cash loan with its schedule", perm: "sales.loan.view", out: sales.LoanResult{}},
			{m: "POST", p: "/loan-repayments", sum: "Receive a loan repayment", perm: "sales.loan.post or acct.receipt.post", in: sales.LoanRepaymentInput{}, out: acct.PaymentResult{}},
			{m: "POST", p: "/approval-notes", sum: "Issue goods on approval", perm: "sales.approval_note.post", in: sales.ApprovalInput{}, out: sales.ApprovalResult{}},
			{m: "GET", p: "/approval-notes/{id}", sum: "Get an approval note", perm: "sales.approval_note.view", out: sales.ApprovalResult{}},
			{m: "POST", p: "/approval-notes/{id}/settle", sum: "Settle an approval note: kept goods are invoiced, the rest returned", perm: "sales.approval_note.post", in: sales.SettleInput{}, out: sales.ApprovalResult{}, st: 200},
			{m: "GET", p: "/on-approval", sum: "Goods out on approval", perm: "sales.approval_note.view", q: qs("customer_id:uuid"), out: sales.OnApprovalRow{}, wrap: wrapItems},
			{m: "POST", p: "/quotations", sum: "Create a sales quotation", perm: "sales.quotation.create", in: sales.QuotationInput{}, out: sales.DocResult{}},
			{m: "POST", p: "/orders", sum: "Create a sales order", perm: "sales.order.post", in: sales.OrderInput{}, out: sales.OrderResult{}},
			{m: "POST", p: "/orders/{id}/cancel", sum: "Cancel a sales order", perm: "sales.order.cancel", in: common_Reason{}, out: common_StatusResult{}, st: 200},
			{m: "GET", p: "/orders/{id}", sum: "A sales order with its lines", perm: "sales.order.view", out: sales.OrderDetail{}},
			{m: "POST", p: "/orders/{id}/release", sum: "Release an order from credit hold", desc: "An order of a customer whose credit policy is hold waits on hold when it would take the customer over the limit or the customer has overdue invoices (X2). Released, it can be delivered.", perm: "sales.order.approve", optBody: true, out: common_StatusResult{}, st: 200},
			{m: "GET", p: "/routes", sum: "Sales routes", desc: "Each with its salesperson, van (warehouse), visit days (bits, Monday = 1) and number of customers.", perm: "sales.route.view", out: sales.Route{}, wrap: wrapItems},
			{m: "POST", p: "/routes", sum: "Create a sales route", perm: "sales.route.create", in: sales.RouteInput{}, out: sales.Route{}},
			{m: "PUT", p: "/routes/{id}", sum: "Change a sales route", perm: "sales.route.edit", in: sales.RouteInput{}, out: sales.Route{}, st: 200},
			{m: "GET", p: "/routes/{id}/customers", sum: "A route's customers in visit order", perm: "sales.route.view", out: sales.RouteCustomer{}, wrap: wrapItems},
			{m: "PUT", p: "/routes/{id}/customers", sum: "Set a route's customers", desc: "The order given is the visit order; a customer leaves any other route.", perm: "sales.route.edit", in: sales_RouteCustomersInput{}, out: sales.RouteCustomer{}, wrap: wrapItems, st: 200},
			{m: "POST", p: "/schemes/quote", sum: "What the customer's trade schemes give a sale", desc: "Buy X get Y gives free goods on top of the quantity bought; other promotions a line discount, on lines without a discount of their own. Nothing is posted.", perm: "sales.quick_sale.post", in: sales.SchemeQuoteInput{}, out: sales.SchemeQuote{}, st: 200},
			{m: "GET", p: "/targets", sum: "Salesperson targets of a month", desc: "Achieved is the invoices' sales after discounts and before tax, less sales returns.", perm: "sales.target.view", q: qs("month:string"), out: sales.Target{}, wrap: wrapItems},
			{m: "PUT", p: "/targets", sum: "Set a salesperson's target", desc: "A zero amount removes it.", perm: "sales.target.edit", in: sales.TargetInput{}, out: sales.Target{}, wrap: wrapItems, st: 200},
			{m: "POST", p: "/orders/{id}/deliveries", sum: "Deliver a sales order", perm: "sales.delivery.post", in: sales.DeliveryInput{}, out: sales.DeliveryResult{}},
			{m: "POST", p: "/orders/{id}/invoice", sum: "Invoice a sales order", perm: "sales.invoice.post", in: sales.OrderInvoiceInput{}, out: sales.SaleResult{}},
			{m: "GET", p: "/profit/{by}", sum: "Profit by lines, invoices, products or customers", desc: "by is lines, invoices, products or customers.", perm: sales.PermProfitView,
				q: qs("from:date", "to:date", "customer_id:uuid", "item_id:uuid", "invoice_id:uuid"), out: sales.ProfitRow{}, wrap: wrapItems},
		}},

		{tag: "pos", tagDesc: "Point of sale: terminals, shifts, selling, voids, returns, held carts and offline sync. Request bodies may be empty.", prefix: "/api/v1/pos", sec: secCompany, ops: []op{
			{m: "POST", p: "/terminals", sum: "Create a terminal", perm: pos.PermRegisterManage, in: pos.TerminalInput{}, optBody: true, out: pos.Terminal{}},
			{m: "GET", p: "/terminals", sum: "List terminals", perm: "any POS permission", out: pos.Terminal{}, wrap: wrapItems},
			{m: "GET", p: "/terminals/{id}", sum: "Get a terminal", perm: "any POS permission", out: pos.Terminal{}},
			{m: "PUT", p: "/terminals/{id}", sum: "Update a terminal", perm: pos.PermRegisterManage, in: pos.TerminalInput{}, optBody: true, out: pos.Terminal{}},
			{m: "GET", p: "/lookup", sum: "Item lookup for the register", perm: pos.PermSaleCreate, q: qs("terminal_id:uuid!", "code"), out: pos.LookupResult{}},
			{m: "POST", p: "/shifts", sum: "Open a shift", perm: pos.PermShiftOpen, in: pos.OpenShiftInput{}, optBody: true, out: pos.Shift{}},
			{m: "GET", p: "/shifts/{id}", sum: "Get a shift", perm: "any POS permission", out: pos.Shift{}},
			{m: "GET", p: "/shifts/{id}/x-report", sum: "X report (shift so far)", perm: pos.PermShiftView + " or " + pos.PermShiftClose, out: pos.Report{}},
			{m: "GET", p: "/shifts/{id}/z-report", sum: "Z report (closed shift)", perm: pos.PermShiftView + " or " + pos.PermShiftClose, out: pos.Report{}},
			{m: "POST", p: "/shifts/{id}/close", sum: "Close a shift with the counted cash", perm: pos.PermShiftClose, in: pos.CloseShiftInput{}, optBody: true, out: pos.CloseResult{}, st: 200},
			{m: "POST", p: "/shifts/{id}/cash-movements", sum: "Cash in or out of the drawer", perm: pos.PermCashMove, in: pos.CashMovementInput{}, optBody: true, out: pos.CashMovement{}},
			{m: "POST", p: "/shifts/{id}/drawer-open", sum: "Open the drawer without a sale (logged)",
				desc: "A cashier without pos.drawer.open sends a supervisor's override token.", perm: pos.PermDrawerOpen + " or " + pos.PermSaleCreate,
				in: pos.DrawerOpenInput{}, optBody: true, out: pos.DrawerOpen{}},
			{m: "POST", p: "/sales", sum: "Ring up a sale", perm: pos.PermSaleCreate, in: pos.SaleInput{}, optBody: true, out: pos.SaleResult{}},
			{m: "POST", p: "/receipts/{id}/void", sum: "Void a receipt", perm: pos.PermSaleVoid, in: pos.VoidInput{}, optBody: true, out: struct {
				InvoiceID uuid.UUID `json:"invoice_id"`
				Status    string    `json:"status"`
			}{}, st: 200},
			{m: "POST", p: "/returns", sum: "Return items of a receipt", perm: pos.PermReturnCreate, in: pos.ReturnInput{}, optBody: true, out: pos.ReturnResult{}},
			{m: "GET", p: "/tables", sum: "Dining tables with their open order", desc: "Restaurant (ADR-0035). all=true includes tables not in use.", perm: "any POS permission or pos.table.manage", q: qs("all:bool"), out: pos.Table{}, wrap: wrapItems},
			{m: "POST", p: "/tables", sum: "Add a dining table", perm: pos.PermTableManage, in: pos.TableInput{}, out: pos.Table{}},
			{m: "PUT", p: "/tables/{id}", sum: "Change a dining table", perm: pos.PermTableManage, in: pos.TableInput{}, out: pos.Table{}, st: 200},
			{m: "GET", p: "/delivery-zones", sum: "Delivery zones and their charges", desc: "Restaurant (ADR-0040).", perm: "pos.delivery.* or pos.sale.create", out: pos.Zone{}, wrap: wrapItems},
			{m: "POST", p: "/delivery-zones", sum: "Add a delivery zone", desc: "Creates the zone's charge item (a service sold at the charge).", perm: pos.PermDeliverySetup, in: pos.ZoneInput{}, out: pos.Zone{}},
			{m: "PUT", p: "/delivery-zones/{id}", sum: "Change a delivery zone", perm: pos.PermDeliverySetup, in: pos.ZoneInput{}, out: pos.Zone{}, st: 200},
			{m: "GET", p: "/riders", sum: "Riders with cash due and orders out", perm: "pos.delivery.* or pos.sale.create", out: pos.Rider{}, wrap: wrapItems},
			{m: "POST", p: "/riders", sum: "Add a rider", perm: pos.PermDeliverySetup, in: pos.RiderInput{}, out: pos.Rider{}},
			{m: "PUT", p: "/riders/{id}", sum: "Change a rider", perm: pos.PermDeliverySetup, in: pos.RiderInput{}, out: pos.Rider{}, st: 200},
			{m: "POST", p: "/riders/{id}/settle", sum: "Hand a rider's cash on delivery in at a till", desc: "Cash in from Cash with Riders for every delivered, unsettled order.", perm: pos.PermDeliveryDispatch, in: pos.SettleInput{}, out: pos.Settlement{}, st: 200},
			{m: "GET", p: "/deliveries", sum: "Delivery board", desc: "Orders preparing or out, and those finished in the last day or not yet settled.", perm: "pos.delivery.* or pos.sale.create", q: qs("status"), out: pos.Delivery{}, wrap: wrapItems},
			{m: "GET", p: "/deliveries/lookup", sum: "Last name, address and zone used for a phone number", perm: "pos.delivery.* or pos.sale.create", q: qs("phone!"), out: pos.DeliveryLookup{}},
			{m: "POST", p: "/deliveries/{id}/actions", sum: "Dispatch, deliver or return a delivery", desc: "returned voids the receipt in the same transaction (reason required).", perm: pos.PermDeliveryDispatch, in: pos.DeliveryAction{}, out: pos.Delivery{}, st: 200},
			{m: "GET", p: "/kitchen-stations", sum: "Kitchen stations with their routes", desc: "Restaurant (ADR-0041).", perm: "any pos.kitchen.* permission", out: pos.Station{}, wrap: wrapItems},
			{m: "POST", p: "/kitchen-stations", sum: "Add a kitchen station", desc: "category_ids and item_ids routed here move from any other station.", perm: pos.PermKitchenSetup, in: pos.StationInput{}, out: pos.Station{}},
			{m: "PUT", p: "/kitchen-stations/{id}", sum: "Change a kitchen station and its routes", perm: pos.PermKitchenSetup, in: pos.StationInput{}, out: pos.Station{}, st: 200},
			{m: "POST", p: "/kitchen-tickets", sum: "Send dishes to the kitchen", desc: "Numbered per company and business day; each dish goes to its item's station, else its category's, else the first active station.", perm: pos.PermKitchenSend, in: pos.TicketInput{}, out: pos.Ticket{}},
			{m: "GET", p: "/kitchen-tickets", sum: "Kitchen Display tickets", desc: "Last 12 hours with a dish still to cook or serve; served=true also lists finished ones.", perm: pos.PermKitchenView + ", " + pos.PermKitchenPrepare + " or " + pos.PermKitchenSend, q: qs("station_id:uuid", "served:bool"), out: pos.Ticket{}, wrap: wrapItems},
			{m: "GET", p: "/kitchen-tickets/{id}", sum: "A kitchen ticket", perm: pos.PermKitchenView + ", " + pos.PermKitchenPrepare + " or " + pos.PermKitchenSend, out: pos.Ticket{}},
			{m: "GET", p: "/order-settings", sum: "How each order type is handled", desc: "Whether an order waits to be accepted, its times, the roles that may accept or refuse it, and the reasons.", perm: "any pos.kitchen.* permission", out: pos.OrderSettings{}},
			{m: "PUT", p: "/order-settings", sum: "Change how each order type is handled", desc: "One rule each for dine_in, takeaway and delivery. An empty role list means everyone who holds the permission.", perm: pos.PermKitchenSetup, in: pos.OrderSettingsInput{}, out: pos.OrderSettings{}, st: 200},
			{m: "GET", p: "/order-board", sum: "Open orders, refused dishes and what is sold out", desc: "One call for the till to poll.", perm: pos.PermKitchenView + ", " + pos.PermKitchenPrepare + " or " + pos.PermKitchenSend, out: pos.Board{}},
			{m: "POST", p: "/kitchen-tickets/{id}/decide", sum: "Accept or refuse an order, or some of its dishes", desc: "The order type's rule can narrow this to chosen roles. Refusing needs a reason; food already cooked is written off.", perm: pos.PermKitchenAccept + " or " + pos.PermKitchenReject, in: pos.DecideInput{}, out: pos.Ticket{}, st: 200},
			{m: "POST", p: "/kitchen-lines/recall", sum: "Take dishes one step back", desc: "Until an hour after they were served.", perm: pos.PermKitchenPrepare, in: pos.LinesInput{}, out: pos.KitchenLine{}, wrap: wrapItems, st: 200},
			{m: "POST", p: "/kitchen-lines/seen", sum: "Mark refused dishes as read by the till", perm: pos.PermKitchenSend, in: pos.LinesInput{}, out: struct{}{}, st: 200},
			{m: "POST", p: "/kitchen-lines/lookup", sum: "Kitchen lines by id", desc: "The till takes refused dishes off an open bill with it.", perm: pos.PermKitchenView + ", " + pos.PermKitchenPrepare + " or " + pos.PermKitchenSend, in: pos.LinesInput{}, out: pos.KitchenLine{}, wrap: wrapItems, st: 200},
			{m: "POST", p: "/sold-out", sum: "Mark an item sold out, or put it back", desc: "Returns at 5 the next morning unless stays is true. Dishes made with the item are sold out too.", perm: pos.PermKitchenSoldOut, in: pos.SoldOutInput{}, out: pos.SoldOutInput{}, st: 200},
			{m: "POST", p: "/held-carts/{id}/move", sum: "Move a table's open order to another table", desc: "A table with an open order gets the dishes added to its own. Kitchen tickets follow.", perm: pos.PermKitchenSend, in: pos.MoveTableInput{}, out: pos.HeldCart{}, st: 200},
			{m: "POST", p: "/kitchen-lines/status", sum: "Move dishes along (preparing, ready, served)", desc: "Without pos.kitchen.prepare, only a ready dish can be marked served.", perm: pos.PermKitchenPrepare + " or " + pos.PermKitchenSend, in: pos.LineStatusInput{}, out: pos.KitchenLine{}, wrap: wrapItems, st: 200},
			{m: "POST", p: "/kitchen-lines/{id}/void", sum: "Take back a dish the kitchen already has", desc: "Needs pos.kitchen.void or a supervisor's override token; logged with the reason.", perm: pos.PermKitchenSend + " or " + pos.PermKitchenVoid, in: pos.KitchenVoidInput{}, out: pos.KitchenLine{}, st: 200},
			{m: "GET", p: "/coupons", sum: "Coupons with their uses", desc: "R5 (ADR-0042). A voided receipt gives its use back.", perm: pos.PermCouponManage + " or " + pos.PermSaleCreate, out: pos.Coupon{}, wrap: wrapItems},
			{m: "POST", p: "/coupons", sum: "Add a coupon", perm: pos.PermCouponManage, in: pos.CouponInput{}, out: pos.Coupon{}},
			{m: "PUT", p: "/coupons/{id}", sum: "Change a coupon", perm: pos.PermCouponManage, in: pos.CouponInput{}, out: pos.Coupon{}, st: 200},
			{m: "POST", p: "/promotions/quote", sum: "What the promotions running now give a cart", desc: "One answer line per cart line, in order; the sale works the same quote out again.", perm: pos.PermSaleCreate, in: pos.QuoteInput{}, out: pos.Quote{}, st: 200},
			{m: "POST", p: "/coupons/check", sum: "What a coupon code gives on a bill", desc: "subtotal is the bill before any discount; the sale checks the code again.", perm: pos.PermSaleCreate, in: pos.CouponCheck{}, out: pos.CouponOffer{}, st: 200},
			{m: "POST", p: "/held-carts", sum: "Hold a cart", perm: pos.PermSaleCreate, in: pos.HoldInput{}, optBody: true, out: pos.HeldCart{}},
			{m: "GET", p: "/held-carts", sum: "Held carts of a terminal", perm: pos.PermSaleCreate, q: qs("terminal_id:uuid!"), out: pos.HeldCart{}, wrap: wrapItems},
			{m: "POST", p: "/held-carts/{id}/resume", sum: "Resume a held cart", perm: pos.PermSaleCreate, in: struct{}{}, optBody: true, out: pos.HeldCart{}, st: 200},
			{m: "DELETE", p: "/held-carts/{id}", sum: "Discard a held cart (returns it)", perm: pos.PermSaleCreate, out: pos.HeldCart{}, st: 200},
			{m: "POST", p: "/sync", sum: "Upload offline sales", perm: pos.PermSaleCreate, in: pos.SyncInput{}, optBody: true, out: pos.SyncResult{}, st: 200},
			{m: "GET", p: "/sync/failed", sum: "Offline sales that failed to post", perm: pos.PermShiftClose + " or " + pos.PermShiftView, q: qs("limit"), out: pos.FailedItem{}, wrap: wrapItems},
			{m: "GET", p: "/sync/conflicts", sum: "Offline-sync review queue", perm: pos.PermConflictResolve + " or " + pos.PermShiftView,
				q: append(qs("status", "code", "shift_id:uuid", "terminal_id:uuid"), paging...), out: pos.Conflict{}, wrap: wrapItems},
			{m: "POST", p: "/sync/conflicts/{id}/resolve", sum: "Resolve an offline-sync conflict", desc: "Cost fields of a posted receipt are zero without sales.profit.view.",
				perm: pos.PermConflictResolve, in: pos.ResolveInput{}, optBody: true, out: pos.ResolveResult{}, st: 200},
		}},

		{tag: "mfg", tagDesc: "Recipes, Quick Assembly, unpack, break bulk, mix, repack, costing, lot trace and full manufacturing. Dates in bodies are RFC 3339.", prefix: "/api/v1/mfg", sec: secCompany, ops: []op{
			{m: "POST", p: "/bake-plan", sum: "A day's bake plan", desc: "Each sold item with a recipe up to its par (reorder level) less what is still fresh that day, plus that day's pre-orders; with lines, the quantities given. The recipes' ingredients against stock (X4).", perm: "mfg.assembly.view", in: mfg.BakePlanInput{}, out: mfg.BakePlan{}, st: 200},
			{m: "POST", p: "/bakes", sum: "Bake the plan", desc: "One assembly per item, all in one transaction; each batch's expiry comes from the item's shelf life or the company's default.", perm: "mfg.assembly.create", in: mfg.BakeInput{}, out: mfg.BakeResult{}},
			{m: "POST", p: "/batch-plan", sum: "What a batch takes", desc: "The ingredients of a batch of a formula, each taken by the strength of the lot it would use, against stock, and the by-products expected. Nothing is posted: POST /assemblies with actual_qty makes the batch (X9).", perm: "mfg.assembly.view", in: mfg.BatchPlanInput{}, out: mfg.BatchPlan{}, st: 200},
			{m: "GET", p: "/work-centers", sum: "Work centers", desc: "Machines and work stations by code; capacity_per_day is in minutes, rates are per hour (X8).", perm: "mfg.work_center.view", out: mfg.WorkCenter{}, wrap: wrapItems},
			{m: "GET", p: "/routings", sum: "Routings with their operations", desc: "Of one product when item_id is given (X8).", perm: "mfg.routing.view", q: qs("item_id:uuid"), out: mfg.Routing{}, wrap: wrapItems},
			{m: "GET", p: "/mrp-suggestions", sum: "Open suggestions of the latest MRP run", desc: "What the latest run suggested that is not yet made into orders (X8).", perm: "mfg.mrp.view", out: mfg.OpenSuggestions{}},
			{m: "GET", p: "/boms", sum: "List recipes", perm: "mfg.bom.view", q: append(qs("status", "kind", "item_id:uuid"), paging...), out: httpx.Page[mfg.Bom]{}},
			{m: "GET", p: "/transformations", sum: "List assemblies and other transformations", perm: "mfg.assembly.view",
				q: append(qs("kind", "status", "item_id:uuid", "from:date", "to:date"), paging...), out: httpx.Page[mfg.TransformationSummary]{}},
			{m: "GET", p: "/transformations/{id}", sum: "Get a transformation", perm: "mfg.assembly.view", out: mfg.TransformationDoc{}},
			{m: "POST", p: "/transformations/{id}/cancel", sum: "Cancel a transformation (reversal)", perm: "mfg.assembly.cancel", in: mfg.CancelInput{}, optBody: true, out: mfg.TransformationDoc{}, st: 200},
			{m: "GET", p: "/work-orders", sum: "List work orders", perm: "mfg.work_order.view", q: append(qs("status", "item_id:uuid", "from:date", "to:date"), paging...), out: httpx.Page[mfg.WorkOrderSummary]{}},
			{m: "GET", p: "/subcontract-orders", sum: "List subcontract orders", perm: "mfg.subcontract.view", q: append(qs("status", "vendor_id:uuid", "item_id:uuid"), paging...), out: httpx.Page[mfg.SubcontractOrder]{}},
			{m: "POST", p: "/boms", sum: "Create a recipe", perm: "mfg.bom.create", in: mfg.BomInput{}, out: mfg.Bom{}},
			{m: "GET", p: "/boms/{id}", sum: "Get a recipe", perm: "mfg.bom.view", out: mfg.Bom{}},
			{m: "GET", p: "/items/{id}/bom", sum: "Default recipe of an item", perm: "mfg.bom.view", out: mfg.Bom{}},
			{m: "GET", p: "/items/{id}/costing-card", sum: "Costing card of an item", perm: "mfg.costing.view", out: mfg.CostingCard{}},
			{m: "POST", p: "/assemblies", sum: "Quick Assembly", perm: "mfg.assembly.create", in: mfg.AssembleInput{}, out: mfg.Result{}},
			{m: "POST", p: "/unpacks", sum: "Unpack a kit into its components", perm: "mfg.assembly.create", in: mfg.UnpackInput{}, out: mfg.Result{}},
			{m: "POST", p: "/break-bulks", sum: "Break bulk into graded or sized outputs", perm: "mfg.assembly.create", in: mfg.BreakBulkInput{}, out: mfg.Result{}},
			{m: "POST", p: "/mixes", sum: "Mix several inputs into one output", perm: "mfg.assembly.create", in: mfg.MixInput{}, out: mfg.Result{}},
			{m: "POST", p: "/repacks", sum: "Repack into packs", perm: "mfg.assembly.create", in: mfg.RepackInput{}, out: mfg.Result{}},
			{m: "GET", p: "/lot-cost-breakdown", sum: "Which lots, vendors and charges make up the cost of an item", perm: "mfg.costing.view", q: qs("item_id:uuid!", "lot_id:uuid", "qty:decimal"), out: mfg.CostBreakdown{}},
			{m: "GET", p: "/trace/backward", sum: "Lot trace: what went into a lot", perm: "mfg.assembly.view", q: qs("item_id:uuid!", "lot_id:uuid"), out: []mfg.TraceNode{}},
			{m: "GET", p: "/trace/forward", sum: "Lot trace: what a lot went into (recall)", perm: "mfg.assembly.view", q: qs("item_id:uuid!", "lot_id:uuid"), out: []mfg.TraceNode{}},
			{m: "POST", p: "/work-centers", sum: "Create a work center", perm: "mfg.work_center.create", in: mfg.WorkCenterInput{}, out: common_IDResult{}},
			{m: "PUT", p: "/work-centers/{id}", sum: "Change a work center", desc: "Needs the version read; 409 version_conflict when it changed.", perm: "mfg.work_center.edit", in: mfg.WorkCenterInput{}, out: mfg.WorkCenter{}},
			{m: "POST", p: "/routings", sum: "Create a routing", perm: "mfg.routing.create", in: mfg.RoutingInput{}, out: common_IDResult{}},
			{m: "PUT", p: "/routings/{id}", sum: "Change a routing", desc: "Replaces the operations; the product is fixed. Work orders already made keep their steps. Needs the version read.", perm: "mfg.routing.edit", in: mfg.RoutingInput{}, out: mfg.Routing{}},
			{m: "POST", p: "/work-orders", sum: "Create a work order", perm: "mfg.work_order.create", in: mfg.WorkOrderInput{}, out: mfg.WorkOrder{}},
			{m: "GET", p: "/work-orders/{id}", sum: "Get a work order", perm: "mfg.work_order.view", out: mfg.WorkOrder{}},
			{m: "POST", p: "/work-orders/{id}/release", sum: "Release a work order", perm: "mfg.work_order.release", out: mfg.WorkOrder{}, st: 200},
			{m: "POST", p: "/work-orders/{id}/cancel", sum: "Cancel a work order", perm: "mfg.work_order.cancel", out: mfg.WorkOrder{}, st: 200},
			{m: "POST", p: "/work-orders/{id}/issues", sum: "Issue materials to a work order", perm: "mfg.work_order.post", in: mfg.IssueInput{}, out: mfg.WorkOrder{}},
			{m: "POST", p: "/work-orders/{id}/operations", sum: "Record an operation", perm: "mfg.work_order.edit", in: mfg.OperationInput{}, out: mfg.WorkOrder{}, st: 200},
			{m: "POST", p: "/work-orders/{id}/completions", sum: "Complete (part of) a work order", perm: "mfg.work_order.post", in: mfg.CompleteInput{}, out: mfg.Result{}},
			{m: "POST", p: "/work-orders/{id}/close", sum: "Close a work order: return unused materials, post variances", perm: "mfg.work_order.close", in: mfg.CloseInput{}, optBody: true, out: mfg.WorkOrder{}, st: 200},
			{m: "POST", p: "/mrp-runs", sum: "Run MRP", perm: "mfg.mrp.run", in: mfg.MRPInput{}, out: mfg.MRPResult{}},
			{m: "POST", p: "/subcontract-orders", sum: "Send materials to a subcontractor", perm: "mfg.subcontract.create", in: mfg.SubcontractInput{}, out: mfg.SubcontractOrder{}},
			{m: "POST", p: "/subcontract-orders/{id}/receipts", sum: "Receive goods from a subcontractor; the final receipt settles material left at the vendor", perm: "mfg.subcontract.post", in: mfg.SubcontractReceiveInput{}, out: mfg.SubcontractReceipt{}},
		}},

		{tag: "wms", tagDesc: "Warehouse operations: bins, ASNs, gate, QC, putaway, picking, packing, shipping, kitting, replenishment, counts, transfers. Dates in bodies are RFC 3339 and default to today.", prefix: "/api/v1/wms", sec: secCompany, ops: []op{
			{m: "GET", p: "/asns", sum: "List ASNs", perm: wms.PermASNView, q: wmsList, out: wms.ASNRow{}, wrap: wrapItems},
			{m: "GET", p: "/tasks", sum: "List tasks", perm: wms.PermTaskRead, q: wmsList, out: wms.Task{}, wrap: wrapItems},
			{m: "GET", p: "/shipments", sum: "List shipments", perm: wms.PermShipmentView, q: wmsList, out: wms.ShipmentRow{}, wrap: wrapItems},
			{m: "GET", p: "/counts", sum: "List counts", perm: wms.PermCountView, q: wmsList, out: wms.CountRow{}, wrap: wrapItems},
			{m: "GET", p: "/transfers", sum: "List transfers", perm: wms.PermTransferView, q: wmsList, out: wms.TransferRow{}, wrap: wrapItems},
			{m: "GET", p: "/gate-entries", sum: "Vehicles in the gate register", desc: "status=in: inside now; out: left; empty: both.", perm: wms.PermGateEntryView, q: wmsList, out: wms.GateRow{}, wrap: wrapItems},
			{m: "GET", p: "/counts/{id}", sum: "Get a count with its lines", perm: wms.PermCountView, out: wms.CountDetail{}},
			{m: "GET", p: "/transfers/{id}", sum: "Get a transfer with its lines", perm: wms.PermTransferView, out: wms.TransferDetail{}},
			{m: "GET", p: "/tasks/mine", sum: "My open tasks (handheld)", perm: wms.PermTaskRead, q: qs("warehouse_id:uuid!"), out: wms.TaskView{}, wrap: wrapData},
			{m: "POST", p: "/tasks/{id}/start", sum: "Start a task", perm: wms.PermTaskExecute, out: wms.Task{}, st: 200},
			{m: "POST", p: "/tasks/{id}/confirm", sum: "Confirm a task (scanned bin and item)", perm: wms.PermTaskExecute, in: wms_ConfirmRequest{}, out: wms.Task{}, st: 200},
			{m: "POST", p: "/tasks/{id}/assign", sum: "Assign a task", perm: wms.PermTaskAssign, in: struct {
				UserID uuid.UUID `json:"user_id"`
			}{}},
			{m: "POST", p: "/tasks/{id}/cancel", sum: "Cancel a task", perm: wms.PermTaskCancel},
			{m: "GET", p: "/scan/bin", sum: "Scan a bin label", perm: wms.PermTaskRead, q: qs("warehouse_id:uuid!", "code"), out: wms.BinScan{}},
			{m: "GET", p: "/scan/item", sum: "Scan an item barcode", perm: wms.PermTaskRead, q: qs("warehouse_id:uuid!", "barcode"), out: wms.ItemScan{}},
			{m: "GET", p: "/bins", sum: "Bins of a warehouse", perm: wms.PermBinView, q: qs("warehouse_id:uuid!"), out: wms.Bin{}, wrap: wrapData},
			{m: "POST", p: "/bins", sum: "Create a bin", perm: wms.PermBinCreate, in: wms.BinInput{}, out: wms.Bin{}},
			{m: "PUT", p: "/bins/{id}", sum: "Change a location", desc: "Code, kind, capacity and pick order; level and place are fixed. Needs the version read.", perm: wms.PermBinEdit, in: wms.BinInput{}, out: wms.Bin{}},
			{m: "DELETE", p: "/bins/{id}", sum: "Delete an empty location", desc: "Soft; 409 while it holds stock, has tasks, rules or locations inside, or is a system bin.", perm: wms.PermBinDelete},
			{m: "POST", p: "/bins/freeze", sum: "Freeze or unfreeze bins", perm: wms.PermCountFreeze, in: struct {
				WarehouseID uuid.UUID   `json:"warehouse_id"`
				BinIDs      []uuid.UUID `json:"bin_ids"`
				Frozen      bool        `json:"frozen"`
			}{}},
			{m: "GET", p: "/putaway-rules", sum: "Putaway rules of a warehouse", perm: wms.PermBinView, q: qs("warehouse_id:uuid!"), out: wms.PutawayRuleRow{}, wrap: wrapData},
			{m: "POST", p: "/putaway-rules", sum: "Add a putaway rule", perm: wms.PermPutawayRule, in: wms.PutawayRuleInput{}, out: common_IDResult{}},
			{m: "PUT", p: "/putaway-rules/{id}", sum: "Change a putaway rule", desc: "Needs the version read.", perm: wms.PermPutawayEdit, in: wms.PutawayRuleInput{}, st: 204},
			{m: "DELETE", p: "/putaway-rules/{id}", sum: "Delete a putaway rule", perm: wms.PermPutawayDelete},
			{m: "POST", p: "/asns", sum: "Create an ASN", perm: wms.PermASNCreate, in: wms.ASNInput{}, out: wms.ASN{}},
			{m: "GET", p: "/asns/{id}/receiving-list", sum: "Receiving list of an ASN", perm: wms.PermASNView, out: wms.ReceivingLine{}, wrap: wrapData},
			{m: "POST", p: "/asns/{id}/receipts", sum: "Record a receipt against an ASN", perm: wms.PermASNReceive, in: wms.ReceiptInput{}, out: common_Status{}, st: 200},
			{m: "POST", p: "/gate-entries", sum: "Gate in", perm: wms.PermGateEntry, in: wms.GateInput{}, out: wms.GateEntry{}},
			{m: "POST", p: "/gate-entries/{id}/out", sum: "Gate out", perm: wms.PermGateEntryEdit},
			{m: "POST", p: "/qc-inspections", sum: "Record a QC inspection", perm: wms.PermQCDecide, in: wms.QCInput{}, out: wms.QCResult{}},
			{m: "POST", p: "/putaway-tasks", sum: "Create putaway tasks", perm: wms.PermTaskCreate, in: wms.PutawayInput{}, out: wms.Task{}, wrap: wrapData},
			{m: "POST", p: "/picks", sum: "Create pick tasks (a wave)", perm: wms.PermWaveCreate, in: wms.PickRequest{}, out: wms.PickPlan{}},
			{m: "GET", p: "/waves/{id}/pick-list", sum: "Pick list of a wave", perm: wms.PermWaveView, out: wms.PickStop{}, wrap: wrapData},
			{m: "POST", p: "/waves/{id}/release", sum: "Release a wave", perm: wms.PermWaveRelease},
			{m: "POST", p: "/cross-docks", sum: "Cross-dock from receiving to shipping", perm: wms.PermTaskCreate, in: wms.CrossDockInput{}, out: wms.Task{}},
			{m: "POST", p: "/packages", sum: "Pack a carton", perm: wms.PermPackageCreate, in: wms.PackInput{}, out: wms.Package{}},
			{m: "GET", p: "/packing-slips/{source_id}", sum: "Packing slip of a document", perm: wms.PermPackageView, out: wms.PackingSlip{}},
			{m: "POST", p: "/shipments", sum: "Ship", perm: wms.PermShipmentCreate, in: wms.ShipInput{}, out: wms.Shipment{}},
			{m: "GET", p: "/shipments/{id}", sum: "Get a shipment", perm: wms.PermShipmentView, out: wms.Shipment{}},
			{m: "POST", p: "/shipments/{id}/delivered", sum: "Confirm delivery (proof of delivery)", perm: wms.PermShipmentEdit, in: wms.PODInput{}},
			{m: "POST", p: "/kits", sum: "Create a kitting job and its picks", perm: wms.PermTaskCreate, in: wms.KitInput{}, out: wms_KitResult{}},
			{m: "GET", p: "/kits/{id}", sum: "Get a kitting job", perm: wms.PermTaskRead, out: wms.Kit{}},
			{m: "POST", p: "/kits/{id}/complete", sum: "Complete a kitting job (assembly)", perm: wms.PermKitComplete, in: date, out: wms.Kit{}, st: 200},
			{m: "GET", p: "/replenishment-rules", sum: "Replenishment rules of a warehouse with what the pick bin holds", perm: wms.PermBinView, q: qs("warehouse_id:uuid!"), out: wms.ReplenishRuleRow{}, wrap: wrapData},
			{m: "POST", p: "/replenishment-rules", sum: "Set a replenishment rule", perm: wms.PermBinEdit, in: wms.ReplenishRuleInput{}},
			{m: "PUT", p: "/replenishment-rules/{id}", sum: "Change a replenishment rule", desc: "Needs the version read.", perm: wms.PermBinEdit, in: wms.ReplenishRuleUpdate{}, st: 204},
			{m: "DELETE", p: "/replenishment-rules/{id}", sum: "Delete a replenishment rule", perm: wms.PermBinEdit},
			{m: "POST", p: "/replenishment/run", sum: "Create replenishment tasks", perm: wms.PermTaskCreate, in: struct {
				WarehouseID uuid.UUID `json:"warehouse_id"`
			}{}, out: wms.Task{}, wrap: wrapData, st: 200},
			{m: "POST", p: "/counts", sum: "Create a count", desc: "freeze also needs " + wms.PermCountFreeze + ".", perm: wms.PermCountCreate, in: wms.CountInput{}, out: wms.Count{}},
			{m: "GET", p: "/counts/due", sum: "Counts due by the cycle-count plan", perm: wms.PermCountView, q: qs("as_of:date"), out: wms.CountSummary{}, wrap: wrapData},
			{m: "POST", p: "/counts/{id}/start", sum: "Start a count", perm: wms.PermCountEdit},
			{m: "GET", p: "/counts/{id}/sheet", sum: "Count sheet", perm: wms.PermCountView, out: wms.CountSheetLine{}, wrap: wrapData},
			{m: "POST", p: "/counts/{id}/entries", sum: "Enter a counted quantity", perm: wms.PermCountEdit, in: wms.CountEntry{}, out: common_Status{}, st: 200},
			{m: "POST", p: "/counts/{id}/post", sum: "Post the count variances", perm: wms.PermCountPost, in: date, out: wms.CountPosting{}, st: 200},
			{m: "POST", p: "/counts/{id}/cancel", sum: "Cancel a count", perm: wms.PermCountCancel},
			{m: "POST", p: "/transfers", sum: "Create a warehouse transfer", perm: wms.PermTransferCreate, in: wms.TransferInput{}, out: wms.Transfer{}},
			{m: "POST", p: "/transfers/{id}/ship", sum: "Ship a transfer", perm: wms.PermTransferShip, in: wms.ShipTransferInput{}},
			{m: "POST", p: "/transfers/{id}/receive", sum: "Receive a transfer", perm: wms.PermTransferReceive, in: wms.ReceiveTransferInput{}, out: common_Status{}, st: 200},
			{m: "GET", p: "/dashboard", sum: "Warehouse supervisor dashboard", perm: wms.PermDashboard, q: qs("warehouse_id:uuid!"), out: wms.Dashboard{}},
		}},

		{tag: "hr", tagDesc: "Organisation, shifts, rosters, employees, attendance and leave. Dates in bodies are RFC 3339; in query strings YYYY-MM-DD.", prefix: "/api/v1/hr", sec: secCompany, ops: []op{
			{m: "POST", p: "/departments", sum: "Create a department", perm: hr.PermOrgCreate, in: hr.OrgUnitInput{}, out: common_IDResult{}},
			{m: "PUT", p: "/departments/{id}", sum: "Change a department", desc: "Needs the version read; 409 version_conflict when it changed.", perm: hr.PermOrgEdit, in: hr.OrgUnitInput{}, out: hr.OrgUnit{}},
			{m: "DELETE", p: "/departments/{id}", sum: "Delete a department", desc: "Soft; 409 while it is in use.", perm: hr.PermOrgDelete},
			{m: "POST", p: "/designations", sum: "Create a designation", perm: hr.PermOrgCreate, in: hr.OrgUnitInput{}, out: common_IDResult{}},
			{m: "PUT", p: "/designations/{id}", sum: "Change a designation", desc: "Needs the version read; 409 version_conflict when it changed.", perm: hr.PermOrgEdit, in: hr.OrgUnitInput{}, out: hr.OrgUnit{}},
			{m: "DELETE", p: "/designations/{id}", sum: "Delete a designation", desc: "Soft; 409 while it is in use.", perm: hr.PermOrgDelete},
			{m: "POST", p: "/grades", sum: "Create a grade", perm: hr.PermOrgCreate, in: hr.OrgUnitInput{}, out: common_IDResult{}},
			{m: "PUT", p: "/grades/{id}", sum: "Change a grade", desc: "Needs the version read; 409 version_conflict when it changed.", perm: hr.PermOrgEdit, in: hr.OrgUnitInput{}, out: hr.OrgUnit{}},
			{m: "DELETE", p: "/grades/{id}", sum: "Delete a grade", desc: "Soft; 409 while it is in use.", perm: hr.PermOrgDelete},
			{m: "GET", p: "/departments", sum: "List departments", desc: "cursor = last code of the previous page", perm: hr.PermOrgView, q: paging, out: hr.OrgUnit{}, wrap: wrapItems},
			{m: "GET", p: "/designations", sum: "List designations", perm: hr.PermOrgView, q: paging, out: hr.OrgUnit{}, wrap: wrapItems},
			{m: "GET", p: "/grades", sum: "List grades", perm: hr.PermOrgView, q: paging, out: hr.OrgUnit{}, wrap: wrapItems},
			{m: "GET", p: "/shifts", sum: "List shifts", perm: hr.PermShiftView, q: paging, out: hr.ShiftRow{}, wrap: wrapItems},
			{m: "GET", p: "/holidays", sum: "List holidays (any user of the company)", q: append(qs("from:date", "to:date"), paging...), out: hr.Holiday{}, wrap: wrapItems},
			{m: "POST", p: "/shifts", sum: "Create a shift", perm: hr.PermShiftCreate, in: hr.ShiftInput{}, out: common_IDResult{}},
			{m: "PUT", p: "/shifts/{id}", sum: "Change a shift", desc: "Needs the version read; 409 version_conflict when it changed.", perm: hr.PermShiftEdit, in: hr.ShiftInput{}, out: hr.ShiftRow{}},
			{m: "DELETE", p: "/shifts/{id}", sum: "Delete a shift", desc: "Soft; 409 while it is in use.", perm: hr.PermShiftDelete},
			{m: "POST", p: "/rosters", sum: "Set roster entries", perm: hr.PermRosterEdit, in: struct {
				Entries []hr.RosterEntry `json:"entries"`
			}{}},
			{m: "POST", p: "/rosters/rotation", sum: "Generate a rotating roster", perm: hr.PermRosterEdit, in: hr.RotationInput{}, out: struct {
				Written int `json:"written"`
			}{}, st: 200},
			{m: "POST", p: "/holidays", sum: "Add a holiday", perm: hr.PermHolidayCreate, in: hr.HolidayInput{}, out: common_IDResult{}},
			{m: "PUT", p: "/holidays/{id}", sum: "Change a holiday", desc: "Needs the version read; 409 version_conflict when it changed.", perm: hr.PermHolidayEdit, in: hr.HolidayInput{}, out: hr.Holiday{}},
			{m: "DELETE", p: "/holidays/{id}", sum: "Delete a holiday", desc: "Soft; 409 while it is in use.", perm: hr.PermHolidayDelete},
			{m: "POST", p: "/devices", sum: "Register an attendance device", perm: hr.PermAttendanceEdit, in: struct {
				BranchID uuid.UUID `json:"branch_id"`
				DeviceID string    `json:"device_id"`
				Kind     string    `json:"kind"`
				Name     string    `json:"name"`
			}{}},
			{m: "GET", p: "/employees", sum: "List employees", perm: hr.PermEmployeeView, q: append(qs("search"), paging...), out: hr.Employee{}, wrap: wrapItems},
			{m: "POST", p: "/employees", sum: "Create an employee", perm: hr.PermEmployeeCreate, in: hr.EmployeeInput{}, out: hr.Employee{}},
			{m: "GET", p: "/employees/{id}", sum: "Get an employee (also open to the employee themselves)", out: hr.Employee{}},
			{m: "PUT", p: "/employees/{id}", sum: "Update an employee", perm: hr.PermEmployeeEdit, in: hr.EmployeeInput{}, out: hr.Employee{}},
			{m: "DELETE", p: "/employees/{id}", sum: "Delete an employee", perm: hr.PermEmployeeDelete},
			{m: "POST", p: "/employees/{id}/exit", sum: "Set the exit date", perm: hr.PermEmployeeEdit, in: struct {
				ExitDate time.Time `json:"exit_date"`
			}{}},
			{m: "POST", p: "/attendance/punches", sum: "Punch in or out (self-service)", in: hr.PunchInput{}, out: hr.PunchResult{}},
			{m: "POST", p: "/attendance/import", sum: "Import biometric punches", perm: hr.PermAttendanceCreate, in: struct {
				DeviceID string            `json:"device_id"`
				Rows     []hr.BiometricRow `json:"rows"`
			}{}, out: hr.ImportResult{}, st: 200},
			{m: "GET", p: "/attendance/punches/pending", sum: "Punches awaiting review, oldest first", perm: hr.PermAttendanceApprove, q: paging, out: hr.PendingPunch{}, wrap: wrapItems},
			{m: "POST", p: "/attendance/punches/{id}/review", sum: "Approve or reject a flagged punch", perm: hr.PermAttendanceApprove, in: struct {
				Approve bool   `json:"approve"`
				Comment string `json:"comment"`
			}{}},
			{m: "POST", p: "/attendance/compute", sum: "Compute attendance days for a range", perm: hr.PermAttendanceEdit, in: struct {
				From        time.Time   `json:"from"`
				To          time.Time   `json:"to"`
				EmployeeIDs []uuid.UUID `json:"employee_ids"`
			}{}, out: struct {
				Days int `json:"days"`
			}{}, st: 200},
			{m: "GET", p: "/attendance/days", sum: "Attendance days (own days for any user)", q: append(qs("from:date!", "to:date!", "employee_id:uuid"), paging...), out: hr.AttendanceDay{}, wrap: wrapItems},
			{m: "POST", p: "/attendance/override", sum: "Override an attendance day", perm: hr.PermAttendanceManual, in: hr.DayOverride{}},
			{m: "GET", p: "/leave/types", sum: "List leave types (any user of the company)", q: append(qs("include_inactive:bool"), paging...), out: hr.LeaveType{}, wrap: wrapItems},
			{m: "GET", p: "/leave/requests", sum: "List leave requests, newest first (own with employee_id for any user)",
				desc: "Without hr.leave_request.view the caller must pass their own employee_id.",
				q:    append(qs("status", "employee_id:uuid", "from:date", "to:date"), paging...), out: hr.LeaveRequestRow{}, wrap: wrapItems},
			{m: "POST", p: "/leave/types", sum: "Create a leave type", perm: hr.PermLeaveTypeCreate, in: hr.LeaveTypeInput{}, out: common_IDResult{}},
			{m: "PUT", p: "/leave/types/{id}", sum: "Change a leave type", desc: "Needs the version read; 409 version_conflict when it changed.", perm: hr.PermLeaveTypeEdit, in: hr.LeaveTypeInput{}, out: hr.LeaveType{}},
			{m: "DELETE", p: "/leave/types/{id}", sum: "Delete a leave type", desc: "Soft; 409 while it is in use.", perm: hr.PermLeaveTypeDelete},
			{m: "POST", p: "/leave/accrue", sum: "Accrue leave for a month", perm: hr.PermLeaveTypeEdit, in: struct {
				Month time.Time `json:"month"`
			}{}, out: struct {
				Balances int `json:"balances"`
			}{}, st: 200},
			{m: "POST", p: "/leave/year-end", sum: "Leave year end (carry forward, lapse)", perm: hr.PermLeaveTypeEdit, in: struct {
				Year int `json:"year"`
			}{}},
			{m: "GET", p: "/leave/balances", sum: "Leave balances of an employee (own for any user)", q: qs("employee_id:uuid", "year:int!"), out: hr.LeaveBalance{}, wrap: wrapItems},
			{m: "POST", p: "/leave/requests", sum: "Request leave (self-service)", in: hr.LeaveRequestInput{}, out: hr.LeaveRequest{}},
			{m: "POST", p: "/leave/requests/{id}/approve", sum: "Approve a leave request", perm: hr.PermLeaveApprove},
			{m: "POST", p: "/leave/requests/{id}/reject", sum: "Reject a leave request", perm: hr.PermLeaveApprove},
			{m: "POST", p: "/leave/requests/{id}/cancel", sum: "Cancel a leave request (own or with permission)"},
		}},

		{tag: "payroll", tagDesc: "Salary components, structures, salaries, tax slabs, run inputs, loans, payroll runs and payslips. Responses are not cacheable.", prefix: "/api/v1/payroll", sec: secCompany, ops: []op{
			{m: "POST", p: "/components", sum: "Create a salary component", perm: payroll.PermComponentCreate, in: payroll.ComponentInput{}, out: common_IDResult{}},
			{m: "PUT", p: "/components/{id}", sum: "Change a salary component", desc: "Code, kind and calculation are fixed. Needs the version read.", perm: payroll.PermComponentEdit, in: payroll.ComponentUpdate{}, out: payroll.ComponentInfo{}},
			{m: "POST", p: "/formulas/check", sum: "Check a component formula", perm: payroll.PermComponentCreate, in: struct {
				Formula string `json:"formula"`
			}{}, out: struct {
				Valid     bool     `json:"valid"`
				Error     string   `json:"error,omitempty"`
				Variables []string `json:"variables,omitempty"`
			}{}, st: 200},
			{m: "POST", p: "/structures", sum: "Create a salary structure", perm: payroll.PermStructureCreate, in: payroll.StructureInput{}, out: common_IDResult{}},
			{m: "POST", p: "/pay-groups", sum: "Create a pay group", perm: payroll.PermStructureCreate, in: payroll.PayGroupInput{}, out: common_IDResult{}},
			{m: "PUT", p: "/pay-groups/{id}", sum: "Change a pay group", desc: "Needs the version read; 409 version_conflict when it changed.", perm: payroll.PermStructureEdit, in: payroll.PayGroupInput{}, out: payroll.PayGroup{}},
			{m: "GET", p: "/components", sum: "List salary components", perm: payroll.PermComponentView, q: paging, out: payroll.ComponentInfo{}, wrap: wrapItems},
			{m: "GET", p: "/structures", sum: "List salary structures with their lines", perm: payroll.PermStructureView, q: paging, out: payroll.StructureInfo{}, wrap: wrapItems},
			{m: "GET", p: "/pay-groups", sum: "List pay groups", perm: payroll.PermStructureView, q: paging, out: payroll.PayGroup{}, wrap: wrapItems},
			{m: "POST", p: "/salary-revisions", sum: "Propose a salary revision (applied only when someone else approves it)", perm: payroll.PermSalaryCreate,
				in: payroll.SalaryInput{}, out: payroll.SalaryRevision{}},
			{m: "GET", p: "/salary-revisions", sum: "List salary revisions, newest first (payroll.salary.view or payroll.salary.approve)",
				desc: "For payroll staff (payroll.salary.view) and approvers (payroll.salary.approve).",
				q:    append(qs("status", "employee_id:uuid"), paging...), out: payroll.SalaryRevision{}, wrap: wrapItems},
			{m: "POST", p: "/salary-revisions/{id}/approve", sum: "Approve a salary revision (not your own proposal, not your own salary)", perm: payroll.PermSalaryApprove,
				in: common_Comment{}, optBody: true, out: payroll.SalaryRevision{}, st: 200},
			{m: "POST", p: "/salary-revisions/{id}/reject", sum: "Reject a salary revision", perm: payroll.PermSalaryApprove,
				in: common_Comment{}, optBody: true, out: payroll.SalaryRevision{}, st: 200},
			{m: "GET", p: "/employees/{id}/salaries", sum: "Salary history of an employee, latest first (also the employee's own)",
				desc: "payroll.salary.view, or the employee's own.", q: paging, out: payroll.SalaryRecord{}, wrap: wrapItems},
			{m: "POST", p: "/salaries", sum: "Set an employee's first salary (later changes go through /salary-revisions)", desc: "The response is {\"arrears\": \"0\"}.", perm: payroll.PermSalaryCreate, in: payroll.SalaryInput{}, out: struct {
				Arrears decimal.Decimal `json:"arrears"`
			}{}, st: 200},
			{m: "PUT", p: "/tax-slabs", sum: "Set income tax slabs for a tax year", perm: payroll.PermTaxSlabEdit, in: struct {
				Country string            `json:"country"`
				TaxYear int               `json:"tax_year"`
				Slabs   []payroll.SlabRow `json:"slabs"`
			}{}},
			{m: "GET", p: "/tax-slabs", sum: "Income tax slabs of a country and tax year, lowest first", perm: payroll.PermStructureView, q: qs("country", "tax_year:int"), out: payroll.SlabRow{}, wrap: wrapItems},
			{m: "POST", p: "/piece-work", sum: "Record piece work", perm: payroll.PermRunEdit, in: payroll.PieceWorkInput{}, out: common_IDResult{}},
			{m: "POST", p: "/inputs", sum: "Add a run input (overtime, bonus, deduction)", perm: payroll.PermRunEdit, in: payroll.InputEntry{}},
			{m: "POST", p: "/leave-encashments", sum: "Encash leave", perm: payroll.PermRunEdit, in: struct {
				EmployeeID  uuid.UUID       `json:"employee_id"`
				LeaveTypeID uuid.UUID       `json:"leave_type_id"`
				Year        int             `json:"year"`
				Days        decimal.Decimal `json:"days"`
				PayDate     time.Time       `json:"pay_date"`
			}{}},
			{m: "POST", p: "/loans", sum: "Disburse an employee loan or advance", perm: payroll.PermLoanCreate, in: payroll.LoanInput{}, out: payroll.Loan{}},
			{m: "GET", p: "/loans", sum: "List loans, newest first (own with employee_id for any user)",
				desc: "payroll.loan.view lists every loan; an employee lists their own with employee_id.",
				q:    append(qs("status", "employee_id:uuid"), paging...), out: payroll.LoanRow{}, wrap: wrapItems},
			{m: "GET", p: "/loans/{id}", sum: "Get an employee loan (also the employee's own)", out: payroll.Loan{}},
			{m: "POST", p: "/loan-installments/{id}/skip", sum: "Skip a loan installment", perm: payroll.PermLoanEdit},
			{m: "GET", p: "/runs", sum: "List payroll runs", perm: payroll.PermRunView, q: paging, out: payroll.Run{}, wrap: wrapItems},
			{m: "POST", p: "/runs", sum: "Create a payroll run", perm: payroll.PermRunCreate, in: payroll.RunInput{}, out: payroll.Run{}},
			{m: "POST", p: "/final-settlements", sum: "Create a final settlement run", perm: payroll.PermRunCreate, in: payroll.FinalInput{}, out: payroll.Run{}},
			{m: "GET", p: "/runs/{id}", sum: "Get a payroll run", perm: payroll.PermRunView, out: payroll.Run{}},
			{m: "GET", p: "/runs/{id}/summary", sum: "Run totals by department and component, with headcount", perm: payroll.PermRunView, out: payroll.RunSummary{}},
			{m: "POST", p: "/runs/{id}/compute", sum: "Compute a run", perm: payroll.PermRunCompute, out: payroll.Run{}, st: 200},
			{m: "POST", p: "/runs/{id}/unlock", sum: "Unlock a computed run", perm: payroll.PermRunCompute},
			{m: "POST", p: "/runs/{id}/approve", sum: "Approve a run", perm: payroll.PermRunApprove},
			{m: "POST", p: "/runs/{id}/post", sum: "Post a run to the ledger", perm: payroll.PermRunPost, out: payroll.Run{}, st: 200},
			{m: "POST", p: "/runs/{id}/pay", sum: "Pay a run", perm: payroll.PermRunPay, in: struct {
				Method string    `json:"method"`
				Date   time.Time `json:"date"`
			}{}, out: payroll.Run{}, st: 200},
			{m: "POST", p: "/runs/{id}/reverse", sum: "Reverse a posted run", perm: payroll.PermRunCancel, in: date, out: payroll.Run{}, st: 200},
			{m: "GET", p: "/runs/{id}/payslips", sum: "Payslips of a run", perm: payroll.PermPayslipView, q: paging, out: payroll.Payslip{}, wrap: wrapItems},
			{m: "GET", p: "/runs/{id}/bank-file", sum: "Salary transfer file (CSV)", perm: payroll.PermRunExport, outCT: "text/csv"},
			{m: "GET", p: "/payslips/{id}", sum: "Get a payslip (also the employee's own)", out: payroll.Payslip{}},
		}},

		{tag: "templates", tagDesc: "Print templates, printing (HTML, PDF, ESC/POS), sharing and labels.", prefix: "/api/v1", sec: secCompany, ops: []op{
			{m: "GET", p: "/print-templates", sum: "List print templates", desc: "cursor is the id of the last template of the previous page (not an opaque cursor).",
				perm: templates.PermTemplateView, q: qs("doc_type", "paper", "branch_id:uuid", "cursor:uuid", "limit"), out: templates.TemplateSummary{}, wrap: wrapItems},
			{m: "POST", p: "/print-templates", sum: "Create a print template", perm: templates.PermTemplateCreate, in: templates.TemplateInput{}, out: templates.PrintTemplate{}},
			{m: "GET", p: "/print-templates/builtin", sum: "The built-in template of a document type and paper", perm: templates.PermTemplateView, q: qs("doc_type", "paper"), out: templates_Builtin{}},
			{m: "POST", p: "/print-templates/preview", sum: "Preview an unsaved template", perm: templates.PermTemplateView, in: templates.PreviewInput{}, outCT: "text/html", st: 200},
			{m: "GET", p: "/print-templates/{id}", sum: "Get a print template", perm: templates.PermTemplateView, out: templates.PrintTemplate{}},
			{m: "PATCH", p: "/print-templates/{id}", sum: "Change a print template (send version)", perm: templates.PermTemplateEdit, in: templates.TemplatePatch{}, out: templates.PrintTemplate{}},
			{m: "DELETE", p: "/print-templates/{id}", sum: "Delete a print template", perm: templates.PermTemplateDelete, q: qs("version:int!")},
			{m: "GET", p: "/print-templates/{id}/versions", sum: "Versions of a print template", perm: templates.PermTemplateView, out: templates.TemplateVersion{}, wrap: wrapItems},
			{m: "POST", p: "/print-templates/{id}/restore", sum: "Restore an earlier version", perm: templates.PermTemplateEdit, in: struct {
				Version     int `json:"version"`
				FromVersion int `json:"from_version"`
			}{}, out: templates.PrintTemplate{}, st: 200},
			{m: "POST", p: "/print-templates/{id}/preview", sum: "Preview a saved template", perm: templates.PermTemplateView, in: templates.PreviewInput{}, optBody: true, outCT: "text/html", st: 200},
			{m: "GET", p: "/print-data/doc-types", sum: "Printable document types, papers, locales, helpers and partials", perm: templates.PermTemplateView, out: templates_DocTypes{}},
			{m: "GET", p: "/print-data/{doc_type}/schema", sum: "Fields and sample data of a document type", perm: templates.PermTemplateView, q: qs("locale"), out: templates_DataSchema{}},
			{m: "POST", p: "/print", sum: "Print a document as HTML, PDF or ESC/POS", desc: "The permission depends on the document type.",
				in: templates_PrintRequest{}, outCT: "text/html,application/pdf,application/octet-stream", st: 200},
			{m: "POST", p: "/print/share", sum: "Share a document by WhatsApp link or e-mail", desc: "The permission depends on the document type.",
				in: templates_ShareRequest{}, out: templates_ShareResult{}, st: 200},
			{m: "POST", p: "/labels/print", sum: "Print item labels", perm: templates.PermLabelPrint, in: templates_LabelsRequest{}, outCT: "text/html,application/pdf", st: 200},
		}},

		{tag: "reports", tagDesc: "List reports (JSON pages with totals, or CSV with format=csv and reports.export), the owner dashboard, Item Story, sales heatmap and scheduled reports. " +
			"Date ranges take range (a name) or from/to (YYYY-MM-DD).", prefix: "/api/v1/reports", sec: secCompany, ops: []op{
			{m: "GET", p: "/catalog", sum: "The list reports the caller may run (a bare array)", out: []reports.ReportInfo{}},
			{m: "GET", p: "/dashboards/owner", sum: "Owner dashboard", perm: reports.PermExec, q: dateRange, out: reports.OwnerDashboard{}},
			{m: "GET", p: "/items/{id}/story", sum: "Item Story: how an item was bought, made, sold and what is left", perm: reports.PermInventory,
				q: qs("lot_id:uuid", "from:date", "to:date"), out: reports.ItemStory{}},
			{m: "GET", p: "/stock", sum: "Stock on hand (report stock.on_hand)", perm: reports.PermInventory,
				q: listReport("q", "warehouse_id:uuid", "category_id:uuid", "below_reorder:bool", "show_zero:bool"), out: reports.Page[reports.StockRow]{}, outCT: "text/csv"},
			{m: "GET", p: "/stock/valuation", sum: "Stock valuation (report stock.valuation)", perm: reports.PermInventory,
				q: listReport("as_of:date", "q", "warehouse_id:uuid", "category_id:uuid", "show_zero:bool"), out: reports.Page[reports.ValuationRow]{}, outCT: "text/csv"},
			{m: "GET", p: "/stock/movement", sum: "Stock movement summary (report stock.movement)", perm: reports.PermInventory,
				q: listReport(append(dateRange, "q", "warehouse_id:uuid", "category_id:uuid")...), out: reports.Page[reports.MovementRow]{}, outCT: "text/csv"},
			{m: "GET", p: "/stock/expiry", sum: "Expiry (report stock.expiry)", perm: reports.PermInventory,
				q: listReport("as_of:date", "warehouse_id:uuid", "include_expired:bool"), out: reports.Page[reports.ExpiryRow]{}, outCT: "text/csv"},
			{m: "GET", p: "/stock/slow", sum: "Slow and dead stock (report stock.slow)", perm: reports.PermInventory,
				q: listReport("as_of:date", "warehouse_id:uuid", "category_id:uuid"), out: reports.Page[reports.SlowRow]{}, outCT: "text/csv"},
			{m: "GET", p: "/stock/reorder", sum: "Reorder suggestions (report stock.reorder)", perm: reports.PermInventory,
				q: listReport("category_id:uuid", "vendor_id:uuid"), out: reports.Page[reports.ReorderRow]{}, outCT: "text/csv"},
			{m: "GET", p: "/purchases/by-vendor", sum: "Purchases by vendor (report purchases.by_vendor)", perm: reports.PermPurchase,
				q: listReport(append(dateRange, "vendor_id:uuid", "item_id:uuid", "category_id:uuid")...), out: reports.Page[reports.VendorPurchaseRow]{}, outCT: "text/csv"},
			{m: "GET", p: "/purchases/by-item", sum: "Purchases by item (report purchases.by_item)", perm: reports.PermPurchase,
				q: listReport(append(dateRange, "vendor_id:uuid", "item_id:uuid", "category_id:uuid")...), out: reports.Page[reports.ItemPurchaseRow]{}, outCT: "text/csv"},
			{m: "GET", p: "/purchases/price-history", sum: "Purchase price history (report purchases.price_history)", perm: reports.PermPurchase,
				q: listReport("from:date", "to:date", "item_id:uuid", "vendor_id:uuid"), out: reports.Page[reports.PriceRow]{}, outCT: "text/csv"},
			{m: "GET", p: "/sales/by/{dimension}", sum: "Sales by a dimension (report sales.by_<dimension>)",
				desc: "dimension is day, item, category, customer, salesperson, branch or payment-method.", perm: reports.PermSales,
				q: listReport(salesFilters...), out: reports.Page[reports.SalesRow]{}, outCT: "text/csv"},
			{m: "GET", p: "/sales/heatmap", sum: "Sales by weekday and hour", perm: reports.PermSales, q: salesFilters, out: reports.Heatmap{}},
			{m: "GET", p: "/run/{report}", sum: "Run any catalog report by id", desc: "Filters are the report's own; the row type depends on the report (see /reports/catalog).",
				perm: "the report's permission", q: listReport(), out: reports_AnyPage{}, outCT: "text/csv"},
			{m: "GET", p: "/schedules", sum: "Report schedules", perm: reports.PermSchedule, q: paging, out: reports.Page[reports.Schedule]{}},
			{m: "POST", p: "/schedules", sum: "Schedule a report (cron, time zone, e-mail recipients)", perm: reports.PermSchedule, in: reports.ScheduleInput{}, out: reports.Schedule{}},
			{m: "GET", p: "/schedules/{id}", sum: "Get a report schedule", perm: reports.PermSchedule, out: reports.Schedule{}},
			{m: "PUT", p: "/schedules/{id}", sum: "Change a report schedule (send version)", perm: reports.PermSchedule, in: reports.ScheduleInput{}, out: reports.Schedule{}},
			{m: "DELETE", p: "/schedules/{id}", sum: "Delete a report schedule", perm: reports.PermSchedule},
			{m: "GET", p: "/schedules/{id}/runs", sum: "Runs of a schedule, newest first", perm: reports.PermSchedule, q: paging, out: reports.Page[reports.Run]{}},
			{m: "GET", p: "/runs/{id}/output", sum: "Download the CSV a scheduled run produced", desc: "409 run_not_done while the run has no output.",
				perm: reports.PermSchedule, outCT: "text/csv", st: 200},
		}},
		{tag: "reports", prefix: "/api/v1/dashboards", sec: secCompany, ops: []op{
			{m: "GET", p: "/owner", sum: "Owner dashboard (the path the web app calls; same as /reports/dashboards/owner)", perm: reports.PermExec, q: dateRange, out: reports.OwnerDashboard{}},
		}},
	}, allMoreRouteGroups()...)
}

// Query parameters shared by the report routes.
var (
	dateRange    = qs("range:today|yesterday|last_7_days|last_30_days|this_month|last_month|this_year", "from:date", "to:date")
	salesFilters = append(append([]string{}, dateRange...), "branch_id:uuid", "category_id:uuid", "customer_id:uuid", "item_id:uuid")
)

// listReport is the query of a catalog list report: its filters, then format and paging.
func listReport(filters ...string) []string {
	return append(append(append([]string{}, filters...), "format:json|csv"), paging...)
}

func date2() any {
	return struct {
		Date string `json:"date"`
	}{}
}

// pendingModules have HTTP routes that are not mounted yet; their routes are not in the document.
var pendingModules = []string{}
