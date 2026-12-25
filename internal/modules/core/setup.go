package core

import (
	"context"
	"net/http"
	"sync"

	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
)

// The first steps of a new company (ADR-0057): what is left to do before it can work, by the modules it has. A module
// registers its steps; Home shows them until they are done.

// SetupStep is one thing a new company does. Done is a query with the company id as $1 that returns a boolean.
type SetupStep struct {
	Key    string
	Module string // shown only while the module is on; empty: always
	Done   string
}

var (
	setupMu    sync.RWMutex
	setupSteps []SetupStep
)

// RegisterSetupStep adds steps, shown in registration order. Registering a key twice replaces it.
func RegisterSetupStep(steps ...SetupStep) {
	setupMu.Lock()
	defer setupMu.Unlock()
next:
	for _, s := range steps {
		for i := range setupSteps {
			if setupSteps[i].Key == s.Key {
				setupSteps[i] = s
				continue next
			}
		}
		setupSteps = append(setupSteps, s)
	}
}

// SetupItem is one step and whether it is done.
type SetupItem struct {
	Key  string `json:"key"`
	Done bool   `json:"done"`
}

// CompanySetup is the answer of GET /company/setup.
type CompanySetup struct {
	Items []SetupItem `json:"items"`
	Done  int         `json:"done"`
}

// GetCompanySetup says which first steps of the current company are done.
func (s *Service) GetCompanySetup(ctx context.Context) (CompanySetup, error) {
	out := CompanySetup{Items: []SetupItem{}}
	setupMu.RLock()
	steps := append([]SetupStep(nil), setupSteps...)
	setupMu.RUnlock()
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		var settings []byte
		if err := tx.QueryRow(ctx, `SELECT settings FROM core.companies WHERE id = $1`, id.CompanyID).Scan(&settings); err != nil {
			return err
		}
		on := keySet(modulesOn(settings))
		for _, st := range steps {
			if st.Module != "" && !on[st.Module] {
				continue
			}
			it := SetupItem{Key: st.Key}
			if err := tx.QueryRow(ctx, st.Done, id.CompanyID).Scan(&it.Done); err != nil {
				return err
			}
			if it.Done {
				out.Done++
			}
			out.Items = append(out.Items, it)
		}
		return nil
	})
	return out, err
}

func (h *HTTP) getCompanySetup(w http.ResponseWriter, r *http.Request) {
	out, err := h.Svc.GetCompanySetup(r.Context())
	respond(w, r, http.StatusOK, out, err)
}
