package reports

import (
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

// companyOf is the active company of the request (auth.RequireCompany guarantees one).
func companyOf(r *http.Request) uuid.UUID {
	id, _ := tenancy.From(r.Context())
	return id.CompanyID
}

// Mount registers the report routes under /reports, plus /dashboards/owner (the path the web
// dashboard calls). It satisfies httpx.Module. Every route needs an active company.
//
// List reports answer JSON pages ({items, next_cursor, totals}) with ?cursor=&limit=, or the whole
// report as CSV (?format=csv) or XLSX (?format=xlsx); exports need reports.export as well.
func Mount(r chi.Router, d httpx.Deps) {
	s := &Service{Pool: d.Pool, Cache: d.Cache}
	r.Mount("/reports", s.Routes())
	alias := chi.NewRouter()
	alias.Use(auth.RequireCompany)
	alias.With(auth.Require(PermExec)).Get("/owner", s.handleDashboard)
	s.mountRoleDashboards(alias, "")
	r.Mount("/dashboards", alias)
}

// mountRoleDashboards adds the cashier, storekeeper and accountant dashboards (role_dashboards.go)
// to a dashboards router, each behind the report permission of its role.
func (s *Service) mountRoleDashboards(r chi.Router, prefix string) {
	r.With(auth.Require(PermPOS)).Get(prefix+"/cashier", s.handleCashierDashboard)
	r.With(auth.Require(PermInventory)).Get(prefix+"/storekeeper", s.handleStorekeeperDashboard)
	r.With(auth.Require(PermAcct)).Get(prefix+"/accountant", s.handleAccountantDashboard)
}

// Routes returns the /reports router.
func (s *Service) Routes() chi.Router {
	r := chi.NewRouter()
	r.Use(auth.RequireCompany)

	r.With(auth.Require(PermExec)).Get("/dashboards/owner", s.handleDashboard)
	s.mountRoleDashboards(r, "/dashboards")
	r.With(auth.Require(PermInventory)).Get("/items/{id}/story", s.handleItemStory)
	r.With(auth.Authenticated).Get("/catalog", func(w http.ResponseWriter, r *http.Request) { httpx.JSON(w, http.StatusOK, Catalog(r.Context())) })

	list := func(path, id string) {
		r.With(auth.Require(catalog[id].Permission)).Get(path, s.listHandler(func(*http.Request) string { return id }))
	}
	list("/stock", "stock.on_hand")
	list("/stock/valuation", "stock.valuation")
	list("/stock/movement", "stock.movement")
	list("/stock/expiry", "stock.expiry")
	list("/stock/slow", "stock.slow")
	list("/stock/reorder", "stock.reorder")
	list("/purchases/by-vendor", "purchases.by_vendor")
	list("/purchases/by-item", "purchases.by_item")
	list("/purchases/price-history", "purchases.price_history")
	r.With(auth.Require(PermSales)).Get("/sales/by/{dimension}", s.listHandler(func(r *http.Request) string {
		return "sales.by_" + strings.ReplaceAll(chi.URLParam(r, "dimension"), "-", "_")
	}))
	r.With(auth.Require(PermSales)).Get("/sales/heatmap", s.handleHeatmap)
	// Any catalog report by id (the permission is checked against the report).
	r.Get("/run/{report}", s.listHandler(func(r *http.Request) string { return chi.URLParam(r, "report") }))

	// Schedules.
	r.Route("/schedules", func(r chi.Router) {
		r.Use(auth.Require(PermSchedule))
		r.Get("/", s.handleListSchedules)
		r.Post("/", s.handleCreateSchedule)
		r.Get("/{id}", s.handleGetSchedule)
		r.Put("/{id}", s.handleUpdateSchedule)
		r.Delete("/{id}", s.handleDeleteSchedule)
		r.Get("/{id}/runs", s.handleListRuns)
	})
	r.With(auth.Require(PermSchedule)).Get("/runs/{id}/output", s.handleRunOutput)

	// Saved views and consolidated (multi-company) reports.
	s.mountViews(r.With(auth.Authenticated)) // saved views are the caller's own
	s.mountConsolidated(r)

	// One report's definition (filters, groupings, drill-down, checks). Static paths above win.
	r.Get("/{report}", s.handleDefinition)
	return r
}

func (s *Service) handleDashboard(w http.ResponseWriter, r *http.Request) {
	rg, err := ParamsFrom(r.URL.Query()).rangeOf()
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	out, err := s.Dashboard(r.Context(), companyOf(r), rg)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

func (s *Service) handleItemStory(w http.ResponseWriter, r *http.Request) {
	p := ParamsFrom(r.URL.Query())
	f := StoryFilter{CompanyID: companyOf(r)}
	var err error
	if f.ItemID, err = httpx.PathUUID(r, "id"); err == nil {
		if f.LotID, err = p.uuid("lot_id"); err == nil {
			if f.From, err = p.date("from"); err == nil {
				f.To, err = p.date("to")
			}
		}
	}
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	out, err := s.ItemStory(r.Context(), f)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

func (s *Service) handleHeatmap(w http.ResponseWriter, r *http.Request) {
	f, err := salesFilterFrom(ParamsFrom(r.URL.Query()))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	f.CompanyID = companyOf(r)
	out, err := s.SalesHeatmap(r.Context(), f)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

// pagingKeys are query parameters that are not report filters.
var pagingKeys = []string{"cursor", "limit", "format"}

// listHandler serves one catalog report as a JSON page or, with ?format=csv or ?format=xlsx, as a
// streamed file.
func (s *Service) listHandler(reportID func(*http.Request) string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := reportID(r)
		p := ParamsFrom(r.URL.Query())
		format := strings.ToLower(p.str("format"))
		for _, k := range pagingKeys {
			delete(p, k)
		}
		switch format {
		case "", "json":
		case "csv", "xlsx":
			s.serveExport(w, r, id, p, format)
			return
		default:
			httpx.Error(w, r, apperr.Validation("invalid_format", "Format must be json, csv or xlsx."))
			return
		}
		limit, err := httpx.Limit(r, defaultLimit, maxLimit)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		out, err := s.RunPage(r.Context(), id, p, PageReq{Cursor: r.URL.Query().Get("cursor"), Limit: limit})
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		httpx.JSON(w, http.StatusOK, out)
	}
}

// lazyWriter sends the file headers on the first write, so an error before any output is still a
// normal problem response.
type lazyWriter struct {
	w           http.ResponseWriter
	name        string
	contentType string // default text/csv
	started     bool
}

func (l *lazyWriter) Write(b []byte) (int, error) {
	if !l.started {
		l.started = true
		h := l.w.Header()
		ct := l.contentType
		if ct == "" {
			ct = "text/csv; charset=utf-8"
		}
		h.Set("Content-Type", ct)
		h.Set("Content-Disposition", `attachment; filename="`+l.name+`"`)
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		l.w.WriteHeader(http.StatusOK)
	}
	return l.w.Write(b)
}

func (s *Service) serveExport(w http.ResponseWriter, r *http.Request, id string, p Params, format string) {
	name := strings.ReplaceAll(id, ".", "-") + "-" + time.Now().UTC().Format("20060102") + "." + format
	lw := &lazyWriter{w: w, name: name}
	flush := func() {
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	write := s.WriteCSV
	if format == "xlsx" {
		lw.contentType, write = XLSXContentType, s.WriteXLSX
	}
	n, err := write(r.Context(), lw, flush, id, p)
	if err != nil {
		if !lw.started {
			httpx.Error(w, r, err)
			return
		}
		// Headers are gone: the file is cut short. Log it; the client sees a truncated download.
		slog.ErrorContext(r.Context(), "export failed mid-stream", "report", id, "format", format, "rows", n, "error", err)
	}
	if !lw.started { // an empty report still sends its header row
		_, _ = lw.Write(nil)
	}
}

// ---- schedules ----

func pageReq(r *http.Request) (PageReq, error) {
	limit, err := httpx.Limit(r, defaultLimit, maxLimit)
	return PageReq{Cursor: r.URL.Query().Get("cursor"), Limit: limit}, err
}

func (s *Service) handleListSchedules(w http.ResponseWriter, r *http.Request) {
	pg, err := pageReq(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	out, err := s.ListSchedules(r.Context(), companyOf(r), pg)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

func (s *Service) handleCreateSchedule(w http.ResponseWriter, r *http.Request) {
	var in ScheduleInput
	if err := httpx.Decode(w, r, &in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	out, err := s.CreateSchedule(r.Context(), companyOf(r), in)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, out)
}

func (s *Service) handleGetSchedule(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	out, err := s.GetSchedule(r.Context(), id)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

func (s *Service) handleUpdateSchedule(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	var in ScheduleInput
	if err := httpx.Decode(w, r, &in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	out, err := s.UpdateSchedule(r.Context(), id, in)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

func (s *Service) handleDeleteSchedule(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := s.DeleteSchedule(r.Context(), id); err != nil {
		httpx.Error(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) handleListRuns(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	pg, err := pageReq(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	out, err := s.ListRuns(r.Context(), id, pg)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

func (s *Service) handleRunOutput(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	run, output, err := s.RunOutput(r.Context(), id)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if run.Status != "done" {
		httpx.Error(w, r, apperr.Conflict("run_not_done", "This run has no output (status %s).", run.Status))
		return
	}
	lw := &lazyWriter{w: w, name: strings.ReplaceAll(run.ReportID, ".", "-") + "-" + run.StartedAt.UTC().Format("20060102-1504") + ".csv"}
	_, _ = lw.Write([]byte(output))
}
