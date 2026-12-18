package reports

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/dec"
)

// Machine load (manufacturing, X8, ADR-0054): an OEE-light view per work center over the work orders dated in the
// period (planned and cancelled orders left out).
//   - capacity  = the center's capacity per day (minutes) × the days of the period;
//   - standard  = setup + run minutes per unit × units made (good and scrap), from the order's routing;
//   - actual    = minutes reported on the order's operations;
//   - load %    = actual ÷ capacity (availability);
//   - efficiency % = standard ÷ actual (performance; above 100 means faster than standard);
//   - quality % = good ÷ (good + scrap);
//   - OEE %     = load × efficiency (capped at 100) × quality.

// MachineLoadRow is one work center.
type MachineLoadRow struct {
	Code       string      `json:"code"`
	Name       string      `json:"name"`
	Orders     int         `json:"orders"`
	Capacity   dec.Decimal `json:"capacity_minutes"`
	Standard   dec.Decimal `json:"standard_minutes"`
	Actual     dec.Decimal `json:"actual_minutes"`
	LoadPct    dec.Decimal `json:"load_percent"`
	Efficiency dec.Decimal `json:"efficiency_percent"`
	Good       dec.Decimal `json:"good_qty"`
	Scrap      dec.Decimal `json:"scrap_qty"`
	QualityPct dec.Decimal `json:"quality_percent"`
	OEE        dec.Decimal `json:"oee_percent"`
}

const machineLoadSQL = `
	WITH ops AS (
		SELECT o.work_center_id, w.id AS wo_id, w.qty_done, w.qty_scrap, o.actual_minutes,
		       coalesce(ro.setup_minutes + ro.run_minutes_per_unit * (w.qty_done + w.qty_scrap), o.planned_minutes) AS std
		FROM mfg.work_order_operations o
		JOIN mfg.work_orders w ON w.id = o.work_order_id
		LEFT JOIN mfg.routing_operations ro ON ro.routing_id = w.routing_id AND ro.seq = o.operation_seq
		WHERE w.company_id = $1 AND w.doc_date BETWEEN $2 AND $3 AND w.status NOT IN ('planned', 'cancelled')
	)
	SELECT c.code, c.name, count(DISTINCT ops.wo_id)::int, c.capacity_per_day * ($3::date - $2::date + 1),
	       coalesce(sum(ops.std), 0), coalesce(sum(ops.actual_minutes), 0),
	       coalesce(sum(ops.qty_done), 0), coalesce(sum(ops.qty_scrap), 0)
	FROM mfg.work_centers c LEFT JOIN ops ON ops.work_center_id = c.id
	WHERE c.company_id = $1 AND (c.is_active OR ops.wo_id IS NOT NULL) AND ($4::uuid IS NULL OR c.id = $4)
	GROUP BY c.id, c.code, c.name, c.capacity_per_day
	ORDER BY c.code`

func sharePct(a, b dec.Decimal) dec.Decimal {
	if !b.IsPositive() {
		return dec.Zero
	}
	return dec.Div(a.Mul(dec.I(100)), b).Round(2)
}

// oee combines load, efficiency (capped at 100) and quality, all in percent.
func oee(load, eff, quality dec.Decimal) dec.Decimal {
	if eff.GreaterThan(dec.I(100)) {
		eff = dec.I(100)
	}
	return load.Mul(eff).Mul(quality).Div(dec.I(10000)).Round(2)
}

func init() {
	wrap(listReport{ID: "mfg.machine_load", Title: "Machine load and efficiency", Permission: PermMfg,
		Header: []string{"Code", "Work center", "Orders", "Capacity min", "Standard min", "Actual min", "Load %", "Efficiency %", "Good", "Scrap", "Quality %", "OEE %"}},
		func(ctx context.Context, s *Service, p Params) ([]MachineLoadRow, any, error) {
			rg, err := p.rangeOf()
			if err != nil {
				return nil, nil, err
			}
			wcID, err := p.uuid("work_center_id")
			if err != nil {
				return nil, nil, err
			}
			co, err := company(ctx, uuid.Nil)
			if err != nil {
				return nil, nil, err
			}
			if rg, err = defaultRange(rg); err != nil {
				return nil, nil, err
			}
			out := []MachineLoadRow{}
			err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
				rows, err := tx.Query(ctx, machineLoadSQL, co, rg.From, rg.To, nullUUID(wcID))
				if err != nil {
					return err
				}
				out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (MachineLoadRow, error) {
					var x MachineLoadRow
					err := r.Scan(&x.Code, &x.Name, &x.Orders, &x.Capacity, &x.Standard, &x.Actual, &x.Good, &x.Scrap)
					return x, err
				})
				return err
			})
			var capacity, std, actual, good, scrap dec.Decimal
			for i := range out {
				x := &out[i]
				x.Capacity, x.Standard, x.Actual = dec.Qty(x.Capacity), dec.Qty(x.Standard), dec.Qty(x.Actual)
				x.LoadPct, x.Efficiency, x.QualityPct = sharePct(x.Actual, x.Capacity), sharePct(x.Standard, x.Actual), sharePct(x.Good, x.Good.Add(x.Scrap))
				x.OEE = oee(x.LoadPct, x.Efficiency, x.QualityPct)
				capacity, std, actual = capacity.Add(x.Capacity), std.Add(x.Standard), actual.Add(x.Actual)
				good, scrap = good.Add(x.Good), scrap.Add(x.Scrap)
			}
			load, eff, quality := sharePct(actual, capacity), sharePct(std, actual), sharePct(good, good.Add(scrap))
			tot := map[string]any{"capacity_minutes": capacity, "standard_minutes": std, "actual_minutes": actual, "load_percent": load,
				"efficiency_percent": eff, "quality_percent": quality, "oee_percent": oee(load, eff, quality)}
			return out, tot, err
		},
		func(x MachineLoadRow) []string {
			return []string{x.Code, x.Name, ii(x.Orders), ds(x.Capacity), ds(x.Standard), ds(x.Actual), ds(x.LoadPct), ds(x.Efficiency),
				ds(x.Good), ds(x.Scrap), ds(x.QualityPct), ds(x.OEE)}
		})
}
