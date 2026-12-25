package acct

import (
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// ReasonInput says why something is taken back.
type ReasonInput struct {
	Reason string `json:"reason"`
}

// DepreciationInput picks the month of a depreciation run: "2027-01", or any date in it.
type DepreciationInput struct {
	Month string `json:"month"`
}

func parseMonth(s string) (time.Time, error) {
	if t, err := time.Parse("2006-01", s); err == nil {
		return t, nil
	}
	if d, err := ParseDate(s); err == nil && !d.IsZero() {
		return monthStart(d.Time), nil
	}
	e := apperr.Validation("invalid_month", "Give the month as YYYY-MM.")
	e.Fields = map[string]string{"month": "expected YYYY-MM"}
	return time.Time{}, e
}

// assetRoutes adds the fixed assets under /acct/fixed-assets. Every permission is acct.fixed_asset.*,
// which the module switch fixed_assets owns: with the module off each of these answers 403.
func (s *Service) assetRoutes(r chi.Router) {
	r.With(auth.Require(PermAssetView)).Get("/categories", get(func(r *http.Request) (any, error) {
		items, err := s.ListAssetCategories(r.Context(), companyOf(r))
		return httpx.Page[AssetCategory]{Items: items}, err
	}))
	r.With(auth.Require(PermAssetCreate)).Post("/categories", post(http.StatusCreated, func(r *http.Request, in AssetCategoryInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.SaveAssetCategory(r.Context(), uuid.Nil, in)
	}))
	r.With(auth.Require(PermAssetEdit)).Put("/categories/{id}", post(http.StatusOK, func(r *http.Request, in AssetCategoryInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.CompanyID = companyOf(r)
		return s.SaveAssetCategory(r.Context(), id, in)
	}))

	r.With(auth.Require(PermAssetView)).Get("/register", get(func(r *http.Request) (any, error) {
		asOf, err := queryDateOr(r, "as_of")
		if err != nil {
			return nil, err
		}
		return s.AssetRegister(r.Context(), companyOf(r), asOf)
	}))

	r.With(auth.Require(PermAssetView)).Get("/depreciation/preview", get(func(r *http.Request) (any, error) {
		m, err := parseMonth(r.URL.Query().Get("month"))
		if err != nil {
			return nil, err
		}
		return s.PreviewDepreciation(r.Context(), companyOf(r), m)
	}))
	r.With(auth.Require(PermAssetView)).Get("/depreciation/runs", get(func(r *http.Request) (any, error) {
		limit, err := httpx.Limit(r, 50, 200)
		if err != nil {
			return nil, err
		}
		after, err := httpx.QueryUUID(r, "cursor")
		if err != nil {
			return nil, err
		}
		items, next, err := s.ListDepreciationRuns(r.Context(), companyOf(r), after, limit)
		return idPage(items, next), err
	}))
	r.With(auth.Require(PermAssetPost)).Post("/depreciation/runs", post(http.StatusCreated, func(r *http.Request, in DepreciationInput) (any, error) {
		m, err := parseMonth(in.Month)
		if err != nil {
			return nil, err
		}
		return s.RunDepreciation(r.Context(), companyOf(r), m)
	}))
	r.With(auth.Require(PermAssetView)).Get("/depreciation/runs/{id}", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.GetDepreciationRun(r.Context(), companyOf(r), id)
	}))
	r.With(auth.Require(PermAssetCancel)).Post("/depreciation/runs/{id}/undo", post(http.StatusOK, func(r *http.Request, in ReasonInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.UndoDepreciation(r.Context(), companyOf(r), id, in.Reason)
	}))

	r.With(auth.Require(PermAssetView)).Get("/", get(func(r *http.Request) (any, error) {
		q := r.URL.Query()
		f := AssetFilter{CompanyID: companyOf(r), Status: q.Get("status"), Q: q.Get("q")}
		var err error
		if f.CategoryID, err = httpx.QueryUUID(r, "category_id"); err != nil {
			return nil, err
		}
		if f.After, err = httpx.QueryUUID(r, "cursor"); err != nil {
			return nil, err
		}
		if f.Limit, err = httpx.Limit(r, 50, 200); err != nil {
			return nil, err
		}
		items, next, err := s.ListAssets(r.Context(), f)
		return idPage(items, next), err
	}))
	r.With(auth.Require(PermAssetCreate)).Post("/", post(http.StatusCreated, func(r *http.Request, in AssetInput) (any, error) {
		in.CompanyID = companyOf(r)
		if who, _ := tenancy.From(r.Context()); !in.Draft && !who.Can(PermAssetPost) {
			return nil, apperr.Forbidden("forbidden", "You may save this asset as a draft; posting it needs the permission %s.", PermAssetPost)
		}
		return s.AddAsset(r.Context(), in)
	}))
	r.With(auth.Require(PermAssetView)).Get("/{id}", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.GetAsset(r.Context(), companyOf(r), id)
	}))
	r.With(auth.Require(PermAssetEdit)).Put("/{id}", post(http.StatusOK, func(r *http.Request, in AssetInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.CompanyID = companyOf(r)
		return s.UpdateAsset(r.Context(), id, in)
	}))
	// get: this action has no body.
	r.With(auth.Require(PermAssetPost)).Post("/{id}/post", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.PostAsset(r.Context(), companyOf(r), id)
	}))
	r.With(auth.Require(PermAssetCancel)).Post("/{id}/cancel", post(http.StatusOK, func(r *http.Request, in ReasonInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.CancelAsset(r.Context(), companyOf(r), id, in.Reason)
	}))
	r.With(auth.Require(PermAssetView)).Get("/{id}/disposal", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		date, err := queryDateOr(r, "date")
		if err != nil {
			return nil, err
		}
		proceeds := dec.Zero
		if v := r.URL.Query().Get("proceeds"); v != "" {
			if err := proceeds.UnmarshalText([]byte(v)); err != nil {
				return nil, fieldError("invalid_amount", "proceeds", "proceeds must be an amount; got "+strconv.Quote(v)+".")
			}
		}
		return s.PreviewDisposal(r.Context(), companyOf(r), id, DateOf(date), proceeds)
	}))
	r.With(auth.Require(PermAssetPost)).Post("/{id}/dispose", post(http.StatusOK, func(r *http.Request, in DisposalInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.CompanyID, in.AssetID = companyOf(r), id
		return s.DisposeAsset(r.Context(), in)
	}))
}

func idPage[T any](items []T, next uuid.UUID) httpx.Page[T] {
	p := httpx.Page[T]{Items: items}
	if next != uuid.Nil {
		p.NextCursor = next.String()
	}
	return p
}
