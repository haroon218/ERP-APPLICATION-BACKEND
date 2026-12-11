package core

import (
	"context"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

// JobRun is one run of a background job (core.job_runs, written by internal/platform/jobs).
type JobRun struct {
	ID         uuid.UUID  `json:"id"`
	CompanyID  *uuid.UUID `json:"company_id,omitempty"` // absent for a job that runs once per tenant
	Job        string     `json:"job"`
	SlotAt     time.Time  `json:"slot_at"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	Status     string     `json:"status"`
	Error      *string    `json:"error,omitempty"`
	Rows       int64      `json:"rows"`
	Worker     *string    `json:"worker,omitempty"`
	DurationMS *int64     `json:"duration_ms,omitempty"`
}

// JobRunFilter selects job runs, newest first. BeforeAt/BeforeID is the keyset cursor.
type JobRunFilter struct {
	Job      string
	Status   string
	BeforeAt time.Time
	BeforeID uuid.UUID
	Limit    int
}

var jobRunStatuses = map[string]bool{"running": true, "succeeded": true, "failed": true, "abandoned": true, "skipped": true}

// ListJobRuns returns the runs of the active company's jobs and of tenant-wide jobs, newest first.
func (s *Service) ListJobRuns(ctx context.Context, f JobRunFilter) ([]JobRun, error) {
	if f.Status != "" && !jobRunStatuses[f.Status] {
		e := apperr.Validation("invalid_query", "status must be one of running, succeeded, failed, abandoned, skipped.")
		e.Fields = map[string]string{"status": "unknown status"}
		return nil, e
	}
	if len(f.Job) > 100 {
		return nil, apperr.Validation("invalid_query", "job is at most 100 characters.")
	}
	var before *time.Time
	if !f.BeforeAt.IsZero() {
		before = &f.BeforeAt
	}
	out := []JobRun{}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		rows, err := tx.Query(ctx, `
			SELECT id, company_id, job, slot_at, started_at, finished_at, status, error, rows, worker,
			       (extract(epoch FROM finished_at - started_at) * 1000)::bigint
			FROM core.job_runs
			WHERE (company_id = $1 OR company_id IS NULL)
			  AND ($2 = '' OR job = $2) AND ($3 = '' OR status = $3)
			  AND ($4::timestamptz IS NULL OR (started_at, id) < ($4, $5))
			ORDER BY started_at DESC, id DESC
			LIMIT $6`, who.CompanyID, f.Job, f.Status, before, f.BeforeID, f.Limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var j JobRun
			if err := rows.Scan(&j.ID, &j.CompanyID, &j.Job, &j.SlotAt, &j.StartedAt, &j.FinishedAt, &j.Status, &j.Error,
				&j.Rows, &j.Worker, &j.DurationMS); err != nil {
				return err
			}
			out = append(out, j)
		}
		return rows.Err()
	})
	return out, err
}

type jobRunCursor struct {
	At time.Time `json:"at"`
	ID uuid.UUID `json:"id"`
}

func (h *HTTP) listJobRuns(w http.ResponseWriter, r *http.Request) {
	limit, err := httpx.Limit(r, 50, 200)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	q := r.URL.Query()
	f := JobRunFilter{Job: q.Get("job"), Status: q.Get("status"), Limit: limit + 1}
	var cur jobRunCursor
	ok, err := httpx.DecodeCursor(r, &cur)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if ok {
		f.BeforeAt, f.BeforeID = cur.At, cur.ID
	}
	items, err := h.Svc.ListJobRuns(r.Context(), f)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	page := httpx.Page[JobRun]{Items: items}
	if len(items) > limit {
		page.Items = items[:limit]
		last := page.Items[limit-1]
		page.NextCursor = httpx.EncodeCursor(jobRunCursor{At: last.StartedAt, ID: last.ID})
	}
	httpx.JSON(w, http.StatusOK, page)
}
