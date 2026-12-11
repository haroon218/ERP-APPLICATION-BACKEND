package payroll

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/hr"
	"github.com/erp/erp/internal/shared/apperr"
)

// Calendar is a pay group's calendar (docs/12 §4.3): where its periods begin, when inputs close
// and when pay is due. Every field is optional; ADR-0024 lists the defaults.
type Calendar struct {
	// AnchorDate is the first day of one weekly or biweekly period; the others follow every 7 or 14
	// days before and after it. Default 2024-01-01, a Monday.
	AnchorDate string `json:"anchor_date,omitempty"`
	// StartDay is the day of the month a monthly period starts on (1 to 28, default 1): 26 gives
	// periods from the 26th to the 25th.
	StartDay int `json:"start_day,omitempty"`
	// SplitDay is the last day of the first half of a semi-monthly month (1 to 27, default 15).
	SplitDay int `json:"split_day,omitempty"`
	// CutoffDays: attendance and inputs close this many days before the period end (0 to 31).
	CutoffDays int `json:"cutoff_days,omitempty"`
	// PayDayOffset: pay is due this many days after the period end (-31 to 31; negative pays early).
	PayDayOffset int `json:"pay_day_offset,omitempty"`
}

// PayPeriod is one period of a pay group's calendar.
type PayPeriod struct {
	Start   time.Time `json:"start"`
	End     time.Time `json:"end"`
	Cutoff  time.Time `json:"cutoff"`
	PayDate time.Time `json:"pay_date"`
	Days    int       `json:"days"`
	// RunID and RunNo name the regular run that covers the period, if there is one.
	RunID     *uuid.UUID `json:"run_id,omitempty"`
	RunNo     string     `json:"run_no,omitempty"`
	RunStatus string     `json:"run_status,omitempty"`
}

var defaultAnchor = hr.Date(2024, 1, 1)

func (c Calendar) explicit() bool { return c != Calendar{} }

// Validate checks the calendar's fields.
func (c Calendar) Validate() error {
	if c.AnchorDate != "" {
		if _, err := time.Parse("2006-01-02", c.AnchorDate); err != nil {
			return apperr.Validation("bad_calendar", "anchor_date must be a date like 2027-01-04")
		}
	}
	if c.StartDay < 0 || c.StartDay > 28 || c.SplitDay < 0 || c.SplitDay > 27 || c.CutoffDays < 0 || c.CutoffDays > 31 ||
		c.PayDayOffset < -31 || c.PayDayOffset > 31 {
		return apperr.Validation("bad_calendar", "start_day must be 1 to 28, split_day 1 to 27, cutoff_days 0 to 31 and pay_day_offset -31 to 31")
	}
	return nil
}

func (c Calendar) anchor() time.Time {
	if t, err := time.Parse("2006-01-02", c.AnchorDate); err == nil {
		return hr.DateOf(t)
	}
	return defaultAnchor
}

// PeriodOf returns the period of the calendar that contains day.
func (c Calendar) PeriodOf(frequency string, day time.Time) PayPeriod {
	day = hr.DateOf(day)
	var start, end time.Time
	switch frequency {
	case "weekly", "biweekly":
		n := 7
		if frequency == "biweekly" {
			n = 14
		}
		off := int(day.Sub(c.anchor()).Hours()/24) % n
		if off < 0 {
			off += n
		}
		start = day.AddDate(0, 0, -off)
		end = start.AddDate(0, 0, n-1)
	case "semi_monthly":
		split := c.SplitDay
		if split == 0 {
			split = 15
		}
		first := hr.Date(day.Year(), day.Month(), 1)
		if day.Day() <= split {
			start, end = first, hr.Date(day.Year(), day.Month(), split)
		} else {
			start, end = hr.Date(day.Year(), day.Month(), split+1), first.AddDate(0, 1, -1)
		}
	case "daily":
		start, end = day, day
	default: // monthly
		sd := c.StartDay
		if sd == 0 {
			sd = 1
		}
		start = hr.Date(day.Year(), day.Month(), sd)
		if day.Day() < sd {
			start = start.AddDate(0, -1, 0)
		}
		end = start.AddDate(0, 1, -1)
	}
	return PayPeriod{Start: start, End: end, Cutoff: end.AddDate(0, 0, -c.CutoffDays), PayDate: end.AddDate(0, 0, c.PayDayOffset),
		Days: daysBetween(start, end)}
}

// Periods returns count consecutive periods, the first being the one that contains from.
func (c Calendar) Periods(frequency string, from time.Time, count int) []PayPeriod {
	out := make([]PayPeriod, 0, count)
	day := hr.DateOf(from)
	for i := 0; i < count; i++ {
		p := c.PeriodOf(frequency, day)
		out = append(out, p)
		day = p.End.AddDate(0, 0, 1)
	}
	return out
}

func loadPayGroupCalendar(ctx context.Context, tx pgx.Tx, companyID, groupID uuid.UUID) (string, Calendar, error) {
	var frequency string
	var cal Calendar
	err := tx.QueryRow(ctx, `SELECT frequency, calendar FROM payroll.pay_groups WHERE id = $1 AND company_id = $2`, groupID, companyID).Scan(&frequency, &cal)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", cal, apperr.NotFound("pay group")
	}
	return frequency, cal, err
}

// PayGroupPeriods lists count periods of a pay group's calendar from the one containing from
// (default today), each with the regular run that covers it, if any.
func (s *Service) PayGroupPeriods(ctx context.Context, companyID, groupID uuid.UUID, from time.Time, count int) ([]PayPeriod, error) {
	if count <= 0 {
		count = 12
	}
	if count > 60 {
		return nil, apperr.Validation("bad_count", "at most 60 periods at a time")
	}
	if from.IsZero() {
		from = time.Now()
	}
	var out []PayPeriod
	err := s.listTx(ctx, companyID, PermStructureView, func(ctx context.Context, tx pgx.Tx) error {
		frequency, cal, err := loadPayGroupCalendar(ctx, tx, companyID, groupID)
		if err != nil {
			return err
		}
		out = cal.Periods(frequency, from, count)
		return eachRow(ctx, tx, `
			SELECT id, doc_no, status, period_start, period_end FROM payroll.runs
			WHERE pay_group_id = $1 AND kind = 'regular' AND status <> 'reversed' AND period_start <= $3 AND period_end >= $2
			ORDER BY period_start`,
			func(rows pgx.Rows) error {
				var id uuid.UUID
				var no, status string
				var start, end time.Time
				if err := rows.Scan(&id, &no, &status, &start, &end); err != nil {
					return err
				}
				for i := range out {
					if !start.After(out[i].End) && !end.Before(out[i].Start) && out[i].RunID == nil {
						out[i].RunID, out[i].RunNo, out[i].RunStatus = &id, no, status
					}
				}
				return nil
			}, groupID, out[0].Start, out[len(out)-1].End)
	})
	return out, err
}
