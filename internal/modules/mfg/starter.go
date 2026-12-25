package mfg

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/core"
	"github.com/erp/erp/internal/shared/dec"
)

// A company that gets manufacturing has one work center, eight hours (480 minutes) a day, to route its first work order to.
func init() {
	core.RegisterStarter("work_center", "manufacturing", `SELECT EXISTS (SELECT 1 FROM mfg.work_centers WHERE company_id = $1)`,
		func(ctx context.Context, _ pgx.Tx, companyID, _ uuid.UUID) error {
			_, err := (&Service{}).CreateWorkCenter(ctx, WorkCenterInput{CompanyID: companyID, Code: "MAIN", Name: "Main workshop", CapacityPerDay: dec.I(480)})
			return err
		})
}
