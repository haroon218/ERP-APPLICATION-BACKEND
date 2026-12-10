package parties

import (
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/tenancy"
)

type handler func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error)

// h guards a handler with auth.Require(perm) and writes its result as JSON or the error as a problem.
func h(perm string, fn handler) http.HandlerFunc {
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _ := tenancy.From(r.Context())
		status, body, err := fn(w, r, id)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		if status == http.StatusNoContent {
			w.WriteHeader(status)
			return
		}
		httpx.JSON(w, status, body)
	})
	return auth.Require(perm)(inner).ServeHTTP
}

func queryBool(r *http.Request, key string) *bool {
	s := r.URL.Query().Get(key)
	if s == "" {
		return nil
	}
	b, err := strconv.ParseBool(s)
	if err != nil {
		return nil
	}
	return &b
}

// Mount registers /core/parties (customers and vendors), /core/customer-groups and
// /core/payment-terms (docs/16). Every route needs X-Company-Id.
func Mount(r chi.Router, d httpx.Deps) {
	s := &Service{Pool: d.Pool}
	r.Group(func(r chi.Router) {
		r.Use(auth.RequireCompany)
		s.mount(r)
	})
}

func (s *Service) mount(r chi.Router) {
	r.Get("/core/parties", h("core.party.view", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		q := r.URL.Query()
		limit, err := httpx.Limit(r, 50, 200)
		if err != nil {
			return 0, nil, err
		}
		f := Filter{CompanyID: id.CompanyID, Query: q.Get("q"), IsCustomer: queryBool(r, "is_customer"), IsVendor: queryBool(r, "is_vendor"),
			Deleted: q.Get("deleted") == "true", Limit: limit, Cursor: q.Get("cursor")}
		if f.GroupID, err = httpx.QueryUUID(r, "customer_group_id"); err != nil {
			return 0, nil, err
		}
		page, err := s.List(r.Context(), f)
		return http.StatusOK, page, err
	}))
	r.Post("/core/parties", h("core.party.create", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		var in Input
		if err := httpx.Decode(w, r, &in); err != nil {
			return 0, nil, err
		}
		in.CompanyID = id.CompanyID
		p, err := s.Create(r.Context(), in)
		return http.StatusCreated, p, err
	}))
	r.Route("/core/parties/{id}", func(r chi.Router) {
		r.Get("/", h("core.party.view", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
			partyID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			p, err := s.Get(r.Context(), partyID)
			return http.StatusOK, p, err
		}))
		r.Patch("/", h("core.party.edit", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
			partyID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			var in Patch
			if err := httpx.Decode(w, r, &in); err != nil {
				return 0, nil, err
			}
			p, err := s.Update(r.Context(), partyID, in)
			return http.StatusOK, p, err
		}))
		r.Delete("/", h("core.party.delete", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
			partyID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			version, _ := strconv.Atoi(r.URL.Query().Get("version"))
			return http.StatusNoContent, nil, s.Delete(r.Context(), partyID, version)
		}))
		r.Post("/restore", h("core.party.delete", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
			partyID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			if err := s.Restore(r.Context(), partyID); err != nil {
				return 0, nil, err
			}
			p, err := s.Get(r.Context(), partyID)
			return http.StatusOK, p, err
		}))
		r.Post("/addresses", h("core.party.edit", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
			partyID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			var a Address
			if err := httpx.Decode(w, r, &a); err != nil {
				return 0, nil, err
			}
			a, err = s.AddAddress(r.Context(), partyID, a)
			return http.StatusCreated, a, err
		}))
		r.Delete("/addresses/{address_id}", h("core.party.edit", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
			partyID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			addressID, err := httpx.PathUUID(r, "address_id")
			if err != nil {
				return 0, nil, err
			}
			return http.StatusNoContent, nil, s.RemoveAddress(r.Context(), partyID, addressID)
		}))
		r.Post("/contacts", h("core.party.edit", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
			partyID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			var c Contact
			if err := httpx.Decode(w, r, &c); err != nil {
				return 0, nil, err
			}
			c, err = s.AddContact(r.Context(), partyID, c)
			return http.StatusCreated, c, err
		}))
		r.Delete("/contacts/{contact_id}", h("core.party.edit", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
			partyID, err := httpx.PathUUID(r, "id")
			if err != nil {
				return 0, nil, err
			}
			contactID, err := httpx.PathUUID(r, "contact_id")
			if err != nil {
				return 0, nil, err
			}
			return http.StatusNoContent, nil, s.RemoveContact(r.Context(), partyID, contactID)
		}))
	})

	r.Get("/core/customer-groups", h("core.customer.view", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		rows, err := s.ListCustomerGroups(r.Context(), id.CompanyID)
		return http.StatusOK, httpx.Page[CustomerGroup]{Items: rows}, err
	}))
	r.Put("/core/customer-groups", h("core.customer.edit", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		var g CustomerGroup
		if err := httpx.Decode(w, r, &g); err != nil {
			return 0, nil, err
		}
		g.CompanyID = id.CompanyID
		g, err := s.SaveCustomerGroup(r.Context(), g)
		return http.StatusOK, g, err
	}))
	r.Delete("/core/customer-groups/{id}", h("core.customer.delete", func(w http.ResponseWriter, r *http.Request, _ tenancy.Identity) (int, any, error) {
		groupID, err := httpx.PathUUID(r, "id")
		if err != nil {
			return 0, nil, err
		}
		return http.StatusNoContent, nil, s.DeleteCustomerGroup(r.Context(), groupID)
	}))
	r.Get("/core/payment-terms", h("core.party.view", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		rows, err := s.ListPaymentTerms(r.Context(), id.CompanyID)
		return http.StatusOK, httpx.Page[PaymentTerm]{Items: rows}, err
	}))
	r.Put("/core/payment-terms", h("core.party.edit", func(w http.ResponseWriter, r *http.Request, id tenancy.Identity) (int, any, error) {
		var t PaymentTerm
		if err := httpx.Decode(w, r, &t); err != nil {
			return 0, nil, err
		}
		t.CompanyID = id.CompanyID
		t, err := s.SavePaymentTerm(r.Context(), t)
		return http.StatusOK, t, err
	}))
}
