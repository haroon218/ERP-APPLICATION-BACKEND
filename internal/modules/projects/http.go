package projects

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

// Mount registers the project routes under /projects. It satisfies httpx.Module.
func Mount(r chi.Router, d httpx.Deps) {
	r.Mount("/projects", (&Service{Pool: d.Pool}).Routes())
}

func companyOf(r *http.Request) uuid.UUID {
	id, _ := tenancy.From(r.Context())
	return id.CompanyID
}

func pathID(r *http.Request) (uuid.UUID, error) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		return uuid.Nil, apperr.NotFound("project")
	}
	return id, nil
}

// get builds a handler without a body.
func get(fn func(r *http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		out, err := fn(r)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		httpx.JSON(w, http.StatusOK, out)
	}
}

// Routes: projects.project.* for the project and its bill of quantities, projects.entry.* for what
// happens on it.
func (s *Service) Routes() chi.Router {
	r := chi.NewRouter()
	r.Use(auth.RequireCompany)

	r.With(auth.Require("projects.project.view")).Get("/", get(func(r *http.Request) (any, error) {
		rows, err := s.List(r.Context(), companyOf(r), r.URL.Query().Get("status"))
		return httpx.Page[Project]{Items: rows}, err
	}))
	r.With(auth.Require("projects.project.create")).Post("/", func(w http.ResponseWriter, r *http.Request) {
		var in ProjectInput
		if err := httpx.Decode(w, r, &in); err != nil {
			httpx.Error(w, r, err)
			return
		}
		in.CompanyID = companyOf(r)
		out, err := s.Create(r.Context(), in)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		httpx.JSON(w, http.StatusCreated, out)
	})
	// Entries of every project (a timesheet list, all subcontractor bills...): ?project_id=&kind=&cursor=&limit=.
	r.With(auth.Require("projects.entry.view")).Get("/entries", get(func(r *http.Request) (any, error) {
		f := EntryFilter{CompanyID: companyOf(r), Kind: r.URL.Query().Get("kind")}
		var err error
		if f.ProjectID, err = httpx.QueryUUID(r, "project_id"); err != nil {
			return nil, err
		}
		if f.Cursor, err = httpx.QueryUUID(r, "cursor"); err != nil {
			return nil, err
		}
		if f.Limit, err = httpx.Limit(r, 50, 200); err != nil {
			return nil, err
		}
		rows, next, err := s.ListEntries(r.Context(), f)
		page := httpx.Page[Entry]{Items: rows}
		if next != uuid.Nil {
			page.NextCursor = next.String()
		}
		return page, err
	}))
	r.With(auth.Require("projects.entry.view")).Get("/entries/{id}", get(func(r *http.Request) (any, error) {
		id, err := pathID(r)
		if err != nil {
			return nil, err
		}
		return s.GetEntry(r.Context(), companyOf(r), id)
	}))
	r.With(auth.Require("projects.project.view")).Get("/{id}", get(func(r *http.Request) (any, error) {
		id, err := pathID(r)
		if err != nil {
			return nil, err
		}
		return s.Get(r.Context(), companyOf(r), id)
	}))
	r.With(auth.Require("projects.project.edit")).Put("/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := pathID(r)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		var in ProjectInput
		if err := httpx.Decode(w, r, &in); err != nil {
			httpx.Error(w, r, err)
			return
		}
		in.CompanyID = companyOf(r)
		out, err := s.Update(r.Context(), id, in)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		httpx.JSON(w, http.StatusOK, out)
	})
	r.With(auth.Require("projects.entry.create")).Post("/{id}/entries", func(w http.ResponseWriter, r *http.Request) {
		id, err := pathID(r)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		var in EntryInput
		if err := httpx.Decode(w, r, &in); err != nil {
			httpx.Error(w, r, err)
			return
		}
		in.CompanyID, in.ProjectID = companyOf(r), id
		out, err := s.AddEntry(r.Context(), in)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		httpx.JSON(w, http.StatusCreated, out)
	})
	return r
}
