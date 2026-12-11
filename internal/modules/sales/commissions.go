package sales

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/core"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Sales commissions.
//
// A rule (sales.commission_rules) gives a rate in percent of the net sale ("revenue": the line
// total after discount) or of the profit ("profit": line total − cost) to one salesperson or to
// everyone, for one item, one item category (and its sub-categories) or everything. For a line the
// most specific active rule wins: the salesperson's own rules before rules for everyone, and within
// those an item rule before the nearest category rule before an all-items rule.
//
// Posting an invoice writes one sales.commissions row per line a rule covers and accrues the total
// in the invoice journal: Dr Sales Commission (6120) / Cr Commission Payable (2250). A return
// writes a negative row for the share returned (the rest of the line's commission when the line is
// fully returned, so nothing is left over by rounding) and reverses it in the return journal;
// cancelling an invoice reverses all of it. So commissions are always net of returns. A profit-based
// commission on a line sold at a loss is negative: it reduces what the salesperson earns.
// Rows are never updated (append-only); the rate used stays on each row.

// Account roles of the commission accounts.
const (
	RoleCommissionExpense = "commission_expense"
	RoleCommissionPayable = "commission_payable"
)

// Source types of commission rows besides SrcInvoice and SrcReturn.
const (
	SrcCommissionRule = "sales.commission_rule"
	SrcInvoiceCancel  = "sales.invoice_cancel"
)

// Permissions of the commission screens.
const (
	PermCommissionView   = "sales.commission.view"
	PermCommissionCreate = "sales.commission.create"
	PermCommissionEdit   = "sales.commission.edit"
)

func init() {
	core.RegisterCompanySeeder("sales", SeedCompany)
}

// commissionAccounts are the accounts the commission journal lines need, as in the default chart.
var commissionAccounts = []struct{ code, name, typ, subtype, role string }{
	{"2250", "Commission Payable", "liability", "other", RoleCommissionPayable},
	{"6120", "Sales Commission", "expense", "operating", RoleCommissionExpense},
}

// SeedCompany makes sure a new company can accrue commissions: it maps the commission roles to
// 2250 Commission Payable and 6120 Sales Commission, creating the accounts when the chart lacks
// them. It is idempotent and works before or after the accounting seeder. A code already used by an
// account of another type is left alone (the role then stays unmapped until set by hand).
func SeedCompany(ctx context.Context, tx pgx.Tx, tenantID, companyID uuid.UUID) error {
	for _, a := range commissionAccounts {
		var mapped bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM acct.account_roles WHERE company_id = $1 AND role = $2 AND category_id IS NULL)`,
			companyID, a.role).Scan(&mapped); err != nil {
			return err
		}
		if mapped {
			continue
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO acct.accounts (id, tenant_id, company_id, code, name, type, subtype)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (tenant_id, company_id, code) DO NOTHING`,
			ids.New(), tenantID, companyID, a.code, a.name, a.typ, a.subtype); err != nil {
			return err
		}
		var accountID uuid.UUID
		var typ string
		if err := tx.QueryRow(ctx, `SELECT id, type FROM acct.accounts WHERE company_id = $1 AND code = $2`, companyID, a.code).Scan(&accountID, &typ); err != nil {
			return err
		}
		if typ != a.typ {
			continue
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO acct.account_roles (id, tenant_id, company_id, role, account_id)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT DO NOTHING`,
			ids.New(), tenantID, companyID, a.role, accountID); err != nil {
			return err
		}
	}
	return nil
}

// CommissionRuleInput creates a rule. Empty SalespersonID means everyone; empty ItemID and
// CategoryID mean every item. Rate is in percent (2.5 = 2.5 %). A new rule replaces the active rule
// of the same scope.
type CommissionRuleInput struct {
	CompanyID     uuid.UUID   `json:"-"`
	Name          string      `json:"name"`
	SalespersonID uuid.UUID   `json:"salesperson_id"`
	ItemID        uuid.UUID   `json:"item_id"`
	CategoryID    uuid.UUID   `json:"category_id"`
	Basis         string      `json:"basis"` // revenue (default) or profit
	Rate          dec.Decimal `json:"rate"`
}

// CommissionRule is a stored rule.
type CommissionRule struct {
	ID            uuid.UUID   `json:"id"`
	Name          string      `json:"name"`
	SalespersonID uuid.UUID   `json:"salesperson_id"`
	ItemID        uuid.UUID   `json:"item_id"`
	CategoryID    uuid.UUID   `json:"category_id"`
	Basis         string      `json:"basis"`
	Rate          dec.Decimal `json:"rate"`
	IsActive      bool        `json:"is_active"`
	CreatedAt     time.Time   `json:"created_at"`
	Replaced      uuid.UUID   `json:"replaced_rule_id,omitempty"`
}

// CreateCommissionRule stores a rule; the active rule of the same scope, if any, is deactivated.
func (s *Service) CreateCommissionRule(ctx context.Context, in CommissionRuleInput) (CommissionRule, error) {
	in.CompanyID = s.company(ctx, in.CompanyID)
	var out CommissionRule
	if in.Basis == "" {
		in.Basis = "revenue"
	}
	if in.Basis != "revenue" && in.Basis != "profit" {
		return out, apperr.Validation("bad_basis", "a commission is a percentage of revenue or of profit")
	}
	if in.Rate.IsNegative() || in.Rate.GreaterThan(dec.I(100)) {
		return out, apperr.Validation("bad_rate", "the commission rate is a percentage between 0 and 100")
	}
	if in.ItemID != uuid.Nil && in.CategoryID != uuid.Nil {
		return out, apperr.Validation("bad_scope", "a rule is for one item or one category, not both")
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, ok := tenancy.From(ctx)
		if !ok {
			return tenancy.ErrNoIdentity
		}
		if in.ItemID != uuid.Nil {
			it, err := inventory.GetItem(ctx, tx, in.ItemID)
			if err != nil {
				return err
			}
			if it.CompanyID != in.CompanyID {
				return apperr.NotFound("item")
			}
		}
		if in.CategoryID != uuid.Nil {
			var n int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM inventory.item_categories WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL`,
				in.CategoryID, in.CompanyID).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				return apperr.NotFound("category")
			}
		}
		var replaced uuid.UUID
		err := tx.QueryRow(ctx, `
			UPDATE sales.commission_rules SET is_active = false, deactivated_at = now(), deactivated_by = $5
			WHERE company_id = $1 AND is_active
			  AND salesperson_id IS NOT DISTINCT FROM $2 AND item_id IS NOT DISTINCT FROM $3 AND category_id IS NOT DISTINCT FROM $4
			RETURNING id`, in.CompanyID, nullUUID(in.SalespersonID), nullUUID(in.ItemID), nullUUID(in.CategoryID), userID(ctx)).Scan(&replaced)
		if err != nil && err != pgx.ErrNoRows {
			return err
		}
		out = CommissionRule{ID: ids.New(), Name: in.Name, SalespersonID: in.SalespersonID, ItemID: in.ItemID, CategoryID: in.CategoryID,
			Basis: in.Basis, Rate: in.Rate, IsActive: true, Replaced: replaced}
		if err := tx.QueryRow(ctx, `
			INSERT INTO sales.commission_rules (id, tenant_id, company_id, name, salesperson_id, item_id, category_id, basis, rate, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) RETURNING created_at`,
			out.ID, who.TenantID, in.CompanyID, in.Name, nullUUID(in.SalespersonID), nullUUID(in.ItemID), nullUUID(in.CategoryID), in.Basis, in.Rate,
			userID(ctx)).Scan(&out.CreatedAt); err != nil {
			return err
		}
		return s.emit(ctx, tx, "sales.commission_rule.created", map[string]any{
			"rule_id": out.ID, "company_id": in.CompanyID, "salesperson_id": in.SalespersonID, "item_id": in.ItemID, "category_id": in.CategoryID,
			"basis": in.Basis, "rate": in.Rate.String(), "replaced_rule_id": replaced,
		})
	})
	return out, err
}

// DeactivateCommissionRule stops a rule from applying to new invoices. Commission already accrued stays.
func (s *Service) DeactivateCommissionRule(ctx context.Context, companyID, ruleID uuid.UUID) error {
	companyID = s.company(ctx, companyID)
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE sales.commission_rules SET is_active = false, deactivated_at = now(), deactivated_by = $3
			WHERE id = $1 AND company_id = $2 AND is_active`, ruleID, companyID, userID(ctx))
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return apperr.NotFound("active commission rule")
		}
		return s.emit(ctx, tx, "sales.commission_rule.deactivated", map[string]any{"rule_id": ruleID, "company_id": companyID})
	})
}

// ListCommissionRules returns the rules of a company, newest first; inactive ones only when asked.
func (s *Service) ListCommissionRules(ctx context.Context, companyID uuid.UUID, withInactive bool) ([]CommissionRule, error) {
	companyID = s.company(ctx, companyID)
	out := []CommissionRule{}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, name, coalesce(salesperson_id, `+zeroUUID+`), coalesce(item_id, `+zeroUUID+`), coalesce(category_id, `+zeroUUID+`),
				basis, rate, is_active, created_at
			FROM sales.commission_rules
			WHERE company_id = $1 AND (is_active OR $2)
			ORDER BY created_at DESC, id DESC`, companyID, withInactive)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r CommissionRule
			if err := rows.Scan(&r.ID, &r.Name, &r.SalespersonID, &r.ItemID, &r.CategoryID, &r.Basis, &r.Rate, &r.IsActive, &r.CreatedAt); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

type commissionRule struct {
	id, salesperson, item, category uuid.UUID
	basis                           string
	rate                            dec.Decimal
}

// commissionLine is one commission row to write: the base and amount are signed.
type commissionLine struct {
	salesperson, lineID, itemID, categoryID, ruleID uuid.UUID
	basis                                           string
	rate, base, amount                              dec.Decimal
}

// ruleMatcher picks the commission rule of a line.
type ruleMatcher struct {
	rules     []commissionRule
	ancestors map[uuid.UUID][]uuid.UUID // category → itself and its parents, nearest first
}

func loadRuleMatcher(ctx context.Context, tx pgx.Tx, companyID, salespersonID uuid.UUID) (*ruleMatcher, error) {
	m := &ruleMatcher{ancestors: map[uuid.UUID][]uuid.UUID{}}
	rows, err := tx.Query(ctx, `
		SELECT id, coalesce(salesperson_id, `+zeroUUID+`), coalesce(item_id, `+zeroUUID+`), coalesce(category_id, `+zeroUUID+`), basis, rate
		FROM sales.commission_rules
		WHERE company_id = $1 AND is_active AND (salesperson_id IS NULL OR salesperson_id = $2)`, companyID, salespersonID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r commissionRule
		if err := rows.Scan(&r.id, &r.salesperson, &r.item, &r.category, &r.basis, &r.rate); err != nil {
			return nil, err
		}
		m.rules = append(m.rules, r)
	}
	return m, rows.Err()
}

func (m *ruleMatcher) categoryChain(ctx context.Context, tx pgx.Tx, categoryID uuid.UUID) ([]uuid.UUID, error) {
	if categoryID == uuid.Nil {
		return nil, nil
	}
	if c, ok := m.ancestors[categoryID]; ok {
		return c, nil
	}
	rows, err := tx.Query(ctx, `
		WITH RECURSIVE up AS (
			SELECT id, parent_id, 0 AS depth FROM inventory.item_categories WHERE id = $1
			UNION ALL
			SELECT c.id, c.parent_id, up.depth + 1 FROM inventory.item_categories c JOIN up ON c.id = up.parent_id WHERE up.depth < 32)
		SELECT id FROM up ORDER BY depth`, categoryID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var chain []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		chain = append(chain, id)
	}
	m.ancestors[categoryID] = chain
	return chain, rows.Err()
}

// match returns the rule for an item, or nil.
func (m *ruleMatcher) match(ctx context.Context, tx pgx.Tx, item inventory.Item) (*commissionRule, error) {
	if len(m.rules) == 0 {
		return nil, nil
	}
	chain, err := m.categoryChain(ctx, tx, item.CategoryID)
	if err != nil {
		return nil, err
	}
	// Rank: the salesperson's own rules first (+100); then an item rule (50), the nearest category
	// rule (40 − depth) and an all-items rule (0).
	var best *commissionRule
	bestRank := -1
	for i := range m.rules {
		r := &m.rules[i]
		rank := 0
		switch {
		case r.item != uuid.Nil:
			if r.item != item.ID {
				continue
			}
			rank = 50
		case r.category != uuid.Nil:
			depth := -1
			for d, c := range chain {
				if c == r.category {
					depth = d
					break
				}
			}
			if depth < 0 {
				continue
			}
			rank = 40 - min(depth, 39)
		}
		if r.salesperson != uuid.Nil {
			rank += 100
		}
		if rank > bestRank {
			best, bestRank = r, rank
		}
	}
	return best, nil
}

// commissionAmount is base × rate %, rounded to 2 decimals.
func commissionAmount(base, rate dec.Decimal) dec.Decimal {
	return money2(base.Mul(rate).Div(dec.I(100)))
}

// accrueSale works out the commission of each posted line of a sale.
func accrueSale(ctx context.Context, tx pgx.Tx, companyID, salespersonID uuid.UUID, lines []lineOut) ([]commissionLine, error) {
	if salespersonID == uuid.Nil {
		return nil, nil
	}
	m, err := loadRuleMatcher(ctx, tx, companyID, salespersonID)
	if err != nil || len(m.rules) == 0 {
		return nil, err
	}
	var out []commissionLine
	for _, lo := range lines {
		r, err := m.match(ctx, tx, lo.item)
		if err != nil {
			return nil, err
		}
		if r == nil {
			continue
		}
		base := lo.res.LineTotal
		if r.basis == "profit" {
			base = lo.res.Profit
		}
		out = append(out, commissionLine{salesperson: salespersonID, lineID: lo.res.ID, itemID: lo.item.ID, categoryID: lo.item.CategoryID,
			ruleID: r.id, basis: r.basis, rate: r.rate, base: base, amount: commissionAmount(base, r.rate)})
	}
	return out, nil
}

// commissionJournal returns the journal lines of commission rows: the expense per line (by item, so
// category overrides of the expense role apply) and the payable in one line, signs respected.
func commissionJournal(rows []commissionLine, memo string) []acct.Line {
	var jl []acct.Line
	net := dec.Zero
	for _, c := range rows {
		if c.amount.IsPositive() {
			jl = append(jl, acct.Dr(RoleCommissionExpense, c.amount).WithItem(c.itemID, c.categoryID).WithMemo(memo))
		} else if c.amount.IsNegative() {
			jl = append(jl, acct.Cr(RoleCommissionExpense, c.amount.Neg()).WithItem(c.itemID, c.categoryID).WithMemo(memo))
		}
		net = net.Add(c.amount)
	}
	if net.IsPositive() {
		jl = append(jl, acct.Cr(RoleCommissionPayable, net).WithMemo(memo))
	} else if net.IsNegative() {
		jl = append(jl, acct.Dr(RoleCommissionPayable, net.Neg()).WithMemo(memo))
	}
	return jl
}

// writeCommissions stores commission rows for one source document.
func writeCommissions(ctx context.Context, tx pgx.Tx, tenantID, companyID, invoiceID uuid.UUID, invoiceDate, date time.Time,
	srcType string, srcID uuid.UUID, srcNo string, journalID uuid.UUID, rows []commissionLine) error {
	for _, c := range rows {
		if c.amount.IsZero() && c.base.IsZero() {
			continue
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO sales.commissions (id, tenant_id, company_id, salesperson_id, invoice_id, doc_date, base_amount, rate, amount,
				invoice_line_id, invoice_doc_date, item_id, rule_id, basis, source_type, source_id, source_no, journal_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18)`,
			ids.New(), tenantID, companyID, c.salesperson, invoiceID, date, c.base, c.rate, c.amount,
			nullUUID(c.lineID), invoiceDate, nullUUID(c.itemID), nullUUID(c.ruleID), c.basis, srcType, srcID, nullStr(srcNo), nullUUID(journalID)); err != nil {
			return err
		}
	}
	return nil
}

// lineCommissions returns, per salesperson and rule, what is accrued so far on one invoice line
// (accrual less earlier returns).
func lineCommissions(ctx context.Context, tx pgx.Tx, lineID uuid.UUID, invoiceDate time.Time) ([]commissionLine, error) {
	rows, err := tx.Query(ctx, `
		SELECT salesperson_id, coalesce(rule_id, `+zeroUUID+`), basis, rate, sum(base_amount), sum(amount)
		FROM sales.commissions WHERE invoice_line_id = $1 AND invoice_doc_date = $2
		GROUP BY salesperson_id, rule_id, basis, rate
		ORDER BY salesperson_id, rule_id`, lineID, invoiceDate)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []commissionLine
	for rows.Next() {
		c := commissionLine{lineID: lineID}
		if err := rows.Scan(&c.salesperson, &c.ruleID, &c.basis, &c.rate, &c.base, &c.amount); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// reverseLineCommission is the commission to take back when part of a line is returned. amount and
// cost are what the return gives back; full is true when the line is now fully returned, and then
// everything still accrued on the line is reversed.
func reverseLineCommission(ctx context.Context, tx pgx.Tx, lineID uuid.UUID, invoiceDate time.Time, itemID, categoryID uuid.UUID,
	amount, cost dec.Decimal, full bool) ([]commissionLine, error) {
	accrued, err := lineCommissions(ctx, tx, lineID, invoiceDate)
	if err != nil {
		return nil, err
	}
	var out []commissionLine
	for _, a := range accrued {
		c := a
		c.itemID, c.categoryID = itemID, categoryID
		if full {
			c.base, c.amount = a.base.Neg(), a.amount.Neg()
		} else {
			c.base = amount.Neg()
			if a.basis == "profit" {
				c.base = amount.Sub(cost).Neg()
			}
			c.amount = commissionAmount(c.base, a.rate)
		}
		if !c.amount.IsZero() || !c.base.IsZero() {
			out = append(out, c)
		}
	}
	return out, nil
}

// reverseInvoiceCommissions takes back everything still accrued on an invoice (cancellation).
func reverseInvoiceCommissions(ctx context.Context, tx pgx.Tx, invoiceID uuid.UUID, invoiceDate time.Time) ([]commissionLine, error) {
	rows, err := tx.Query(ctx, `
		SELECT c.salesperson_id, coalesce(c.invoice_line_id, `+zeroUUID+`), coalesce(c.item_id, `+zeroUUID+`), coalesce(i.category_id, `+zeroUUID+`),
			coalesce(c.rule_id, `+zeroUUID+`), c.basis, c.rate, sum(c.base_amount), sum(c.amount)
		FROM sales.commissions c LEFT JOIN inventory.items i ON i.id = c.item_id
		WHERE c.invoice_id = $1 AND c.invoice_doc_date = $2
		GROUP BY c.salesperson_id, c.invoice_line_id, c.item_id, i.category_id, c.rule_id, c.basis, c.rate
		HAVING sum(c.amount) <> 0 OR sum(c.base_amount) <> 0
		ORDER BY c.invoice_line_id, c.salesperson_id`, invoiceID, invoiceDate)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []commissionLine
	for rows.Next() {
		var c commissionLine
		if err := rows.Scan(&c.salesperson, &c.lineID, &c.itemID, &c.categoryID, &c.ruleID, &c.basis, &c.rate, &c.base, &c.amount); err != nil {
			return nil, err
		}
		c.base, c.amount = c.base.Neg(), c.amount.Neg()
		out = append(out, c)
	}
	return out, rows.Err()
}

// CommissionFilter selects commission rows by the date they were booked (the invoice date for an
// accrual, the return or cancellation date for a reversal).
type CommissionFilter struct {
	CompanyID     uuid.UUID
	SalespersonID uuid.UUID
	From          time.Time
	To            time.Time
	Limit         int
	After         *CommissionCursor
}

// CommissionCursor is a keyset position in the entry list (date, then id).
type CommissionCursor struct {
	Date time.Time `json:"d"`
	ID   uuid.UUID `json:"i"`
}

// CommissionSummary is the commission of one salesperson in the period.
type CommissionSummary struct {
	SalespersonID uuid.UUID   `json:"salesperson_id"`
	Invoices      int         `json:"invoices"`     // invoices accrued in the period
	RevenueBase   dec.Decimal `json:"revenue_base"` // net sales of revenue-based lines, net of returns
	ProfitBase    dec.Decimal `json:"profit_base"`  // profit of profit-based lines, net of returns
	Accrued       dec.Decimal `json:"accrued"`      // on invoices
	Reversed      dec.Decimal `json:"reversed"`     // by returns and cancellations (negative)
	Net           dec.Decimal `json:"net"`          // accrued + reversed
}

// CommissionEntry is one commission row.
type CommissionEntry struct {
	ID            uuid.UUID   `json:"id"`
	Date          time.Time   `json:"date"`
	SalespersonID uuid.UUID   `json:"salesperson_id"`
	SourceType    string      `json:"source_type"`
	SourceID      uuid.UUID   `json:"source_id"`
	SourceNo      string      `json:"source_no"`
	InvoiceID     uuid.UUID   `json:"invoice_id"`
	InvoiceLineID uuid.UUID   `json:"invoice_line_id"`
	ItemID        uuid.UUID   `json:"item_id"`
	RuleID        uuid.UUID   `json:"rule_id"`
	Basis         string      `json:"basis"`
	Base          dec.Decimal `json:"base_amount"`
	Rate          dec.Decimal `json:"rate"`
	Amount        dec.Decimal `json:"amount"`
}

// CommissionReport answers GET /sales/commissions: one summary per salesperson and, when a
// salesperson is chosen, a page of their entries.
type CommissionReport struct {
	From        *time.Time          `json:"from"`
	To          *time.Time          `json:"to"`
	Salespeople []CommissionSummary `json:"salespeople"`
	Total       dec.Decimal         `json:"total"`
	Items       []CommissionEntry   `json:"items"`
	NextCursor  *CommissionCursor   `json:"-"`
}

// Commissions reports commissions in a period, net of returns.
func (s *Service) Commissions(ctx context.Context, f CommissionFilter) (CommissionReport, error) {
	f.CompanyID = s.company(ctx, f.CompanyID)
	out := CommissionReport{From: nullDate(f.From), To: nullDate(f.To), Salespeople: []CommissionSummary{}, Items: []CommissionEntry{}}
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 100
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT salesperson_id,
				count(DISTINCT invoice_id) FILTER (WHERE source_type = $5),
				coalesce(sum(base_amount) FILTER (WHERE basis = 'revenue'), 0),
				coalesce(sum(base_amount) FILTER (WHERE basis = 'profit'), 0),
				coalesce(sum(amount) FILTER (WHERE source_type = $5), 0),
				coalesce(sum(amount) FILTER (WHERE source_type <> $5), 0),
				sum(amount)
			FROM sales.commissions
			WHERE company_id = $1 AND ($2::uuid IS NULL OR salesperson_id = $2)
			  AND doc_date >= coalesce($3::date, '-infinity'::date) AND doc_date <= coalesce($4::date, 'infinity'::date)
			GROUP BY salesperson_id
			ORDER BY sum(amount) DESC, salesperson_id`,
			f.CompanyID, nullUUID(f.SalespersonID), nullDate(f.From), nullDate(f.To), SrcInvoice)
		if err != nil {
			return err
		}
		for rows.Next() {
			var c CommissionSummary
			if err := rows.Scan(&c.SalespersonID, &c.Invoices, &c.RevenueBase, &c.ProfitBase, &c.Accrued, &c.Reversed, &c.Net); err != nil {
				rows.Close()
				return err
			}
			out.Salespeople = append(out.Salespeople, c)
			out.Total = out.Total.Add(c.Net)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if f.SalespersonID == uuid.Nil {
			return nil
		}
		var after *time.Time
		afterID := uuid.Nil
		if f.After != nil {
			after, afterID = &f.After.Date, f.After.ID
		}
		er, err := tx.Query(ctx, `
			SELECT id, doc_date, salesperson_id, source_type, coalesce(source_id, invoice_id), coalesce(source_no, ''), invoice_id,
				coalesce(invoice_line_id, `+zeroUUID+`), coalesce(item_id, `+zeroUUID+`), coalesce(rule_id, `+zeroUUID+`), basis, base_amount, rate, amount
			FROM sales.commissions
			WHERE company_id = $1 AND salesperson_id = $2
			  AND doc_date >= coalesce($3::date, '-infinity'::date) AND doc_date <= coalesce($4::date, 'infinity'::date)
			  AND ($5::date IS NULL OR (doc_date, id) > ($5::date, $6::uuid))
			ORDER BY doc_date, id
			LIMIT $7`, f.CompanyID, f.SalespersonID, nullDate(f.From), nullDate(f.To), after, afterID, f.Limit+1)
		if err != nil {
			return err
		}
		defer er.Close()
		for er.Next() {
			var e CommissionEntry
			if err := er.Scan(&e.ID, &e.Date, &e.SalespersonID, &e.SourceType, &e.SourceID, &e.SourceNo, &e.InvoiceID, &e.InvoiceLineID, &e.ItemID,
				&e.RuleID, &e.Basis, &e.Base, &e.Rate, &e.Amount); err != nil {
				return err
			}
			out.Items = append(out.Items, e)
		}
		return er.Err()
	})
	if err != nil {
		return out, err
	}
	if len(out.Items) > f.Limit {
		out.Items = out.Items[:f.Limit]
		last := out.Items[len(out.Items)-1]
		out.NextCursor = &CommissionCursor{Date: last.Date, ID: last.ID}
	}
	return out, nil
}
