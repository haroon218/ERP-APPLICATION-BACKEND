package mfg

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// MRPJob is the name of the nightly MRP job in the jobs registry (core.job_runs.job).
const MRPJob = "mfg.mrp"

// RunScheduledMRP is the nightly MRP run of one company, in the job's transaction, recorded with
// mrp_runs.source = 'job'. A company that switched manufacturing off (settings.modules), or has no
// active recipe, has nothing to plan and is skipped. It returns the number of suggestions made.
func RunScheduledMRP(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, date time.Time) (int64, error) {
	var plan bool
	err := tx.QueryRow(ctx, `
		SELECT coalesce(c.settings->'modules'->>'manufacturing', 'true') <> 'false'
		   AND EXISTS (SELECT 1 FROM mfg.boms b WHERE b.company_id = c.id AND b.is_active AND b.kind <> 'disassembly')
		FROM core.companies c WHERE c.id = $1`, companyID).Scan(&plan)
	if err == pgx.ErrNoRows || (err == nil && !plan) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	res, err := runMRP(ctx, tx, MRPInput{CompanyID: companyID, Date: date}, MRPSourceJob)
	return int64(len(res.Suggestions)), err
}
