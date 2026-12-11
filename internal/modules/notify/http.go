package notify

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/httpx"
)

// Mount registers the inbox under /core/notifications (the path the web shell calls) and the rules
// under /core/notification-rules. Every route needs an active company.
func Mount(r chi.Router, d httpx.Deps) {
	s := &Service{Pool: d.Pool}
	r.Group(func(r chi.Router) {
		r.Use(auth.RequireCompany)
		// The inbox is the caller's own: any signed-in user, no permission (API keys refused).
		me := r.With(auth.Authenticated)
		me.Get("/core/notifications", s.handleInbox)
		me.Get("/core/notifications/unread-count", s.handleUnreadCount)
		me.Post("/core/notifications/read-all", s.handleReadAll)
		me.Post("/core/notifications/{id}/read", s.handleRead)

		r.With(auth.Require(PermRuleView)).Get("/core/notification-rules", s.handleListRules)
		r.With(auth.Require(PermRuleView)).Get("/core/notification-rules/event-types", func(w http.ResponseWriter, _ *http.Request) {
			httpx.JSON(w, http.StatusOK, map[string]any{"items": EventTypes()})
		})
		r.With(auth.Require(PermRuleCreate)).Post("/core/notification-rules", s.handleCreateRule)
		r.With(auth.Require(PermRuleView)).Get("/core/notification-rules/{id}", s.handleGetRule)
		r.With(auth.Require(PermRuleEdit)).Put("/core/notification-rules/{id}", s.handleUpdateRule)
		r.With(auth.Require(PermRuleDelete)).Delete("/core/notification-rules/{id}", s.handleDeleteRule)
	})
}

func (s *Service) handleInbox(w http.ResponseWriter, r *http.Request) {
	pg, err := pageReq(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	unread := r.URL.Query().Get("unread") == "true" || r.URL.Query().Get("unread") == "1"
	out, err := s.Inbox(r.Context(), unread, pg)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

func (s *Service) handleUnreadCount(w http.ResponseWriter, r *http.Request) {
	n, err := s.UnreadCount(r.Context())
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"unread": n, "capped": n >= maxUnreadCount})
}

func (s *Service) handleRead(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := s.MarkRead(r.Context(), id); err != nil {
		httpx.Error(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) handleReadAll(w http.ResponseWriter, r *http.Request) {
	n, err := s.MarkAllRead(r.Context())
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"marked": n})
}

func (s *Service) handleListRules(w http.ResponseWriter, r *http.Request) {
	pg, err := pageReq(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	out, err := s.ListRules(r.Context(), r.URL.Query().Get("event_type"), pg)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

func (s *Service) handleCreateRule(w http.ResponseWriter, r *http.Request) {
	var in RuleInput
	if err := httpx.Decode(w, r, &in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	out, err := s.CreateRule(r.Context(), in)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, out)
}

func (s *Service) handleGetRule(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	out, err := s.GetRule(r.Context(), id)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

func (s *Service) handleUpdateRule(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	var in RuleInput
	if err := httpx.Decode(w, r, &in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	out, err := s.UpdateRule(r.Context(), id, in)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

func (s *Service) handleDeleteRule(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := s.DeleteRule(r.Context(), id); err != nil {
		httpx.Error(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
