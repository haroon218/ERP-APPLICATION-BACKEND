package pos

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// MaxSyncBatch is the most receipts one sync call may carry (docs/10 §8.2).
const MaxSyncBatch = 50

// SyncInput is a batch of receipts rung up while the register was offline (or one receipt sent
// online). Each receipt is a SaleInput with its client_uuid and offline_at; shift_id defaults to
// the batch's shift.
type SyncInput struct {
	TerminalID uuid.UUID         `json:"terminal_id"`
	ShiftID    uuid.UUID         `json:"shift_id"`
	DeviceID   string            `json:"device_id"`
	Sales      []json.RawMessage `json:"sales"`
}

// SyncError explains why a receipt could not be posted.
type SyncError struct {
	Code   string `json:"code"`
	Detail string `json:"detail"`
}

// SyncItemResult is what happened to one receipt.
type SyncItemResult struct {
	Seq        int         `json:"seq"`
	ClientUUID uuid.UUID   `json:"client_uuid"`
	Status     string      `json:"status"` // accepted, duplicate, failed
	InvoiceID  *uuid.UUID  `json:"invoice_id,omitempty"`
	DocNo      string      `json:"doc_no,omitempty"`
	Total      dec.Decimal `json:"total"`
	ChangeDue  dec.Decimal `json:"change_due"`
	Warnings   []string    `json:"warnings,omitempty"`
	Error      *SyncError  `json:"error,omitempty"`
}

// SyncResult is the outcome of a batch.
type SyncResult struct {
	BatchID    uuid.UUID        `json:"batch_id"`
	Accepted   int              `json:"accepted"`
	Duplicates int              `json:"duplicates"`
	Failed     int              `json:"failed"`
	Results    []SyncItemResult `json:"results"`
}

// Sync posts a batch of receipts. The batch is stored first; then each receipt posts in its own
// transaction, so one bad receipt does not hold up the others. A receipt that already posted (same
// client_uuid) comes back as "duplicate" with its stored result. A receipt that fails is kept in
// pos.sync_items with its payload and the error, so nothing the register sent is lost; sending it
// again after the cause is fixed posts it and marks the failed row resolved. A receipt for a shift
// that has meanwhile been closed is still taken (the goods and money have changed hands) and flagged
// "shift_closed".
func (s *Service) Sync(ctx context.Context, in SyncInput) (SyncResult, error) {
	out := SyncResult{Results: []SyncItemResult{}}
	if len(in.Sales) == 0 {
		return out, apperr.Validation("no_sales", "the batch has no receipts")
	}
	if len(in.Sales) > MaxSyncBatch {
		return out, apperr.Validation("batch_too_large", "send at most %d receipts per batch", MaxSyncBatch)
	}
	id, err := who(ctx)
	if err != nil {
		return out, err
	}
	out.BatchID = ids.New()
	if err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if in.TerminalID != uuid.Nil {
			var n int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM pos.terminals WHERE id = $1 AND company_id = $2`, in.TerminalID, id.CompanyID).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				return apperr.NotFound("terminal")
			}
		}
		if in.ShiftID != uuid.Nil {
			if _, err := lockShift(ctx, tx, id.CompanyID, in.ShiftID, ""); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO pos.sync_batches (id, tenant_id, company_id, terminal_id, shift_id, device_id, created_by, total)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			out.BatchID, id.TenantID, id.CompanyID, nullUUID(in.TerminalID), nullUUID(in.ShiftID), nullStr(in.DeviceID), nullUUID(id.UserID), len(in.Sales))
		return err
	}); err != nil {
		return out, err
	}

	for i, raw := range in.Sales {
		seq := i + 1
		item := SyncItemResult{Seq: seq}
		var sale SaleInput
		jd := json.NewDecoder(bytes.NewReader(raw))
		jd.DisallowUnknownFields()
		if err := jd.Decode(&sale); err != nil {
			item.Status, item.Error = "failed", &SyncError{Code: "bad_payload", Detail: "the receipt could not be read: " + err.Error()}
		} else {
			item.ClientUUID = sale.ClientUUID
			if sale.ShiftID == uuid.Nil {
				sale.ShiftID = in.ShiftID
			}
			if sale.ClientUUID == uuid.Nil {
				item.Status, item.Error = "failed", &SyncError{Code: "client_uuid_required", Detail: "an offline receipt needs its client_uuid"}
			}
		}
		stored := (*SyncError)(nil) // what is kept for the supervisor when it differs from what the register is told
		if item.Status == "" {
			err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
				res, err := s.sellTx(ctx, tx, sale, sellOpts{offline: true})
				if err != nil {
					return err
				}
				item.Status, item.InvoiceID, item.DocNo, item.Total, item.ChangeDue, item.Warnings =
					res.Status, &res.ID, res.DocNo, res.Total, res.ChangeDue, res.Warnings
				if err := insertSyncItem(ctx, tx, id, out.BatchID, seq, sale, raw, item.Status, &res.ID, nil); err != nil {
					return err
				}
				// An earlier failed attempt of this receipt is now resolved.
				_, err = tx.Exec(ctx, `UPDATE pos.sync_items SET status = 'resolved' WHERE company_id = $1 AND client_uuid = $2 AND status = 'failed'`,
					id.CompanyID, sale.ClientUUID)
				return err
			})
			if err != nil {
				item.Status, item.InvoiceID = "failed", nil
				item.Error, stored = syncError(err)
				item.DocNo, item.Total, item.ChangeDue, item.Warnings = "", dec.Zero, dec.Zero, nil
			}
		}
		if item.Status == "failed" {
			if stored == nil {
				stored = item.Error
			}
			if err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
				return insertSyncItem(ctx, tx, id, out.BatchID, seq, sale, raw, "failed", nil, stored)
			}); err != nil {
				return out, err
			}
			out.Failed++
		} else if item.Status == "duplicate" {
			out.Duplicates++
		} else {
			out.Accepted++
		}
		out.Results = append(out.Results, item)
	}

	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE pos.sync_batches SET accepted = $2, duplicates = $3, failed = $4 WHERE id = $1`,
			out.BatchID, out.Accepted, out.Duplicates, out.Failed); err != nil {
			return err
		}
		return record(ctx, tx, SrcSyncBatch, out.BatchID, audit.ActionPost, EventSyncReceived, map[string]any{
			"batch_id": out.BatchID, "terminal_id": in.TerminalID, "shift_id": in.ShiftID, "device_id": in.DeviceID,
			"total": len(in.Sales), "accepted": out.Accepted, "duplicates": out.Duplicates, "failed": out.Failed,
		})
	})
	return out, err
}

// syncError turns a posting error into what the register is told and what is stored for the
// supervisor. Unexpected errors are not shown in full to the register; the full text is stored.
func syncError(err error) (shown, stored *SyncError) {
	var ae *apperr.Error
	if errors.As(err, &ae) {
		e := &SyncError{Code: ae.Code, Detail: ae.Detail}
		return e, e
	}
	if errors.Is(err, tenancy.ErrNoIdentity) {
		e := &SyncError{Code: "unauthorized", Detail: "sign in again"}
		return e, e
	}
	return &SyncError{Code: "internal", Detail: "the receipt could not be posted; it is kept for a supervisor"}, &SyncError{Code: "internal", Detail: err.Error()}
}

func insertSyncItem(ctx context.Context, tx pgx.Tx, id tenancy.Identity, batchID uuid.UUID, seq int, sale SaleInput, raw json.RawMessage,
	status string, invoiceID *uuid.UUID, e *SyncError) error {
	payload := []byte(raw)
	if !json.Valid(payload) {
		b, _ := json.Marshal(string(raw))
		payload = b
	}
	var code, detail *string
	if e != nil {
		code, detail = &e.Code, &e.Detail
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO pos.sync_items (id, tenant_id, company_id, batch_id, seq, client_uuid, offline_at, payload, status, invoice_id, error_code, error_detail)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		ids.New(), id.TenantID, id.CompanyID, batchID, seq, nullUUID(sale.ClientUUID), sale.OfflineAt, payload, status, invoiceID, code, detail)
	return err
}

// FailedSync lists receipts that could not be posted and are still waiting, oldest first.
func (s *Service) FailedSync(ctx context.Context, limit int) ([]FailedItem, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	out := []FailedItem{}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT id, batch_id, seq, client_uuid, offline_at, payload, coalesce(error_code, ''), coalesce(error_detail, ''), created_at
			FROM pos.sync_items WHERE company_id = $1 AND status = 'failed' ORDER BY created_at, id LIMIT $2`, id.CompanyID, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var f FailedItem
			var payload []byte
			if err := rows.Scan(&f.ID, &f.BatchID, &f.Seq, &f.ClientUUID, &f.OfflineAt, &payload, &f.ErrorCode, &f.ErrorDetail, &f.CreatedAt); err != nil {
				return err
			}
			f.Payload = payload
			out = append(out, f)
		}
		return rows.Err()
	})
	return out, err
}

// FailedItem is a receipt from a register that could not be posted yet.
type FailedItem struct {
	ID          uuid.UUID       `json:"id"`
	BatchID     uuid.UUID       `json:"batch_id"`
	Seq         int             `json:"seq"`
	ClientUUID  *uuid.UUID      `json:"client_uuid"`
	OfflineAt   *time.Time      `json:"offline_at"`
	Payload     json.RawMessage `json:"payload"`
	ErrorCode   string          `json:"error_code"`
	ErrorDetail string          `json:"error_detail"`
	CreatedAt   time.Time       `json:"created_at"`
}
