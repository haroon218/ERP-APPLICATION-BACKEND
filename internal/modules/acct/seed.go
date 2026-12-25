package acct

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/ids"
)

// Account role names. Posting code refers to roles; each company maps a role to an account
// (acct.account_roles), optionally overridden per item category. See docs/11-accounting.md.
const (
	RoleCash               = "cash"
	RoleBank               = "bank"
	RoleCardClearing       = "card_clearing"
	RoleAR                 = "ar"
	RoleLoansReceivable    = "loans_receivable"
	RoleVendorAdvances     = "vendor_advances"
	RoleInventory          = "inventory"
	RoleAP                 = "ap"
	RoleGRNI               = "grni"
	RoleCustomerAdvances   = "customer_advances"
	RoleWagesPayable       = "wages_payable"
	RoleTaxPayable         = "tax_payable"
	RoleOpeningEquity      = "opening_equity"
	RoleRetainedEarnings   = "retained_earnings"
	RoleSales              = "sales"
	RoleSalesReturns       = "sales_returns"
	RoleSalesDiscount      = "sales_discount"
	RoleLateFeeIncome      = "late_fee_income"
	RoleInventoryGain      = "inventory_gain"
	RoleCOGS               = "cogs"
	RoleLossDamage         = "loss_damage"
	RoleLossExpiry         = "loss_expiry"
	RoleLossWaste          = "loss_waste"
	RoleLossUnpack         = "loss_unpack"
	RoleWeightVariance     = "weight_variance"
	RoleLossShrinkage      = "loss_shrinkage"
	RoleFreightExpense     = "freight_expense"
	RoleBadDebt            = "bad_debt"
	RoleCashOverShort      = "cash_over_short"
	RoleRounding           = "rounding"
	RoleSalaryExpense      = "salary_expense"
	RoleSalaryPayable      = "salary_payable"
	RolePayrollTaxPayable  = "payroll_tax_payable"
	RoleSocialSecPayable   = "social_security_payable"
	RoleProvidentPayable   = "provident_fund_payable"
	RoleStaffAdvances      = "staff_advances"
	RoleEmployerContribExp = "employer_contribution_expense"
	RoleWIP                = "wip"
	RolePurchaseVariance   = "purchase_price_variance"
	RoleProductionVariance = "production_variance"
	// RoleOverheadAbsorbed is credited with machine and overhead costs that routings charge to work
	// orders. It sits in COGS with a credit balance, so absorbed overhead offsets the real expenses.
	RoleOverheadAbsorbed = "overhead_absorbed"
	// RoleStoredValue holds what the shop owes for gift cards, store-credit vouchers and loyalty
	// points (docs/04 §17.1: gift_card_liability and loyalty_liability are this role).
	RoleStoredValue = "stored_value_liability"
	// RolePOSClearing carries POS amounts between the moment they happen and the document that
	// settles them: the revenue of a shift summarised at close (posting mode shift_close) and the
	// credit of a return used in an exchange (ADR-0020). It is zero once the shift is closed.
	RolePOSClearing = "pos_clearing"
	// RoleLoyaltyExpense is the cost of the loyalty points customers earn.
	RoleLoyaltyExpense = "loyalty_expense"
	// RoleRiderCash is cash on delivery that riders have collected (or will collect) and not yet handed
	// in at a till (R3, ADR-0040).
	RoleRiderCash = "rider_cash"
	// Projects (X11, ADR-0056): what a project earns and costs, the cut both sides hold back until the
	// work is accepted (retention), and the contra account that takes timesheet labour out of the
	// salary expense so it is not counted twice.
	RoleProjectRevenue      = "project_revenue"
	RoleProjectMaterial     = "project_material"
	RoleProjectSubcontract  = "project_subcontract"
	RoleProjectLabor        = "project_labor"
	RoleProjectOther        = "project_other"
	RoleLaborApplied        = "labor_applied"
	RoleRetentionPayable    = "retention_payable"
	RoleRetentionReceivable = "retention_receivable"
	// Fixed assets: what they cost, the value they have lost so far, the depreciation of the month and
	// the difference between the book value and the money received when one is sold or scrapped.
	RoleFixedAssets         = "fixed_assets"
	RoleAccumDepreciation   = "accum_depreciation"
	RoleDepreciationExpense = "depreciation_expense"
	RoleAssetGain           = "asset_disposal_gain"
	RoleAssetLoss           = "asset_disposal_loss"
)

type seedAccount struct {
	code, name, typ, subtype, role string
	control                        bool
}

// defaultChart is the retail chart of accounts from docs/11-accounting.md.
var defaultChart = []seedAccount{
	{"1100", "Cash in Hand", "asset", "cash", RoleCash, false},
	{"1110", "Petty Cash", "asset", "cash", "", false},
	{"1200", "Bank Account", "asset", "bank", RoleBank, false},
	{"1210", "Card and Wallet Clearing", "asset", "bank", RoleCardClearing, false},
	{"1240", "POS Sales Clearing", "asset", "other", RolePOSClearing, false},
	{"1250", "Cash with Riders", "asset", "cash", RoleRiderCash, false},
	{"1300", "Accounts Receivable", "asset", "receivable", RoleAR, true},
	{"1310", "Loans Receivable", "asset", "receivable", RoleLoansReceivable, true},
	{"1320", "Vendor Advances", "asset", "other", RoleVendorAdvances, false},
	{"1330", "Staff Advances", "asset", "other", RoleStaffAdvances, false},
	{"1340", "Retention Receivable", "asset", "other", RoleRetentionReceivable, false},
	{"1400", "Inventory", "asset", "inventory", RoleInventory, false},
	{"1410", "Work in Progress", "asset", "inventory", RoleWIP, false},
	{"1450", "Input Tax Receivable", "asset", "other", "tax_receivable", false},
	{"1500", "Fixed Assets", "asset", "fixed", RoleFixedAssets, false},
	{"1510", "Accumulated Depreciation", "asset", "fixed", RoleAccumDepreciation, false},
	{"2100", "Accounts Payable", "liability", "payable", RoleAP, true},
	{"2110", "Goods Received Not Invoiced", "liability", "other", RoleGRNI, false},
	{"2120", "Customer Advances", "liability", "other", RoleCustomerAdvances, false},
	{"2130", "Landed Cost Clearing", "liability", "other", "landed_cost_clearing", false},
	{"2150", "Retention Payable", "liability", "other", RoleRetentionPayable, false},
	{"2200", "Wages Payable", "liability", "other", RoleWagesPayable, false},
	{"2210", "Salary Payable", "liability", "other", RoleSalaryPayable, false},
	{"2220", "Payroll Tax Payable", "liability", "other", RolePayrollTaxPayable, false},
	{"2230", "Social Security (EOBI) Payable", "liability", "other", RoleSocialSecPayable, false},
	{"2240", "Provident Fund Payable", "liability", "other", RoleProvidentPayable, false},
	{"2250", "Commission Payable", "liability", "other", "commission_payable", false},
	{"2300", "Sales Tax Payable", "liability", "tax", RoleTaxPayable, false},
	{"2310", "Withholding Tax Payable", "liability", "tax", "wht_payable", false},
	{"2400", "Gift Cards and Store Credit", "liability", "other", RoleStoredValue, false},
	{"3100", "Owner's Capital", "equity", "capital", "", false},
	{"3200", "Opening Balance Equity", "equity", "capital", RoleOpeningEquity, false},
	{"3300", "Retained Earnings", "equity", "retained", RoleRetainedEarnings, false},
	{"4100", "Sales", "income", "revenue", RoleSales, false},
	{"4110", "Sales Returns", "income", "revenue_contra", RoleSalesReturns, false},
	{"4120", "Sales Discounts", "income", "revenue_contra", RoleSalesDiscount, false},
	{"4150", "Project Revenue", "income", "revenue", RoleProjectRevenue, false},
	{"4200", "Late Fee Income", "income", "other_income", RoleLateFeeIncome, false},
	{"4210", "Inventory Gain", "income", "other_income", RoleInventoryGain, false},
	{"4300", "Exchange Gain", "income", "other_income", "fx_gain", false},
	{"4310", "Gain on Asset Disposal", "income", "other_income", RoleAssetGain, false},
	{"5100", "Cost of Goods Sold", "expense", "cogs", RoleCOGS, false},
	{"5110", "Purchase Price Variance", "expense", "cogs", RolePurchaseVariance, false},
	{"5120", "Production Variance", "expense", "cogs", RoleProductionVariance, false},
	{"5130", "Overhead Absorbed", "expense", "cogs", RoleOverheadAbsorbed, false},
	{"5200", "Loss – Damage", "expense", "inventory_loss", RoleLossDamage, false},
	{"5210", "Loss – Expiry", "expense", "inventory_loss", RoleLossExpiry, false},
	{"5220", "Loss – Waste", "expense", "inventory_loss", RoleLossWaste, false},
	{"5230", "Loss on Unpack", "expense", "inventory_loss", RoleLossUnpack, false},
	{"5240", "Weight Variance", "expense", "inventory_loss", RoleWeightVariance, false},
	{"5250", "Loss – Theft and Shrinkage", "expense", "inventory_loss", RoleLossShrinkage, false},
	{"5300", "Project Materials", "expense", "cogs", RoleProjectMaterial, false},
	{"5310", "Project Subcontractors", "expense", "cogs", RoleProjectSubcontract, false},
	{"5320", "Project Labour", "expense", "cogs", RoleProjectLabor, false},
	{"5330", "Project Other Costs", "expense", "cogs", RoleProjectOther, false},
	{"6100", "Salaries and Wages", "expense", "operating", RoleSalaryExpense, false},
	{"6105", "Labour Charged to Projects", "expense", "operating", RoleLaborApplied, false},
	{"6110", "Employer Contributions", "expense", "operating", RoleEmployerContribExp, false},
	{"6120", "Sales Commission", "expense", "operating", "commission_expense", false},
	{"6200", "Rent", "expense", "operating", "", false},
	{"6210", "Utilities", "expense", "operating", "", false},
	{"6220", "Freight and Delivery", "expense", "operating", RoleFreightExpense, false},
	{"6300", "Bad Debts", "expense", "operating", RoleBadDebt, false},
	{"6310", "Cash Over/Short", "expense", "operating", RoleCashOverShort, false},
	{"6320", "Rounding", "expense", "operating", RoleRounding, false},
	{"6330", "Depreciation", "expense", "operating", RoleDepreciationExpense, false},
	{"6335", "Loss on Asset Disposal", "expense", "operating", RoleAssetLoss, false},
	{"6340", "Exchange Loss", "expense", "operating", "fx_loss", false},
	{"6350", "Bank Charges", "expense", "operating", "bank_charges", false},
	{"6390", "Loyalty Points Expense", "expense", "operating", RoleLoyaltyExpense, false},
	{"6900", "Miscellaneous Expense", "expense", "operating", "", false},
}

// SeedCompany creates the default chart of accounts and role mapping for a new company.
// It is idempotent and also runs on existing companies at start (ADR-0033): a missing account is
// added; an existing one keeps its name, and a role is mapped to it only when it is unmapped and the
// account has the expected type.
func SeedCompany(ctx context.Context, tx pgx.Tx, tenantID, companyID uuid.UUID) error {
	for _, a := range defaultChart {
		var accountID uuid.UUID
		err := tx.QueryRow(ctx, `
			INSERT INTO acct.accounts (id, tenant_id, company_id, code, name, type, subtype, is_control)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			ON CONFLICT (tenant_id, company_id, code) DO UPDATE SET name = acct.accounts.name
			RETURNING id`,
			ids.New(), tenantID, companyID, a.code, a.name, a.typ, a.subtype, a.control).Scan(&accountID)
		if err != nil {
			return err
		}
		if a.role == "" {
			continue
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO acct.account_roles (id, tenant_id, company_id, role, account_id)
			SELECT $1, $2, $3, $4, $5 WHERE EXISTS (SELECT 1 FROM acct.accounts WHERE id = $5 AND type = $6)
			ON CONFLICT DO NOTHING`,
			ids.New(), tenantID, companyID, a.role, accountID, a.typ); err != nil {
			return err
		}
	}
	return nil
}
