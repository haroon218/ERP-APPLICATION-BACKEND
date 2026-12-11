package hr

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/shared/apperr"
)

// PermRosterView lets a user read the roster (the roster planner).
const PermRosterView = "hr.roster.view"

// RosterRow is one saved roster day. ShiftID is nil on a day off.
type RosterRow struct {
	EmployeeID uuid.UUID  `json:"employee_id"`
	WorkDate   string     `json:"work_date"` // YYYY-MM-DD
	ShiftID    *uuid.UUID `json:"shift_id"`
	IsOff      bool       `json:"is_off"`
}

// RosterQuery selects roster days in [From, To] (at most 62 days), optionally for one employee.
// Keyset: rows after (AfterDate, AfterEmp) in (work_date, employee_id) order.
type RosterQuery struct {
	CompanyID  uuid.UUID
	From, To   time.Time
	EmployeeID uuid.UUID
	AfterDate  time.Time
	AfterEmp   uuid.UUID
	Limit      int
}

// rosterRangeMax is the longest range one roster read may cover.
const rosterRangeMax = 62

// ListRoster returns the saved roster days of a date range: what the roster planner shows.
func (s *Service) ListRoster(ctx context.Context, q RosterQuery) ([]RosterRow, error) {
	from, to := DateOf(q.From), DateOf(q.To)
	if to.Before(from) {
		return nil, apperr.Validation("bad_range", "to is before from")
	}
	if to.Sub(from) > rosterRangeMax*24*time.Hour {
		return nil, apperr.Validation("range_too_long", "a roster read covers at most %d days", rosterRangeMax)
	}
	if q.Limit <= 0 || q.Limit > 20000 {
		q.Limit = 20000
	}
	out := []RosterRow{}
	if err := auth.Check(ctx, PermRosterView); err != nil {
		if auth.Check(ctx, PermRosterEdit) != nil {
			return nil, err
		}
	}
	err := s.listTx(ctx, q.CompanyID, "", func(ctx context.Context, tx pgx.Tx) error {
		after := q.AfterDate
		if after.IsZero() {
			after = from.AddDate(0, 0, -1)
		}
		rows, err := tx.Query(ctx, `
			SELECT employee_id, to_char(work_date, 'YYYY-MM-DD'), shift_id, is_off
			FROM hr.rosters
			WHERE company_id = $1 AND work_date BETWEEN $2 AND $3
			  AND ($4::uuid = '00000000-0000-0000-0000-000000000000'::uuid OR employee_id = $4)
			  AND (work_date, employee_id) > ($5::date, $6::uuid)
			ORDER BY work_date, employee_id
			LIMIT $7`,
			q.CompanyID, from, to, q.EmployeeID, DateOf(after), q.AfterEmp, q.Limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r RosterRow
			if err := rows.Scan(&r.EmployeeID, &r.WorkDate, &r.ShiftID, &r.IsOff); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}
