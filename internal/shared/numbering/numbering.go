// Package numbering issues gapless human-readable document numbers from core.number_series.
package numbering

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/ids"
)

// Next returns the next number for a document type, e.g. "INV-000123".
// The series row is locked until the surrounding transaction ends, so numbers are unique and,
// because a rolled-back transaction also rolls back the counter, gapless.
func Next(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, docType, prefix string) (string, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return "", tenancy.ErrNoIdentity
	}
	var no int64
	var pfx string
	var pad int
	err := tx.QueryRow(ctx, `
		INSERT INTO core.number_series (id, tenant_id, company_id, doc_type, prefix, next_no)
		VALUES ($1, $2, $3, $4, $5, 2)
		ON CONFLICT (tenant_id, company_id, coalesce(branch_id, '00000000-0000-0000-0000-000000000000'::uuid), doc_type)
		DO UPDATE SET next_no = core.number_series.next_no + 1
		RETURNING next_no - 1, prefix, pad`,
		ids.New(), id.TenantID, companyID, docType, prefix).Scan(&no, &pfx, &pad)
	if err != nil {
		return "", fmt.Errorf("numbering %s: %w", docType, err)
	}
	return fmt.Sprintf("%s-%0*d", pfx, pad, no), nil
}
