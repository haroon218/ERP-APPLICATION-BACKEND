package auth

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/erp/erp/internal/platform/httpx"
)

// MFATokenRequest carries the MFA token of a sign-in waiting for its second factor.
type MFATokenRequest struct {
	MFAToken string `json:"mfa_token"`
}

// MFAVerifyRequest completes a sign-in. Code is a 6-digit TOTP code or a recovery code.
type MFAVerifyRequest struct {
	MFAToken string `json:"mfa_token"`
	Code     string `json:"code"`
}

// CodeRequest carries a TOTP code (or, where accepted, a recovery code).
type CodeRequest struct {
	Code string `json:"code"`
}

// RecoveryCodes is a new set of recovery codes, shown once.
type RecoveryCodes struct {
	RecoveryCodes []string `json:"recovery_codes"`
}

// SetPINRequest sets the first PIN; it needs the account password.
type SetPINRequest struct {
	Password string `json:"password"`
	PIN      string `json:"pin"`
}

// ChangePINRequest replaces the PIN; it needs the current PIN.
type ChangePINRequest struct {
	CurrentPIN string `json:"current_pin"`
	PIN        string `json:"pin"`
}

// ChangePasswordRequest replaces the signed-in user's password; it needs the current password.
type ChangePasswordRequest struct {
	CurrentPassword string `json:"current_password"`
	Password        string `json:"password"`
}

// PlatformLoginRequest is an operator sign-in.
type PlatformLoginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

func (h *Handlers) limited(w http.ResponseWriter, r *http.Request, key string) bool {
	if h.LoginLimiter == nil {
		return false
	}
	if !h.LoginLimiter.Allow(key + ":" + httpx.ClientIP(r, h.TrustProxy)) {
		w.Header().Set("Retry-After", "60")
		httpx.Error(w, r, httpx.ErrRateLimited())
		return true
	}
	return false
}

func decodeThen[T any](h func(w http.ResponseWriter, r *http.Request, in T)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in T
		if err := httpx.Decode(w, r, &in); err != nil {
			httpx.Error(w, r, err)
			return
		}
		h(w, r, in)
	}
}

func reply(w http.ResponseWriter, r *http.Request, status int, v any, err error) {
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if status == http.StatusNoContent {
		w.WriteHeader(status)
		return
	}
	httpx.JSON(w, status, v)
}

// mountMFAPublic registers the second step of a sign-in (no access token yet).
func (h *Handlers) mountMFAPublic(r chi.Router) {
	r.Post("/auth/mfa/verify", decodeThen(func(w http.ResponseWriter, r *http.Request, in MFAVerifyRequest) {
		if h.limited(w, r, "mfa") {
			return
		}
		t, err := h.Svc.VerifyLogin(r.Context(), in.MFAToken, in.Code)
		reply(w, r, http.StatusOK, t, err)
	}))
	r.Post("/auth/mfa/setup", decodeThen(func(w http.ResponseWriter, r *http.Request, in MFATokenRequest) {
		if h.limited(w, r, "mfa") {
			return
		}
		e, err := h.Svc.SetupAtLogin(r.Context(), in.MFAToken)
		reply(w, r, http.StatusOK, e, err)
	}))
}

// mountSecurity registers the signed-in user's two-factor, PIN, password and override endpoints.
func (h *Handlers) mountSecurity(r chi.Router) {
	r.Get("/auth/security", func(w http.ResponseWriter, r *http.Request) {
		st, err := h.Svc.Status(r.Context())
		reply(w, r, http.StatusOK, st, err)
	})
	r.Post("/auth/mfa/enroll", func(w http.ResponseWriter, r *http.Request) {
		e, err := h.Svc.Enroll(r.Context())
		reply(w, r, http.StatusOK, e, err)
	})
	r.Post("/auth/mfa/confirm", decodeThen(func(w http.ResponseWriter, r *http.Request, in CodeRequest) {
		st, err := h.Svc.Confirm(r.Context(), in.Code)
		reply(w, r, http.StatusOK, st, err)
	}))
	r.Post("/auth/mfa/disable", decodeThen(func(w http.ResponseWriter, r *http.Request, in CodeRequest) {
		reply(w, r, http.StatusNoContent, nil, h.Svc.Disable(r.Context(), in.Code))
	}))
	r.Post("/auth/mfa/recovery-codes", decodeThen(func(w http.ResponseWriter, r *http.Request, in CodeRequest) {
		codes, err := h.Svc.RegenerateRecoveryCodes(r.Context(), in.Code)
		reply(w, r, http.StatusOK, RecoveryCodes{RecoveryCodes: codes}, err)
	}))
	r.Post("/auth/pin", decodeThen(func(w http.ResponseWriter, r *http.Request, in SetPINRequest) {
		reply(w, r, http.StatusNoContent, nil, h.Svc.SetPIN(r.Context(), in.Password, in.PIN))
	}))
	r.Put("/auth/pin", decodeThen(func(w http.ResponseWriter, r *http.Request, in ChangePINRequest) {
		reply(w, r, http.StatusNoContent, nil, h.Svc.ChangePIN(r.Context(), in.CurrentPIN, in.PIN))
	}))
	r.Post("/auth/password", decodeThen(func(w http.ResponseWriter, r *http.Request, in ChangePasswordRequest) {
		if h.limited(w, r, "password") {
			return
		}
		reply(w, r, http.StatusNoContent, nil, h.Svc.ChangePassword(r.Context(), in.CurrentPassword, in.Password))
	}))
	r.With(RequireCompany).Post("/auth/overrides", decodeThen(func(w http.ResponseWriter, r *http.Request, in OverrideRequest) {
		g, err := h.Svc.RequestOverride(r.Context(), in)
		reply(w, r, http.StatusCreated, g, err)
	}))
}

// MountPlatform registers operator sign-in and operator management under /platform.
func (h *Handlers) MountPlatform(r chi.Router) {
	pub := r.With(Public, orPass(h.SensitiveByIP))
	pub.Post("/platform/auth/login", decodeThen(func(w http.ResponseWriter, r *http.Request, in PlatformLoginRequest) {
		if h.limited(w, r, "platform") || h.limited(w, r, "platform-acct:"+in.Email) {
			return
		}
		res, err := h.Svc.PlatformLogin(r.Context(), in.Email, in.Password)
		reply(w, r, http.StatusOK, res, err)
	}))
	pub.Post("/platform/auth/mfa/setup", decodeThen(func(w http.ResponseWriter, r *http.Request, in MFATokenRequest) {
		if h.limited(w, r, "platform-mfa") {
			return
		}
		e, err := h.Svc.PlatformSetup(r.Context(), in.MFAToken)
		reply(w, r, http.StatusOK, e, err)
	}))
	pub.Post("/platform/auth/mfa/verify", decodeThen(func(w http.ResponseWriter, r *http.Request, in MFAVerifyRequest) {
		if h.limited(w, r, "platform-mfa") {
			return
		}
		t, err := h.Svc.PlatformVerify(r.Context(), in.MFAToken, in.Code)
		reply(w, r, http.StatusOK, t, err)
	}))
	r.Group(func(r chi.Router) {
		r.Use(h.Svc.RequirePlatform(h.PlatformToken))
		r.Get("/platform/auth/me", func(w http.ResponseWriter, r *http.Request) {
			a, err := h.Svc.PlatformMe(r.Context())
			reply(w, r, http.StatusOK, a, err)
		})
		r.Post("/platform/admins", decodeThen(func(w http.ResponseWriter, r *http.Request, in PlatformAdminInput) {
			a, err := h.Svc.CreatePlatformAdmin(r.Context(), in)
			reply(w, r, http.StatusCreated, a, err)
		}))
	})
}
