package reports

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
)

// Saved views (doc 13 §1.5): a user saves a catalog report's filters, visible columns, grouping
// and sort under a name, private or shared with the company. Relative ranges ("range":
// "this_month") stay relative and are resolved each time the view runs.
//
// Column, grouping and sort names are the report's column headers (the "columns" of
// GET /reports/catalog). The server applies the filters and, on CSV/XLSX export, the column choice
// and order; grouping and sort are kept for the viewer, which groups and sorts the rows it shows
// (the reports page in a fixed keyset order; ADR-0019).

// PermViewShare lets a user share a view with the company and edit or delete shared views of others.
const PermViewShare = "reports.view.share"

const viewScreenPrefix = "report:"

// Limits of a view's configuration.
const (
	maxViewParams  = 50
	maxViewGroupBy = 3
	maxViewSort    = 5
)

// SortKey sorts by one column.
type SortKey struct {
	Column string `json:"column"`
	Desc   bool   `json:"desc"`
}

// ViewConfig is what a view saves.
type ViewConfig struct {
	Params  Params    `json:"params"`
	Columns []string  `json:"columns"`  // visible columns in order; empty = all
	GroupBy []string  `json:"group_by"` // up to three grouping columns
	Sort    []SortKey `json:"sort"`
}

// SavedView is a named report configuration.
type SavedView struct {
	ID        uuid.UUID  `json:"id"`
	CompanyID uuid.UUID  `json:"company_id"`
	OwnerID   uuid.UUID  `json:"owner_id"`
	ReportID  string     `json:"report_id"`
	Name      string     `json:"name"`
	Config    ViewConfig `json:"config"`
	IsShared  bool       `json:"is_shared"`
	IsDefault bool       `json:"is_default"`
	Mine      bool       `json:"mine"`
	UpdatedAt time.Time  `json:"updated_at"`
	Version   int        `json:"version"`
}

// ViewInput creates or replaces a view.
type ViewInput struct {
	Name      string     `json:"name"`
	Config    ViewConfig `json:"config"`
	IsShared  bool       `json:"is_shared"`
	IsDefault bool       `json:"is_default"`
	Version   int        `json:"version"` // required on update
}

// ViewRun is one page of a report run through a saved view.
type ViewRun struct {
	View   SavedView `json:"view"`
	Params Params    `json:"params"` // the filters used: the view's, overridden by the request's
	Page   any       `json:"page"`
}

func me(ctx context.Context) (tenancy.Identity, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return id, tenancy.ErrNoIdentity
	}
	if id.UserID == uuid.Nil {
		return id, apperr.Validation("user_required", "Saved views belong to a signed-in user.")
	}
	return id, nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// validateView checks a view of report r and normalises the input.
func (s *Service) validateView(ctx context.Context, r *listReport, in *ViewInput) error {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || len(in.Name) > 200 {
		return apperr.Validation("invalid_name", "Give the view a name (at most 200 characters).")
	}
	if in.IsShared && !can(ctx, PermViewShare) {
		return apperr.Forbidden("forbidden", "You do not have permission %s to share a view.", PermViewShare)
	}
	c := &in.Config
	if c.Params == nil {
		c.Params = Params{}
	}
	if len(c.Params) > maxViewParams {
		return apperr.Validation("invalid_params", "At most %d filters.", maxViewParams)
	}
	for _, k := range pagingKeys {
		delete(c.Params, k)
	}
	header := r.header(c.Params)
	check := func(field string, cols []string, max int) ([]string, error) {
		if cols == nil {
			return []string{}, nil
		}
		if max > 0 && len(cols) > max {
			return nil, apperr.Validation("invalid_"+field, "At most %d %s columns.", max, strings.ReplaceAll(field, "_", " "))
		}
		seen := map[string]bool{}
		for _, col := range cols {
			if !contains(header, col) {
				return nil, apperr.Validation("invalid_"+field, "Report %s has no column %q.", r.ID, col)
			}
			if seen[col] {
				return nil, apperr.Validation("invalid_"+field, "Column %q is listed twice.", col)
			}
			seen[col] = true
		}
		return cols, nil
	}
	var err error
	if c.Columns, err = check("columns", c.Columns, 0); err != nil {
		return err
	}
	if c.GroupBy, err = check("group_by", c.GroupBy, maxViewGroupBy); err != nil {
		return err
	}
	if len(c.Sort) > maxViewSort {
		return apperr.Validation("invalid_sort", "At most %d sort columns.", maxViewSort)
	}
	sortCols := make([]string, len(c.Sort))
	for i, k := range c.Sort {
		sortCols[i] = k.Column
	}
	if _, err := check("sort", sortCols, maxViewSort); err != nil {
		return err
	}
	if c.Sort == nil {
		c.Sort = []SortKey{}
	}
	// Run one row so a bad filter is refused now, not when someone opens the view.
	if _, err := r.json(ctx, s, c.Params, PageReq{Limit: 1}); err != nil {
		return err
	}
	return nil
}

const viewCols = `id, company_id, owner_id, screen, name, config, is_shared, is_default, updated_at, version`

func scanView(userID uuid.UUID) func(pgx.CollectableRow) (SavedView, error) {
	return func(row pgx.CollectableRow) (SavedView, error) {
		var v SavedView
		var screen string
		err := row.Scan(&v.ID, &v.CompanyID, &v.OwnerID, &screen, &v.Name, &v.Config, &v.IsShared, &v.IsDefault, &v.UpdatedAt, &v.Version)
		v.ReportID = strings.TrimPrefix(screen, viewScreenPrefix)
		v.Mine = v.OwnerID == userID
		if v.Config.Params == nil {
			v.Config.Params = Params{}
		}
		return v, err
	}
}

func viewConflict(err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		return apperr.Conflict("duplicate_name", "You already have a view with this name for this report.")
	}
	return err
}

// clearDefault unsets the owner's other default view of the same report.
func clearDefault(ctx context.Context, tx pgx.Tx, v SavedView) error {
	_, err := tx.Exec(ctx, `UPDATE core.saved_views SET is_default = false
		WHERE company_id = $1 AND owner_id = $2 AND screen = $3 AND is_default AND id <> $4`,
		v.CompanyID, v.OwnerID, viewScreenPrefix+v.ReportID, v.ID)
	return err
}

// CreateView saves a view of a catalog report owned by the caller in the active company.
func (s *Service) CreateView(ctx context.Context, reportID string, in ViewInput) (SavedView, error) {
	var out SavedView
	who, err := me(ctx)
	if err != nil {
		return out, err
	}
	co, err := company(ctx, uuid.Nil)
	if err != nil {
		return out, err
	}
	r, err := lookup(reportID)
	if err != nil {
		return out, err
	}
	if !can(ctx, r.Permission) {
		return out, apperr.Forbidden("forbidden", "You do not have permission %s.", r.Permission)
	}
	if err := s.validateView(ctx, r, &in); err != nil {
		return out, err
	}
	newID := ids.New()
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		// The partial unique index allows one default per owner and report: clear the old one first.
		if in.IsDefault {
			if err := clearDefault(ctx, tx, SavedView{ID: newID, CompanyID: co, OwnerID: who.UserID, ReportID: r.ID}); err != nil {
				return err
			}
		}
		rows, err := tx.Query(ctx, `
			INSERT INTO core.saved_views (id, tenant_id, company_id, owner_id, screen, name, config, is_shared, is_default, created_by, updated_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $4, $4)
			RETURNING `+viewCols,
			newID, who.TenantID, co, who.UserID, viewScreenPrefix+r.ID, in.Name, in.Config, in.IsShared, in.IsDefault)
		if err != nil {
			return err
		}
		if out, err = pgx.CollectExactlyOneRow(rows, scanView(who.UserID)); err != nil {
			return viewConflict(err)
		}
		return audit.Write(ctx, tx, "core.saved_view", out.ID, "create", nil, out)
	})
	return out, err
}

// GetView reads a view the caller may see: their own, or a shared one, of a report they may run.
func (s *Service) GetView(ctx context.Context, viewID uuid.UUID) (SavedView, error) {
	var out SavedView
	who, err := me(ctx)
	if err != nil {
		return out, err
	}
	co, err := company(ctx, uuid.Nil)
	if err != nil {
		return out, err
	}
	err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+viewCols+` FROM core.saved_views
			WHERE id = $1 AND company_id = $2 AND (owner_id = $3 OR is_shared)`, viewID, co, who.UserID)
		if err != nil {
			return err
		}
		out, err = pgx.CollectExactlyOneRow(rows, scanView(who.UserID))
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.NotFound("The saved view")
		}
		return err
	})
	if err != nil {
		return out, err
	}
	r, ok := catalog[out.ReportID]
	if !ok || !can(ctx, r.Permission) {
		return SavedView{}, apperr.NotFound("The saved view")
	}
	return out, nil
}

// mayChange reports whether the caller may edit or delete v.
func mayChange(ctx context.Context, v SavedView) error {
	if v.Mine || (v.IsShared && can(ctx, PermViewShare)) {
		return nil
	}
	return apperr.Forbidden("forbidden", "Only the owner of this view, or a user with %s, can change it.", PermViewShare)
}

// UpdateView replaces a view's name and configuration (optimistic lock on version). Only the owner
// sets the default flag; another user with reports.view.share editing a shared view keeps it.
func (s *Service) UpdateView(ctx context.Context, viewID uuid.UUID, in ViewInput) (SavedView, error) {
	var out SavedView
	before, err := s.GetView(ctx, viewID)
	if err != nil {
		return out, err
	}
	if err := mayChange(ctx, before); err != nil {
		return out, err
	}
	if !before.Mine {
		in.IsDefault = before.IsDefault
	}
	// Un-sharing someone else's view would hide it from its owner's colleagues only; allow it, but a
	// view that stays shared still needs the share permission (checked in validateView).
	r, err := lookup(before.ReportID)
	if err != nil {
		return out, err
	}
	if err := s.validateView(ctx, r, &in); err != nil {
		return out, err
	}
	who, _ := tenancy.From(ctx)
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if in.IsDefault {
			if err := clearDefault(ctx, tx, before); err != nil {
				return err
			}
		}
		rows, err := tx.Query(ctx, `
			UPDATE core.saved_views SET name = $3, config = $4, is_shared = $5, is_default = $6,
				updated_at = now(), updated_by = $7, version = version + 1
			WHERE id = $1 AND version = $2
			RETURNING `+viewCols,
			viewID, in.Version, in.Name, in.Config, in.IsShared, in.IsDefault, who.UserID)
		if err != nil {
			return err
		}
		out, err = pgx.CollectExactlyOneRow(rows, scanView(who.UserID))
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.Conflict("version_conflict", "Someone else changed this view. Reload and try again.")
		}
		if err != nil {
			return viewConflict(err)
		}
		return audit.Write(ctx, tx, "core.saved_view", out.ID, "update", before, out)
	})
	return out, err
}

// DeleteView removes a view. Schedules that ran it keep their own saved filters.
func (s *Service) DeleteView(ctx context.Context, viewID uuid.UUID) error {
	before, err := s.GetView(ctx, viewID)
	if err != nil {
		return err
	}
	if err := mayChange(ctx, before); err != nil {
		return err
	}
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM core.saved_views WHERE id = $1`, viewID); err != nil {
			return err
		}
		return audit.Write(ctx, tx, "core.saved_view", viewID, "delete", before, nil)
	})
}

// ListViews lists the views the caller may see in the active company, by name: their own and the
// shared ones, of one report (reportID) or of every report they may run (reportID "").
func (s *Service) ListViews(ctx context.Context, reportID string, pg PageReq) (Page[SavedView], error) {
	var out Page[SavedView]
	who, err := me(ctx)
	if err != nil {
		return out, err
	}
	co, err := company(ctx, uuid.Nil)
	if err != nil {
		return out, err
	}
	var screens []string
	if reportID != "" {
		r, err := lookup(reportID)
		if err != nil {
			return out, err
		}
		if !can(ctx, r.Permission) {
			return out, apperr.Forbidden("forbidden", "You do not have permission %s.", r.Permission)
		}
		screens = []string{viewScreenPrefix + r.ID}
	} else {
		for _, ri := range Catalog(ctx) {
			screens = append(screens, viewScreenPrefix+ri.ID)
		}
	}
	var cur nameCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return out, err
	}
	limit := pg.limit()
	err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+viewCols+` FROM core.saved_views
			WHERE company_id = $1 AND screen = ANY($2) AND (owner_id = $3 OR is_shared)
			  AND (NOT $4 OR (name, id) > ($5, $6))
			ORDER BY name, id LIMIT $7`, co, screens, who.UserID, after, cur.Name, cur.ID, limit+1)
		if err != nil {
			return err
		}
		out.Items, err = pgx.CollectRows(rows, scanView(who.UserID))
		return err
	})
	if err != nil {
		return out, err
	}
	out.Items, out.NextCursor = paginate(out.Items, limit, func(x SavedView) any { return nameCursor{x.Name, x.ID} })
	return out, nil
}

// viewParams merges the view's filters with the request's (the request wins).
func viewParams(v SavedView, overrides Params) Params {
	p := Params{}
	for k, val := range v.Config.Params {
		p[k] = val
	}
	for k, val := range overrides {
		p[k] = val
	}
	for _, k := range pagingKeys {
		delete(p, k)
	}
	return p
}

// RunView runs one page of a view's report with the view's filters, overridden by overrides.
func (s *Service) RunView(ctx context.Context, viewID uuid.UUID, overrides Params, pg PageReq) (ViewRun, error) {
	v, err := s.GetView(ctx, viewID)
	if err != nil {
		return ViewRun{}, err
	}
	p := viewParams(v, overrides)
	page, err := s.RunPage(ctx, v.ReportID, p, pg)
	if err != nil {
		return ViewRun{}, err
	}
	return ViewRun{View: v, Params: p, Page: page}, nil
}

// ---- export column choice ----

type columnsKey struct{}

// withColumns makes an export under ctx write only these columns, in this order.
func withColumns(ctx context.Context, cols []string) context.Context {
	if len(cols) == 0 {
		return ctx
	}
	return context.WithValue(ctx, columnsKey{}, cols)
}

// projectSink passes on the chosen columns of each row.
type projectSink struct {
	inner exportSink
	cols  []string
	idx   []int
}

func projectFrom(ctx context.Context, sink exportSink) exportSink {
	cols, _ := ctx.Value(columnsKey{}).([]string)
	if len(cols) == 0 {
		return sink
	}
	return &projectSink{inner: sink, cols: cols}
}

func (p *projectSink) start(title string, header []string) error {
	pos := map[string]int{}
	for i, h := range header {
		pos[h] = i
	}
	var out []string
	for _, c := range p.cols {
		if i, ok := pos[c]; ok {
			p.idx = append(p.idx, i)
			out = append(out, c)
		}
	}
	if len(p.idx) == 0 { // none of the columns exist any more: write the whole report
		for i := range header {
			p.idx = append(p.idx, i)
		}
		out = header
	}
	return p.inner.start(title, out)
}

func (p *projectSink) rows(recs [][]string) error {
	out := make([][]string, len(recs))
	for r, rec := range recs {
		row := make([]string, len(p.idx))
		for j, i := range p.idx {
			if i < len(rec) {
				row[j] = rec[i]
			}
		}
		out[r] = row
	}
	return p.inner.rows(out)
}

func (p *projectSink) close() error { return p.inner.close() }

// ---- HTTP ----

func (s *Service) mountViews(r chi.Router) {
	r.Get("/views", s.handleListViews)
	r.Get("/views/{id}", s.handleGetView)
	r.Put("/views/{id}", s.handleUpdateView)
	r.Delete("/views/{id}", s.handleDeleteView)
	r.Get("/views/{id}/run", s.handleRunView)
	r.Get("/{report}/views", s.handleListViews)
	r.Post("/{report}/views", s.handleCreateView)
}

func (s *Service) handleListViews(w http.ResponseWriter, r *http.Request) {
	pg, err := pageReq(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	out, err := s.ListViews(r.Context(), chi.URLParam(r, "report"), pg)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

func (s *Service) handleCreateView(w http.ResponseWriter, r *http.Request) {
	var in ViewInput
	if err := httpx.Decode(w, r, &in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	out, err := s.CreateView(r.Context(), chi.URLParam(r, "report"), in)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, out)
}

func (s *Service) handleGetView(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	out, err := s.GetView(r.Context(), id)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

func (s *Service) handleUpdateView(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	var in ViewInput
	if err := httpx.Decode(w, r, &in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	out, err := s.UpdateView(r.Context(), id, in)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

func (s *Service) handleDeleteView(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := s.DeleteView(r.Context(), id); err != nil {
		httpx.Error(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleRunView runs a view as a JSON page ({view, params, page}) or, with ?format=csv|xlsx, exports
// the whole report with the view's filters and columns. Other query parameters override filters.
func (s *Service) handleRunView(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	q := ParamsFrom(r.URL.Query())
	format := strings.ToLower(q.str("format"))
	switch format {
	case "", "json":
		pg, err := pageReq(r)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		out, err := s.RunView(r.Context(), id, q, pg)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		httpx.JSON(w, http.StatusOK, out)
	case "csv", "xlsx":
		v, err := s.GetView(r.Context(), id)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		ctx := withColumns(r.Context(), v.Config.Columns)
		s.serveExport(w, r.WithContext(ctx), v.ReportID, viewParams(v, q), format)
	default:
		httpx.Error(w, r, apperr.Validation("invalid_format", "Format must be json, csv or xlsx."))
	}
}
