package acct

import (
	"bytes"
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// The monthly depreciation run and the disposal of an asset. A run charges every active asset for the
// months up to and including the run's month that it was not charged for yet, so an asset added late
// catches up; it posts one journal on the last day of the month. Only the latest run can be undone.

// DepreciationLine is what a run charges to one asset.
type DepreciationLine struct {
	AssetID      uuid.UUID   `json:"asset_id"`
	Code         string      `json:"code"`
	Name         string      `json:"name"`
	CategoryName string      `json:"category_name"`
	FromMonth    Date        `json:"from_month"` // first and last month charged; they differ when it catches up
	ToMonth      Date        `json:"to_month"`
	Months       int         `json:"months"`
	Cost         dec.Decimal `json:"cost"`
	Before       dec.Decimal `json:"accumulated_before"`
	Amount       dec.Decimal `json:"amount"`
	BookValue    dec.Decimal `json:"book_value"` // after this run

	charges             []monthCharge
	accumAcc, expenseAc uuid.UUID
}

// DepreciationPreview is a run before it is posted.
type DepreciationPreview struct {
	Month  Date               `json:"month"`
	PostOn Date               `json:"post_on"`
	Total  dec.Decimal        `json:"total"`
	Lines  []DepreciationLine `json:"lines"`
	// LastMonth is the month of the latest run; an earlier month is refused.
	LastMonth Date `json:"last_month"`
	// Locked says the month is closed or in a closed year: the run would be refused.
	Locked bool `json:"locked"`
}

// DepreciationRun is a posted run.
type DepreciationRun struct {
	ID         uuid.UUID   `json:"id"`
	DocNo      string      `json:"doc_no"`
	Month      Date        `json:"month"`
	PostedOn   Date        `json:"posted_on"`
	Amount     dec.Decimal `json:"amount"`
	AssetCount int         `json:"asset_count"`
	JournalID  uuid.UUID   `json:"journal_id"`
	Status     string      `json:"status"` // posted, undone
	// CanUndo marks the latest posted run, the only one that can be undone.
	CanUndo           bool               `json:"can_undo"`
	UndoReason        string             `json:"undo_reason"`
	ReversalJournalID *uuid.UUID         `json:"reversal_journal_id"`
	CreatedAt         time.Time          `json:"created_at"`
	Lines             []DepreciationLine `json:"lines,omitempty"`
}

func fiscalStartMonth(ctx context.Context, tx pgx.Tx, companyID uuid.UUID) (int, error) {
	var m int
	err := tx.QueryRow(ctx, `SELECT fiscal_year_start_month FROM core.companies WHERE id = $1`, companyID).Scan(&m)
	return m, err
}

func (a Asset) plan(fiscalStart int) assetPlan {
	return assetPlan{Method: a.Method, LifeMonths: a.LifeMonths, YearlyRate: a.YearlyRate, Cost: a.Cost, Salvage: a.Salvage,
		InService: a.InServiceDate.Time, OpeningDate: a.OpeningDate.Time, OpeningAccum: a.OpeningAccum, FiscalStartMonth: fiscalStart}
}

// assetCharges reads what was charged so far, per asset. assetID uuid.Nil reads every active asset.
func assetCharges(ctx context.Context, tx pgx.Tx, companyID, assetID uuid.UUID) (map[uuid.UUID][]monthCharge, error) {
	rows, err := tx.Query(ctx, `
		SELECT e.asset_id, e.month, e.amount FROM acct.depreciation_entries e JOIN acct.fixed_assets a ON a.id = e.asset_id
		WHERE a.company_id = $1 AND a.status = 'active' AND NOT e.undone AND ($2::uuid IS NULL OR a.id = $2)
		ORDER BY e.asset_id, e.month`, companyID, nullUUID(assetID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[uuid.UUID][]monthCharge{}
	for rows.Next() {
		var id uuid.UUID
		var c monthCharge
		if err := rows.Scan(&id, &c.Month, &c.Amount); err != nil {
			return nil, err
		}
		out[id] = append(out[id], c)
	}
	return out, rows.Err()
}

// depreciationLines works out what a run of the month charges.
func depreciationLines(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, month time.Time) ([]DepreciationLine, dec.Decimal, error) {
	out, total := []DepreciationLine{}, dec.Zero
	fy, err := fiscalStartMonth(ctx, tx, companyID)
	if err != nil {
		return nil, total, err
	}
	rows, err := tx.Query(ctx, assetSQL+` WHERE a.company_id = $1 AND a.status = 'active' AND a.method <> 'none' ORDER BY a.code, a.id`, companyID)
	if err != nil {
		return nil, total, err
	}
	assets, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Asset, error) { return scanAsset(r) })
	if err != nil {
		return nil, total, err
	}
	done, err := assetCharges(ctx, tx, companyID, uuid.Nil)
	if err != nil {
		return nil, total, err
	}
	for _, a := range assets {
		cs := a.plan(fy).charges(done[a.ID], monthEnd(month))
		if len(cs) == 0 {
			continue
		}
		l := DepreciationLine{AssetID: a.ID, Code: a.Code, Name: a.Name, CategoryName: a.CategoryName, FromMonth: DateOf(cs[0].Month), ToMonth: DateOf(cs[len(cs)-1].Month),
			Months: len(cs), Cost: a.Cost, Before: a.Accumulated, charges: cs, accumAcc: a.accumAcc, expenseAc: a.expenseAcc}
		for _, c := range cs {
			l.Amount = l.Amount.Add(c.Amount)
		}
		l.BookValue = a.BookValue.Sub(l.Amount)
		total = total.Add(l.Amount)
		out = append(out, l)
	}
	return out, total, nil
}

func lastRunMonth(ctx context.Context, tx pgx.Tx, companyID uuid.UUID) (Date, error) {
	var m *time.Time
	err := tx.QueryRow(ctx, `SELECT max(month) FROM acct.depreciation_runs WHERE company_id = $1 AND status = 'posted'`, companyID).Scan(&m)
	return datePtr(m), err
}

// PreviewDepreciation works out the run of a month without posting it.
func (s *Service) PreviewDepreciation(ctx context.Context, companyID uuid.UUID, month time.Time) (DepreciationPreview, error) {
	month = monthStart(month)
	out := DepreciationPreview{Month: DateOf(month), PostOn: DateOf(monthEnd(month))}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		if out.Lines, out.Total, err = depreciationLines(ctx, tx, companyID, month); err != nil {
			return err
		}
		if out.LastMonth, err = lastRunMonth(ctx, tx, companyID); err != nil {
			return err
		}
		err = checkPeriodOpen(ctx, tx, companyID, out.PostOn.Time)
		if code := apperr.Code(err); code == "period_closed" || code == "year_closed" {
			out.Locked, err = true, nil
		}
		return err
	})
	return out, err
}

// RunDepreciation posts the depreciation of a month: one journal on its last day.
func (s *Service) RunDepreciation(ctx context.Context, companyID uuid.UUID, month time.Time) (DepreciationRun, error) {
	var out DepreciationRun
	month = monthStart(month)
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		if err := lockAssets(ctx, tx, companyID); err != nil {
			return err
		}
		last, err := lastRunMonth(ctx, tx, companyID)
		if err != nil {
			return err
		}
		if month.Before(last.Time) {
			return apperr.Conflict("later_month_posted", "Depreciation is already posted up to %s; run that month again to pick up assets added since.", last.Format("January 2006"))
		}
		lines, total, err := depreciationLines(ctx, tx, companyID, month)
		if err != nil {
			return err
		}
		if len(lines) == 0 {
			return apperr.Conflict("nothing_to_depreciate", "Every asset is already charged up to %s.", month.Format("January 2006"))
		}
		runID, on := ids.New(), monthEnd(month)
		docNo, err := numbering.Next(ctx, tx, companyID, SourceDepreciation, "DEP")
		if err != nil {
			return err
		}
		// One debit per expense account and one credit per accumulated depreciation account.
		journalID, err := Post(ctx, tx, Journal{CompanyID: companyID, Date: on, SourceType: SourceDepreciation, SourceID: runID,
			Memo: docNo + " Depreciation " + month.Format("January 2006"), Lines: depreciationJournal(lines)})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO acct.depreciation_runs (id, tenant_id, company_id, doc_no, month, posted_on, amount, asset_count, journal_id, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`, runID, id.TenantID, companyID, docNo, month, on, total, len(lines), journalID, nullUUID(id.UserID)); err != nil {
			return err
		}
		if err := insertCharges(ctx, tx, companyID, runID, journalID, on, lines); err != nil {
			return err
		}
		if out, err = getRun(ctx, tx, companyID, runID); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, SourceDepreciation, runID, audit.ActionPost, nil,
			map[string]any{"doc_no": docNo, "month": month.Format("2006-01"), "amount": total, "assets": len(lines), "journal_id": journalID}); err != nil {
			return err
		}
		return events.Emit(ctx, tx, EventDepreciationPosted, SourceDepreciation, runID, map[string]any{
			"run_id": runID, "company_id": companyID, "doc_no": docNo, "month": month.Format("2006-01"), "amount": total, "journal_id": journalID})
	})
	return out, err
}

func depreciationJournal(lines []DepreciationLine) []Line {
	debit, credit := map[uuid.UUID]dec.Decimal{}, map[uuid.UUID]dec.Decimal{}
	for _, l := range lines {
		debit[l.expenseAc] = debit[l.expenseAc].Add(l.Amount)
		credit[l.accumAcc] = credit[l.accumAcc].Add(l.Amount)
	}
	var out []Line
	for _, acc := range sortedIDs(debit) {
		out = append(out, Line{AccountID: acc, Debit: debit[acc]})
	}
	for _, acc := range sortedIDs(credit) {
		out = append(out, Line{AccountID: acc, Credit: credit[acc]})
	}
	return out
}

func sortedIDs(m map[uuid.UUID]dec.Decimal) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(m))
	for id := range m {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return bytes.Compare(out[i][:], out[j][:]) < 0 })
	return out
}

// insertCharges stores one row per asset and month; the unique index refuses a month charged twice.
func insertCharges(ctx context.Context, tx pgx.Tx, companyID, runID, journalID uuid.UUID, on time.Time, lines []DepreciationLine) error {
	id, _ := tenancy.From(ctx)
	var (
		rowIDs, assets []uuid.UUID
		months         []time.Time
		amounts, after []string
	)
	for _, l := range lines {
		sum := l.Before
		for _, c := range l.charges {
			sum = sum.Add(c.Amount)
			rowIDs, assets, months = append(rowIDs, ids.New()), append(assets, l.AssetID), append(months, c.Month)
			amounts, after = append(amounts, c.Amount.String()), append(after, sum.String())
		}
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO acct.depreciation_entries (id, tenant_id, company_id, asset_id, run_id, month, posted_on, amount, accumulated, journal_id)
		SELECT x.id, $1, $2, x.asset, $3, x.month, $4, x.amount, x.after, $5
		FROM unnest($6::uuid[], $7::uuid[], $8::date[], $9::numeric[], $10::numeric[]) AS x(id, asset, month, amount, after)`,
		id.TenantID, companyID, nullUUID(runID), on, journalID, rowIDs, assets, months, amounts, after)
	return err
}

const runSQL = `
	SELECT r.id, r.doc_no, r.month, r.posted_on, r.amount, r.asset_count, r.journal_id, r.status, coalesce(r.undo_reason, ''), r.reversal_journal_id, r.created_at,
	       r.status = 'posted' AND NOT EXISTS (SELECT 1 FROM acct.depreciation_runs n WHERE n.company_id = r.company_id AND n.status = 'posted' AND n.id > r.id)
	FROM acct.depreciation_runs r`

func scanRun(r pgx.Row) (DepreciationRun, error) {
	var d DepreciationRun
	var month, on time.Time
	err := r.Scan(&d.ID, &d.DocNo, &month, &on, &d.Amount, &d.AssetCount, &d.JournalID, &d.Status, &d.UndoReason, &d.ReversalJournalID, &d.CreatedAt, &d.CanUndo)
	d.Month, d.PostedOn = DateOf(month), DateOf(on)
	return d, err
}

// ListDepreciationRuns returns a page of runs, newest first, and the cursor of the next page.
func (s *Service) ListDepreciationRuns(ctx context.Context, companyID, after uuid.UUID, limit int) ([]DepreciationRun, uuid.UUID, error) {
	out, next := []DepreciationRun{}, uuid.Nil
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, runSQL+` WHERE r.company_id = $1 AND ($2::uuid IS NULL OR r.id < $2) ORDER BY r.id DESC LIMIT $3`, companyID, nullUUID(after), limit+1)
		if err != nil {
			return err
		}
		if out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (DepreciationRun, error) { return scanRun(r) }); err != nil {
			return err
		}
		if len(out) > limit {
			out = out[:limit]
			next = out[limit-1].ID
		}
		return nil
	})
	return out, next, err
}

// GetDepreciationRun returns a run with what it charged to each asset.
func (s *Service) GetDepreciationRun(ctx context.Context, companyID, runID uuid.UUID) (DepreciationRun, error) {
	var out DepreciationRun
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = getRun(ctx, tx, companyID, runID)
		return err
	})
	return out, err
}

func getRun(ctx context.Context, tx pgx.Tx, companyID, runID uuid.UUID) (DepreciationRun, error) {
	d, err := scanRun(tx.QueryRow(ctx, runSQL+` WHERE r.id = $1 AND r.company_id = $2`, runID, companyID))
	if errors.Is(err, pgx.ErrNoRows) {
		return d, apperr.NotFound("The depreciation run")
	}
	if err != nil {
		return d, err
	}
	rows, err := tx.Query(ctx, `
		SELECT a.id, a.code, a.name, c.name, e.lo, e.hi, e.n, a.cost, e.amount, e.after - e.amount
		FROM (SELECT asset_id, min(month) AS lo, max(month) AS hi, count(*) AS n, sum(amount) AS amount, max(accumulated) AS after
		      FROM acct.depreciation_entries WHERE run_id = $1 GROUP BY asset_id) e
		JOIN acct.fixed_assets a ON a.id = e.asset_id
		JOIN acct.asset_categories c ON c.id = a.category_id
		ORDER BY a.code, a.id`, runID)
	if err != nil {
		return d, err
	}
	d.Lines, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (DepreciationLine, error) {
		var l DepreciationLine
		var lo, hi time.Time
		err := r.Scan(&l.AssetID, &l.Code, &l.Name, &l.CategoryName, &lo, &hi, &l.Months, &l.Cost, &l.Amount, &l.Before)
		l.FromMonth, l.ToMonth, l.BookValue = DateOf(lo), DateOf(hi), l.Cost.Sub(l.Before).Sub(l.Amount)
		return l, err
	})
	return d, err
}

// UndoDepreciation takes the latest run back with a reversal journal on the run's own date. A run that
// charged an asset sold or scrapped since cannot be undone: the disposal was worked out from it.
func (s *Service) UndoDepreciation(ctx context.Context, companyID, runID uuid.UUID, reason string) (DepreciationRun, error) {
	var out DepreciationRun
	if reason = strings.TrimSpace(reason); reason == "" {
		return out, fieldError("reason_required", "reason", "Say why the run is undone.")
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		if err := lockAssets(ctx, tx, companyID); err != nil {
			return err
		}
		run, err := getRun(ctx, tx, companyID, runID)
		if err != nil {
			return err
		}
		if run.Status != "posted" {
			return apperr.Conflict("already_undone", "Run %s is already undone.", run.DocNo)
		}
		if !run.CanUndo {
			return apperr.Conflict("not_latest_run", "Only the latest depreciation run can be undone.")
		}
		var sold string
		err = tx.QueryRow(ctx, `
			SELECT a.code FROM acct.depreciation_entries e JOIN acct.fixed_assets a ON a.id = e.asset_id
			WHERE e.run_id = $1 AND a.status = 'disposed' ORDER BY a.code LIMIT 1`, runID).Scan(&sold)
		if err == nil {
			return apperr.Conflict("asset_disposed", "Asset %s was sold or scrapped after this run, so the run stays.", sold)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		revID, err := reverseSource(ctx, tx, companyID, run.JournalID, SourceDepreciation, runID, "Undone "+run.DocNo+": "+reason)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE acct.depreciation_entries SET undone = true WHERE run_id = $1`, runID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE acct.depreciation_runs SET status = 'undone', undone_at = now(), undone_by = $2, undo_reason = $3, reversal_journal_id = $4 WHERE id = $1`,
			runID, nullUUID(id.UserID), reason, revID); err != nil {
			return err
		}
		if out, err = getRun(ctx, tx, companyID, runID); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, SourceDepreciation, runID, audit.ActionCancel, map[string]any{"status": "posted"},
			map[string]any{"status": "undone", "reason": reason, "reversal_journal_id": revID}); err != nil {
			return err
		}
		return events.Emit(ctx, tx, EventDepreciationUndone, SourceDepreciation, runID, map[string]any{
			"run_id": runID, "company_id": companyID, "doc_no": run.DocNo, "reversal_journal_id": revID})
	})
	return out, err
}

// DisposalInput sells or scraps an asset.
type DisposalInput struct {
	CompanyID uuid.UUID   `json:"-"`
	AssetID   uuid.UUID   `json:"-"`
	Kind      string      `json:"kind"` // sale or scrap
	Date      Date        `json:"date"`
	Proceeds  dec.Decimal `json:"proceeds"`   // sale: the money received
	AccountID uuid.UUID   `json:"account_id"` // sale: the cash or bank account it went into
	Note      string      `json:"note"`
}

// DisposalFigures is what a disposal on a date works out to.
type DisposalFigures struct {
	Date         Date        `json:"date"`
	Cost         dec.Decimal `json:"cost"`
	Depreciation dec.Decimal `json:"depreciation"` // still to charge, up to and including the date
	Accumulated  dec.Decimal `json:"accumulated"`  // with that depreciation
	BookValue    dec.Decimal `json:"book_value"`
	Proceeds     dec.Decimal `json:"proceeds"`
	Gain         dec.Decimal `json:"gain"` // negative is a loss

	charges []monthCharge
}

func disposalFigures(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, a Asset, date Date, proceeds dec.Decimal) (DisposalFigures, error) {
	f := DisposalFigures{Date: date, Cost: a.Cost, Proceeds: proceeds.Round(2)}
	if a.Status != "active" {
		return f, apperr.Conflict("not_active", "Asset %s is %s; only an active asset can be sold or scrapped.", a.Code, a.Status)
	}
	if date.IsZero() {
		return f, fieldError("date_required", "date", "Give the date.")
	}
	if date.Before(a.PostedOn.Time) {
		return f, fieldError("bad_date", "date", "The asset came into the books on "+a.PostedOn.Format(dateLayout)+".")
	}
	if !a.DepreciatedTo.IsZero() && date.Before(monthEnd(a.DepreciatedTo.Time)) {
		return f, apperr.Conflict("depreciated_past_date", "Depreciation of asset %s is posted up to %s. Use that date or a later one, or undo the depreciation run first.",
			a.Code, monthEnd(a.DepreciatedTo.Time).Format(dateLayout))
	}
	fy, err := fiscalStartMonth(ctx, tx, companyID)
	if err != nil {
		return f, err
	}
	done, err := assetCharges(ctx, tx, companyID, a.ID)
	if err != nil {
		return f, err
	}
	f.charges = a.plan(fy).charges(done[a.ID], date.Time)
	for _, c := range f.charges {
		f.Depreciation = f.Depreciation.Add(c.Amount)
	}
	f.Accumulated = a.Accumulated.Add(f.Depreciation)
	f.BookValue = a.Cost.Sub(f.Accumulated)
	f.Gain = f.Proceeds.Sub(f.BookValue)
	return f, nil
}

// PreviewDisposal works out the book value and the gain or loss without posting.
func (s *Service) PreviewDisposal(ctx context.Context, companyID, assetID uuid.UUID, date Date, proceeds dec.Decimal) (DisposalFigures, error) {
	var out DisposalFigures
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		a, err := getAsset(ctx, tx, companyID, assetID)
		if err != nil {
			return err
		}
		out, err = disposalFigures(ctx, tx, companyID, a, date, proceeds)
		return err
	})
	return out, err
}

// DisposeAsset sells or scraps an asset with one journal: depreciation up to and including the date,
// the cost and the depreciation so far taken out, the money received, and the gain or loss.
func (s *Service) DisposeAsset(ctx context.Context, in DisposalInput) (Asset, error) {
	var out Asset
	in.Note = strings.TrimSpace(in.Note)
	switch in.Kind {
	case "sale":
		if in.Proceeds = in.Proceeds.Round(2); !in.Proceeds.IsPositive() {
			return out, fieldError("proceeds_required", "proceeds", "Give the money received.")
		}
		if in.AccountID == uuid.Nil {
			return out, fieldError("account_required", "account_id", "Choose the cash or bank account the money went into.")
		}
	case "scrap":
		if !in.Proceeds.IsZero() {
			return out, fieldError("bad_proceeds", "proceeds", "A scrapped asset brings no money; record it as a sale.")
		}
		in.AccountID = uuid.Nil
	default:
		return out, fieldError("bad_kind", "kind", "An asset is sold (sale) or scrapped (scrap).")
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := lockAssets(ctx, tx, in.CompanyID); err != nil {
			return err
		}
		a, err := getAsset(ctx, tx, in.CompanyID, in.AssetID)
		if err != nil {
			return err
		}
		f, err := disposalFigures(ctx, tx, in.CompanyID, a, in.Date, in.Proceeds)
		if err != nil {
			return err
		}
		lines := []Line{{AccountID: a.expenseAcc, Debit: f.Depreciation, Memo: "Depreciation up to the disposal"}, {AccountID: a.accumAcc, Credit: f.Depreciation, Memo: "Depreciation up to the disposal"}}
		if in.Kind == "sale" {
			if err := checkMoneyAccount(ctx, tx, in.CompanyID, in.AccountID); err != nil {
				return err
			}
			lines = append(lines, Line{AccountID: in.AccountID, Debit: f.Proceeds})
		}
		lines = append(lines, Line{AccountID: a.accumAcc, Debit: f.Accumulated}, Line{AccountID: a.assetAcc, Credit: a.Cost})
		if f.Gain.IsPositive() {
			lines = append(lines, Cr(RoleAssetGain, f.Gain))
		} else {
			lines = append(lines, Dr(RoleAssetLoss, f.Gain.Neg()))
		}
		verb := map[string]string{"sale": "Sold ", "scrap": "Scrapped "}[in.Kind]
		memo := verb + a.Code + " " + a.Name
		if in.Note != "" {
			memo += ": " + in.Note
		}
		journalID, err := Post(ctx, tx, Journal{CompanyID: in.CompanyID, Date: in.Date.Time, SourceType: SourceAssetDisposal, SourceID: a.ID,
			Memo: memo, Lines: lines})
		if err != nil {
			return err
		}
		if len(f.charges) > 0 {
			if err := insertCharges(ctx, tx, in.CompanyID, uuid.Nil, journalID, in.Date.Time, []DepreciationLine{{AssetID: a.ID, Before: a.Accumulated, charges: f.charges}}); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `
			UPDATE acct.fixed_assets SET status = 'disposed', disposal_kind = $2, disposed_on = $3, proceeds = $4, proceeds_account_id = $5, disposal_accumulated = $6, gain = $7,
			       disposal_note = $8, disposal_journal_id = $9, updated_at = now(), version = version + 1
			WHERE id = $1`, a.ID, in.Kind, in.Date.Time, f.Proceeds, nullUUID(in.AccountID), f.Accumulated, f.Gain, nullStr(in.Note), journalID); err != nil {
			return err
		}
		if out, err = assetDetail(ctx, tx, in.CompanyID, a.ID); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, SourceAsset, a.ID, audit.ActionPost, map[string]any{"status": "active"},
			map[string]any{"status": "disposed", "kind": in.Kind, "date": in.Date, "proceeds": f.Proceeds, "book_value": f.BookValue, "gain": f.Gain, "journal_id": journalID}); err != nil {
			return err
		}
		return events.Emit(ctx, tx, EventAssetDisposed, SourceAsset, a.ID, map[string]any{
			"asset_id": a.ID, "company_id": in.CompanyID, "code": a.Code, "kind": in.Kind, "proceeds": f.Proceeds, "gain": f.Gain, "journal_id": journalID})
	})
	return out, err
}
