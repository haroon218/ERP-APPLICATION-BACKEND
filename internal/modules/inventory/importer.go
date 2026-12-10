package inventory

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Import limits. Files are CSV (UTF-8, first row = column names). Excel files are not read: the
// module has no spreadsheet library, so users save the sheet as CSV first.
const (
	MaxImportBytes = 5 << 20
	MaxImportRows  = 20000
)

// ImportRow is one data row of the file: column name → value, already trimmed.
type ImportRow map[string]string

// Importer knows one kind of import. Modules register theirs with RegisterImporter.
type Importer interface {
	// Columns lists the accepted column names, required ones first.
	Columns() (required, optional []string)
	// Validate checks one row without changing anything. seen is shared by all rows of the file so
	// the importer can catch duplicates inside the file. It returns the problems, keyed by column.
	Validate(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, row ImportRow, seen map[string]bool) map[string]string
	// Commit writes the valid rows. It is called once, inside one transaction, with the rows that
	// passed Validate (and their file row numbers). A row that still fails is reported in the
	// returned errors and skipped. A non-nil error is fatal: nothing of the file is imported and the
	// job stays validated (used where a failed row cannot be rolled back on its own, e.g. postings).
	Commit(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, rows []ImportRow, rowNos []int) ([]ImportError, error)
}

var (
	importersMu sync.RWMutex
	importers   = map[string]Importer{"items": itemImporter{}, "opening_stock": openingImporter{}}
)

// RegisterImporter adds an importer for an entity ("parties" is registered by the parties module).
func RegisterImporter(entity string, imp Importer) {
	importersMu.Lock()
	defer importersMu.Unlock()
	importers[entity] = imp
}

func importerFor(entity string) (Importer, error) {
	importersMu.RLock()
	defer importersMu.RUnlock()
	imp, ok := importers[entity]
	if !ok {
		return nil, apperr.Validation("unknown_entity", "nothing can be imported as %q", entity)
	}
	return imp, nil
}

// ImportError is a problem with one row. Row 1 is the first data row (the line after the header).
type ImportError struct {
	Row     int    `json:"row"`
	Field   string `json:"field,omitempty"`
	Message string `json:"message"`
}

// ImportJob is one uploaded file and how far it got: uploaded → validated → committed.
type ImportJob struct {
	ID          uuid.UUID     `json:"id"`
	CompanyID   uuid.UUID     `json:"company_id"`
	Entity      string        `json:"entity"`
	FileName    *string       `json:"file_name"`
	Status      string        `json:"status"`
	TotalRows   int           `json:"total_rows"`
	OkRows      int           `json:"ok_rows"`
	ErrorRows   int           `json:"error_rows"`
	Errors      []ImportError `json:"errors"`
	CommittedAt *time.Time    `json:"committed_at"`
}

// ImportPreviewRow is a row of the preview with its problems.
type ImportPreviewRow struct {
	Row    int               `json:"row"`
	Values ImportRow         `json:"values"`
	Errors map[string]string `json:"errors,omitempty"`
}

// ImportPreview is what the wizard shows before the user commits.
type ImportPreview struct {
	Job     ImportJob          `json:"job"`
	Columns []string           `json:"columns"`
	Rows    []ImportPreviewRow `json:"rows"`
}

// parseCSV reads the file into rows keyed by lower-case column name.
func parseCSV(content string) (columns []string, rows []ImportRow, err error) {
	content = strings.TrimPrefix(content, "\xef\xbb\xbf")
	r := csv.NewReader(strings.NewReader(content))
	r.FieldsPerRecord = -1
	r.TrimLeadingSpace = true
	r.LazyQuotes = true
	head, err := r.Read()
	if err != nil {
		return nil, nil, apperr.Validation("empty_file", "the file is empty or is not a CSV file")
	}
	for _, h := range head {
		columns = append(columns, strings.ReplaceAll(strings.ToLower(strings.TrimSpace(h)), " ", "_"))
	}
	for {
		rec, err := r.Read()
		if err != nil {
			var pe *csv.ParseError
			if errors.As(err, &pe) {
				return nil, nil, apperr.Validation("bad_csv", "line %d of the file cannot be read: %s", pe.Line, pe.Err.Error())
			}
			break
		}
		row := ImportRow{}
		empty := true
		for i, c := range columns {
			if i < len(rec) && c != "" {
				row[c] = strings.TrimSpace(rec[i])
				empty = empty && row[c] == ""
			}
		}
		if empty {
			continue
		}
		rows = append(rows, row)
		if len(rows) > MaxImportRows {
			return nil, nil, apperr.Validation("too_many_rows", "the file has more than %d rows; split it", MaxImportRows)
		}
	}
	return columns, rows, nil
}

// validateImport runs the importer over every row.
func validateImport(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, entity, content string) (ImportPreview, error) {
	var p ImportPreview
	imp, err := importerFor(entity)
	if err != nil {
		return p, err
	}
	cols, rows, err := parseCSV(content)
	if err != nil {
		return p, err
	}
	required, optional := imp.Columns()
	have := map[string]bool{}
	for _, c := range cols {
		have[c] = true
	}
	var missing []string
	for _, c := range required {
		if !have[c] {
			missing = append(missing, c)
		}
	}
	if len(missing) > 0 {
		return p, apperr.Validation("missing_columns", "the file needs these columns: %s (optional: %s)", strings.Join(missing, ", "), strings.Join(optional, ", "))
	}
	p.Columns = cols
	p.Job.Errors = []ImportError{}
	seen := map[string]bool{}
	for i, row := range rows {
		pr := ImportPreviewRow{Row: i + 1, Values: row}
		if errs := imp.Validate(ctx, tx, companyID, row, seen); len(errs) > 0 {
			pr.Errors = errs
			p.Job.ErrorRows++
			fields := make([]string, 0, len(errs))
			for f := range errs {
				fields = append(fields, f)
			}
			sort.Strings(fields)
			for _, f := range fields {
				p.Job.Errors = append(p.Job.Errors, ImportError{Row: i + 1, Field: f, Message: errs[f]})
			}
		}
		p.Rows = append(p.Rows, pr)
	}
	p.Job.TotalRows = len(rows)
	p.Job.OkRows = len(rows) - p.Job.ErrorRows
	return p, nil
}

const importJobCols = `id, company_id, entity, file_name, status, total_rows, ok_rows, error_rows, errors, committed_at`

func loadImportJob(ctx context.Context, tx pgx.Tx, jobID uuid.UUID, lock bool) (ImportJob, string, error) {
	var j ImportJob
	var content string
	var errs []byte
	q := `SELECT ` + importJobCols + `, content FROM core.import_jobs WHERE id = $1`
	if lock {
		q += ` FOR UPDATE`
	}
	err := tx.QueryRow(ctx, q, jobID).Scan(&j.ID, &j.CompanyID, &j.Entity, &j.FileName, &j.Status, &j.TotalRows, &j.OkRows, &j.ErrorRows, &errs, &j.CommittedAt, &content)
	if err == pgx.ErrNoRows {
		return j, "", apperr.NotFound("import")
	}
	if err != nil {
		return j, "", err
	}
	_ = json.Unmarshal(errs, &j.Errors)
	return j, content, nil
}

// UploadImport stores a CSV file and validates it. Nothing is imported yet: the job comes back
// with the number of good and bad rows and the per-row errors; PreviewImport shows the rows and
// CommitImport imports the good ones.
func (s *Service) UploadImport(ctx context.Context, companyID uuid.UUID, entity, fileName string, content []byte) (ImportJob, error) {
	var job ImportJob
	if len(content) == 0 {
		return job, apperr.Validation("empty_file", "the file is empty")
	}
	if len(content) > MaxImportBytes {
		return job, apperr.Validation("file_too_large", "the file is larger than %d MB", MaxImportBytes>>20)
	}
	if looksLikeExcel(content) {
		return job, apperr.Validation("not_csv", "this is an Excel file; save it as CSV (UTF-8) and upload that")
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		p, err := validateImport(ctx, tx, companyID, entity, string(content))
		if err != nil {
			return err
		}
		job = p.Job
		job.ID, job.CompanyID, job.Entity, job.Status, job.FileName = ids.New(), companyID, entity, "validated", nullStr(fileName)
		errs, _ := json.Marshal(job.Errors)
		_, err = tx.Exec(ctx, `
			INSERT INTO core.import_jobs (id, tenant_id, company_id, entity, file_name, content, status, total_rows, ok_rows, error_rows, errors, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, 'validated', $7, $8, $9, $10, $11)`,
			job.ID, id.TenantID, companyID, entity, job.FileName, string(content), job.TotalRows, job.OkRows, job.ErrorRows, errs, nullUUID(id.UserID))
		if err != nil {
			return err
		}
		return trail(ctx, tx, "core.import", job.ID, audit.ActionCreate, nil, map[string]any{"entity": entity, "file_name": fileName, "rows": job.TotalRows, "errors": job.ErrorRows}, "", nil)
	})
	return job, err
}

func looksLikeExcel(b []byte) bool {
	return len(b) > 4 && ((b[0] == 'P' && b[1] == 'K') || (b[0] == 0xD0 && b[1] == 0xCF && b[2] == 0x11 && b[3] == 0xE0))
}

// PreviewImport re-validates the stored file against the data as it is now and returns every row
// with its errors.
func (s *Service) PreviewImport(ctx context.Context, jobID uuid.UUID) (ImportPreview, error) {
	var p ImportPreview
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		job, content, err := loadImportJob(ctx, tx, jobID, false)
		if err != nil {
			return err
		}
		if job.Status == "committed" {
			p.Job = job
			return nil
		}
		if p, err = validateImport(ctx, tx, job.CompanyID, job.Entity, content); err != nil {
			return err
		}
		job.TotalRows, job.OkRows, job.ErrorRows, job.Errors = p.Job.TotalRows, p.Job.OkRows, p.Job.ErrorRows, p.Job.Errors
		p.Job = job
		return nil
	})
	return p, err
}

// CommitImport imports the rows that validate and skips the rest; the job keeps the errors of the
// skipped rows. Everything is written in one transaction. A job can be committed once.
func (s *Service) CommitImport(ctx context.Context, jobID uuid.UUID) (ImportJob, error) {
	var job ImportJob
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var content string
		var err error
		if job, content, err = loadImportJob(ctx, tx, jobID, true); err != nil {
			return err
		}
		if job.Status == "committed" {
			return apperr.Conflict("already_committed", "this import was already committed")
		}
		imp, err := importerFor(job.Entity)
		if err != nil {
			return err
		}
		p, err := validateImport(ctx, tx, job.CompanyID, job.Entity, content)
		if err != nil {
			return err
		}
		var rows []ImportRow
		var rowNos []int
		for _, r := range p.Rows {
			if len(r.Errors) == 0 {
				rows, rowNos = append(rows, r.Values), append(rowNos, r.Row)
			}
		}
		errs := p.Job.Errors
		failed := map[int]bool{}
		if len(rows) > 0 {
			rowErrs, err := imp.Commit(ctx, tx, job.CompanyID, rows, rowNos)
			if err != nil {
				return err
			}
			for _, e := range rowErrs {
				errs = append(errs, e)
				failed[e.Row] = true
			}
		}
		sort.SliceStable(errs, func(a, b int) bool { return errs[a].Row < errs[b].Row })
		now := time.Now().UTC()
		job.Status, job.TotalRows, job.Errors, job.CommittedAt = "committed", p.Job.TotalRows, errs, &now
		job.OkRows = len(rows) - len(failed)
		job.ErrorRows = job.TotalRows - job.OkRows
		ej, _ := json.Marshal(errs)
		_, err = tx.Exec(ctx, `
			UPDATE core.import_jobs SET status = 'committed', total_rows = $2, ok_rows = $3, error_rows = $4, errors = $5, committed_at = $6 WHERE id = $1`,
			jobID, job.TotalRows, job.OkRows, job.ErrorRows, ej, now)
		if err != nil {
			return err
		}
		return trail(ctx, tx, "core.import", jobID, audit.ActionPost, nil, map[string]any{"entity": job.Entity, "ok_rows": job.OkRows, "error_rows": job.ErrorRows},
			EventImportCommitted, map[string]any{"import_id": jobID, "entity": job.Entity, "ok_rows": job.OkRows})
	})
	return job, err
}

// savepoint runs fn in a nested transaction so one bad row does not poison the import.
func savepoint(ctx context.Context, tx pgx.Tx, fn func(tx pgx.Tx) error) error {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return err
	}
	if err := fn(sp); err != nil {
		_ = sp.Rollback(ctx)
		return err
	}
	return sp.Commit(ctx)
}

func rowErr(row int, err error) ImportError {
	var ae *apperr.Error
	if errors.As(err, &ae) {
		return ImportError{Row: row, Message: ae.Detail}
	}
	return ImportError{Row: row, Message: "could not be saved: " + err.Error()}
}

func optDec(row ImportRow, col string, errs map[string]string) (dec.Decimal, bool) {
	s := strings.ReplaceAll(row[col], ",", "")
	if s == "" {
		return dec.Zero, false
	}
	d, err := parseDec(s)
	if err != nil {
		errs[col] = "is not a number"
		return dec.Zero, false
	}
	if d.IsNegative() {
		errs[col] = "cannot be negative"
		return dec.Zero, false
	}
	return d, true
}

// ---- items ----

// itemImporter imports simple items. Columns: name (required), code, barcode, unit, cost_price,
// sale_price, category, reorder_level.
type itemImporter struct{}

func (itemImporter) Columns() ([]string, []string) {
	return []string{"name"}, []string{"code", "barcode", "unit", "cost_price", "sale_price", "category", "reorder_level"}
}

func (itemImporter) Validate(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, row ImportRow, seen map[string]bool) map[string]string {
	errs := map[string]string{}
	if row["name"] == "" {
		errs["name"] = "is required"
	}
	if u := row["unit"]; u != "" {
		if _, err := UomID(ctx, tx, u); err != nil {
			errs["unit"] = "unit " + u + " does not exist"
		}
	}
	optDec(row, "cost_price", errs)
	optDec(row, "sale_price", errs)
	optDec(row, "reorder_level", errs)
	check := func(col, table, column string) {
		v := row[col]
		if v == "" {
			return
		}
		if seen[col+":"+v] {
			errs[col] = v + " appears more than once in the file"
			return
		}
		seen[col+":"+v] = true
		var n int
		q := `SELECT count(*) FROM ` + table + ` WHERE company_id = $1 AND ` + column + ` = $2`
		if table == "inventory.items" {
			q += ` AND deleted_at IS NULL`
		}
		if err := tx.QueryRow(ctx, q, companyID, v).Scan(&n); err != nil {
			errs[col] = "could not be checked"
		} else if n > 0 {
			errs[col] = v + " is already used by another item"
		}
	}
	check("code", "inventory.items", "code")
	check("barcode", "inventory.item_barcodes", "barcode")
	return errs
}

func (itemImporter) Commit(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, rows []ImportRow, rowNos []int) ([]ImportError, error) {
	var out []ImportError
	cats := map[string]uuid.UUID{}
	for i, row := range rows {
		err := savepoint(ctx, tx, func(tx pgx.Tx) error {
			none := map[string]string{}
			in := ItemInput{CompanyID: companyID, Code: row["code"], Name: row["name"], Barcode: row["barcode"], Uom: row["unit"]}
			in.CostPrice, _ = optDec(row, "cost_price", none)
			in.SalePrice, _ = optDec(row, "sale_price", none)
			if rl, ok := optDec(row, "reorder_level", none); ok {
				in.ReorderLevel = &rl
			}
			if c := row["category"]; c != "" {
				key := strings.ToLower(c)
				catID, ok := cats[key]
				if !ok {
					err := tx.QueryRow(ctx, `
						SELECT id FROM inventory.item_categories WHERE company_id = $1 AND deleted_at IS NULL AND (lower(name) = $2 OR lower(code) = $2)
						ORDER BY path LIMIT 1`, companyID, key).Scan(&catID)
					if err == pgx.ErrNoRows {
						var cat Category
						if cat, err = CreateCategoryTx(ctx, tx, CategoryInput{CompanyID: companyID, Name: c}); err == nil {
							catID = cat.ID
						}
					}
					if err != nil {
						return err
					}
				}
				in.CategoryID = catID
				cats[key] = catID
			}
			_, err := CreateItemTx(ctx, tx, in)
			return mapDBError(err, "item "+row["name"])
		})
		if err != nil {
			// A category created inside the rolled-back savepoint is gone again.
			delete(cats, strings.ToLower(row["category"]))
			out = append(out, rowErr(rowNos[i], err))
		}
	}
	return out, nil
}

// ---- opening stock ----

// openingImporter imports opening stock as one posted opening-stock document.
// Columns: item_code, qty, unit_cost (required), lot_no, expiry_date (YYYY-MM-DD), warehouse (code;
// default: the company's first warehouse), date (YYYY-MM-DD; default: today).
type openingImporter struct{}

func (openingImporter) Columns() ([]string, []string) {
	return []string{"item_code", "qty", "unit_cost"}, []string{"lot_no", "expiry_date", "warehouse", "date"}
}

func (openingImporter) Validate(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, row ImportRow, seen map[string]bool) map[string]string {
	errs := map[string]string{}
	code := row["item_code"]
	if code == "" {
		errs["item_code"] = "is required"
	} else {
		var itemType, tracking string
		err := tx.QueryRow(ctx, `SELECT item_type, tracking FROM inventory.items WHERE company_id = $1 AND code = $2 AND deleted_at IS NULL`, companyID, code).Scan(&itemType, &tracking)
		switch {
		case err == pgx.ErrNoRows:
			errs["item_code"] = "item " + code + " does not exist"
		case err != nil:
			errs["item_code"] = "could not be checked"
		case !(Item{ItemType: itemType}).Stocked():
			errs["item_code"] = "item " + code + " does not hold stock"
		case tracking == "serial":
			errs["item_code"] = "serial-tracked items cannot be imported as opening stock"
		}
		key := "line:" + code + "|" + row["lot_no"] + "|" + row["warehouse"]
		if seen[key] {
			errs["item_code"] = code + " appears more than once for the same lot and warehouse"
		}
		seen[key] = true
	}
	if q, ok := optDec(row, "qty", errs); errs["qty"] == "" && (!ok || !q.IsPositive()) {
		errs["qty"] = "must be more than zero"
	}
	if _, ok := optDec(row, "unit_cost", errs); errs["unit_cost"] == "" && !ok {
		errs["unit_cost"] = "is required"
	}
	for _, col := range []string{"expiry_date", "date"} {
		if d := row[col]; d != "" {
			if _, err := time.Parse("2006-01-02", d); err != nil {
				errs[col] = "must be a date like 2027-01-31"
			}
		}
	}
	if w := row["warehouse"]; w != "" {
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM core.warehouses WHERE company_id = $1 AND code = $2`, companyID, w).Scan(&n); err != nil || n == 0 {
			errs["warehouse"] = "warehouse " + w + " does not exist"
		}
	}
	return errs
}

func (openingImporter) Commit(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, rows []ImportRow, rowNos []int) ([]ImportError, error) {
	// One document per warehouse and date. The documents post stock moves and journals, and a
	// journal can only get its lines in the transaction that created it (acct.journal_line_guard
	// compares with the top-level transaction id), so they are not wrapped in savepoints: a document
	// that fails aborts the whole import, and the error names its rows.
	type key struct {
		warehouse string
		date      string
	}
	groups := map[key][]int{}
	var order []key
	for i, row := range rows {
		k := key{row["warehouse"], row["date"]}
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], i)
	}
	for _, k := range order {
		idx := groups[k]
		err := func() error {
			in := AdjustInput{CompanyID: companyID, Notes: "Imported opening stock"}
			q := `SELECT id FROM core.warehouses WHERE company_id = $1 AND ($2 = '' OR code = $2) ORDER BY created_at, code LIMIT 1`
			if err := tx.QueryRow(ctx, q, companyID, k.warehouse).Scan(&in.WarehouseID); err != nil {
				if err == pgx.ErrNoRows {
					return apperr.Validation("warehouse_required", "the company has no warehouse")
				}
				return err
			}
			now := time.Now().UTC()
			in.Date = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
			if k.date != "" {
				in.Date, _ = time.Parse("2006-01-02", k.date)
			}
			none := map[string]string{}
			for _, i := range idx {
				row := rows[i]
				var l AdjustLine
				if err := tx.QueryRow(ctx, `SELECT id FROM inventory.items WHERE company_id = $1 AND code = $2 AND deleted_at IS NULL`, companyID, row["item_code"]).Scan(&l.ItemID); err != nil {
					return err
				}
				l.Qty, _ = optDec(row, "qty", none)
				cost, _ := optDec(row, "unit_cost", none)
				l.UnitCost, l.LotNo = &cost, row["lot_no"]
				if d := row["expiry_date"]; d != "" {
					t, _ := time.Parse("2006-01-02", d)
					l.ExpiryDate = &t
				}
				in.Lines = append(in.Lines, l)
			}
			_, err := OpeningStockTx(ctx, tx, in)
			return err
		}()
		if err != nil {
			nos := make([]string, len(idx))
			for j, i := range idx {
				nos[j] = strconv.Itoa(rowNos[i])
			}
			detail := err.Error()
			var ae *apperr.Error
			if errors.As(err, &ae) {
				detail = ae.Detail
			}
			return nil, &apperr.Error{Status: 422, Code: "import_failed", Title: "Import failed",
				Detail: "rows " + strings.Join(nos, ", ") + " could not be posted (" + detail + "); nothing was imported"}
		}
	}
	return nil, nil
}
