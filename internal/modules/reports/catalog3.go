package reports

import (
	"context"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/sales"
)

// Catalog entries of round 3 (doc 13 §3.7–3.9, 3.11, 3.12): manufacturing, HR and payroll,
// customer credit, profit, and the acct statements.

// ---- param helpers ----

func mfgFilterFrom(p Params) (MfgFilter, error) {
	var f MfgFilter
	var err error
	if f.Range, err = p.rangeOf(); err != nil {
		return f, err
	}
	if err = p.uuids([]string{"item_id", "warehouse_id"}, &f.ItemID, &f.WarehouseID); err != nil {
		return f, err
	}
	f.Status, f.Kind = p.str("status"), p.str("kind")
	return f, nil
}

func hrFilterFrom(p Params) (HRFilter, error) {
	var f HRFilter
	var err error
	if f.Range, err = p.rangeOf(); err != nil {
		return f, err
	}
	err = p.uuids([]string{"employee_id", "department_id", "run_id"}, &f.EmployeeID, &f.DepartmentID, &f.RunID)
	return f, err
}

// creditFilterFrom reads the party from party_id, customer_id or vendor_id.
func creditFilterFrom(p Params) (CreditFilter, error) {
	var f CreditFilter
	var err error
	if f.Range, err = p.rangeOf(); err != nil {
		return f, err
	}
	if f.AsOf, err = p.date("as_of"); err != nil {
		return f, err
	}
	for _, k := range []string{"party_id", "customer_id", "vendor_id"} {
		if f.PartyID != uuid.Nil {
			break
		}
		if f.PartyID, err = p.uuid(k); err != nil {
			return f, err
		}
	}
	f.OverdueOnly = p.boolean("overdue") || p.boolean("overdue_only")
	return f, nil
}

func profitParams(p Params) (ProfitFilter, error) {
	var f ProfitFilter
	var err error
	if f.Range, err = p.rangeOf(); err != nil {
		return f, err
	}
	err = p.uuids([]string{"item_id", "vendor_id", "salesperson_id"}, &f.ItemID, &f.VendorID, &f.SalespersonID)
	return f, err
}

func uuidCell(id uuid.UUID) string {
	if id == uuid.Nil {
		return ""
	}
	return id.String()
}

// wrap registers a report computed by another module, returned whole as one page.
func wrap[T any](r listReport, run func(ctx context.Context, s *Service, p Params) ([]T, any, error), cells func(T) []string) {
	register(r, func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[T], error) {
		if pg.Cursor != "" {
			return Page[T]{Items: []T{}}, nil
		}
		rows, totals, err := run(ctx, s, p)
		if err != nil {
			return Page[T]{}, err
		}
		return onePage(pg, rows, totals), nil
	}, cells)
}

func init() {
	// ---------------- manufacturing (§3.7) ----------------
	register(listReport{ID: "mfg.wo_status", Title: "Work order status", Permission: PermMfg,
		Header: []string{"Date", "Work order", "Item code", "Item", "Unit", "Planned", "Done", "Scrap", "Remaining", "Done %", "Status",
			"Planned start", "Planned end", "Late"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[WOStatusRow], error) {
			f, err := mfgFilterFrom(p)
			if err != nil {
				return Page[WOStatusRow]{}, err
			}
			return s.WorkOrderStatus(ctx, f, pg)
		},
		func(x WOStatusRow) []string {
			return []string{x.Date, x.DocNo, x.ItemCode, x.ItemName, x.Uom, ds(x.Planned), ds(x.Done), ds(x.Scrap), ds(x.Remaining), dp(x.DonePct),
				x.Status, sp(x.PlannedStart), sp(x.PlannedEnd), bs(x.Late)}
		})

	register(listReport{ID: "mfg.consumption_vs_bom", Title: "Consumption against BOM", Permission: PermMfg,
		Header: []string{"Date", "Work order", "Status", "Component code", "Component", "Unit", "Required (planned)", "Standard (for output)",
			"Issued", "Variance qty", "Variance %", "Unit cost", "Variance value"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[ConsumptionRow], error) {
			f, err := mfgFilterFrom(p)
			if err != nil {
				return Page[ConsumptionRow]{}, err
			}
			return s.ConsumptionVsBOM(ctx, f, pg)
		},
		func(x ConsumptionRow) []string {
			return []string{x.Date, x.DocNo, x.Status, x.ItemCode, x.ItemName, x.Uom, ds(x.Required), ds(x.Standard), ds(x.Issued),
				ds(x.VarianceQty), dp(x.VariancePct), dp(x.UnitCost), dp(x.VarianceValue)}
		})

	register(listReport{ID: "mfg.yield", Title: "Yield", Permission: PermMfg,
		Header: []string{"Date", "Document", "Kind", "Item code", "Item", "Input qty", "Good qty", "Waste qty", "Yield %", "Input cost", "Waste and loss value"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[YieldRow], error) {
			f, err := mfgFilterFrom(p)
			if err != nil {
				return Page[YieldRow]{}, err
			}
			return s.Yield(ctx, f, pg)
		},
		func(x YieldRow) []string {
			return []string{x.Date, x.DocNo, x.Kind, sp(x.ItemCode), sp(x.ItemName), ds(x.InputQty), ds(x.GoodQty), ds(x.WasteQty), ds(x.YieldPct),
				dp(x.InputCost), dp(x.WasteValue)}
		})

	register(listReport{ID: "mfg.scrap", Title: "Scrap and waste", Permission: PermMfg,
		Header: []string{"Date", "Document", "Kind", "Line", "Item code", "Item", "Qty", "Unit", "Value", "Reason"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[ScrapRow], error) {
			f, err := mfgFilterFrom(p)
			if err != nil {
				return Page[ScrapRow]{}, err
			}
			return s.Scrap(ctx, f, pg)
		},
		func(x ScrapRow) []string {
			return []string{x.Date, x.DocNo, x.Kind, ii(x.LineNo), sp(x.ItemCode), sp(x.ItemName), ds(x.Qty), sp(x.Uom), dp(x.Value), sp(x.Reason)}
		})

	register(listReport{ID: "mfg.cost_vs_standard", Title: "Actual against standard cost", Permission: PermMfg,
		Header: []string{"Date", "Work order", "Status", "Item code", "Item", "Qty made", "Actual", "Standard", "Variance", "Variance %",
			"Unit actual", "Unit standard"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[CostVsStandardRow], error) {
			f, err := mfgFilterFrom(p)
			if err != nil {
				return Page[CostVsStandardRow]{}, err
			}
			return s.CostVsStandard(ctx, f, pg)
		},
		func(x CostVsStandardRow) []string {
			return []string{x.Date, x.DocNo, x.Status, x.ItemCode, x.ItemName, ds(x.Qty), dp(x.Actual), dp(x.Standard), dp(x.Variance),
				dp(x.VariancePct), dp(x.UnitActual), dp(x.UnitStandard)}
		})

	register(listReport{ID: "mfg.wip", Title: "Work in progress", Permission: PermMfg,
		Header: []string{"Date", "Work order", "Status", "Item code", "Item", "Planned", "Done", "Materials issued", "Labor", "Overhead", "Output",
			"Relieved", "WIP balance"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[WIPRow], error) {
			f, err := mfgFilterFrom(p)
			if err != nil {
				return Page[WIPRow]{}, err
			}
			return s.WIP(ctx, f, pg)
		},
		func(x WIPRow) []string {
			return []string{x.Date, x.DocNo, x.Status, x.ItemCode, x.ItemName, ds(x.Planned), ds(x.Done), dp(x.MaterialsIssued), dp(x.Labor),
				dp(x.Overhead), dp(x.Output), dp(x.Relieved), dp(x.Balance)}
		})

	register(listReport{ID: "mfg.mrp_shortage", Title: "MRP shortages", Permission: PermMfg,
		Header: []string{"Need date", "Item code", "Item", "Unit", "Required", "On hand", "Incoming", "Available", "Reorder level", "Shortage",
			"Suggestion", "Status"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[MRPShortageRow], error) {
			var f MRPShortageFilter
			var err error
			if f.RunID, err = p.uuid("run_id"); err != nil {
				return Page[MRPShortageRow]{}, err
			}
			f.Kind, f.Status = p.str("kind"), p.str("status")
			return s.MRPShortage(ctx, f, pg)
		},
		func(x MRPShortageRow) []string {
			return []string{x.NeedDate, x.ItemCode, x.ItemName, x.Uom, ds(x.Demand), ds(x.OnHand), ds(x.Incoming), ds(x.Available),
				ds(x.ReorderLevel), ds(x.Shortage), x.Suggestion, x.Status}
		})

	register(listReport{ID: "mfg.assembly_cost", Title: "Assembly cost", Permission: PermMfg,
		Header: []string{"Date", "Document", "Kind", "Item code", "Item", "Unit", "Qty", "Component cost", "Packing", "Labor", "Overhead and other",
			"Total", "Output cost", "Per unit", "Per kg"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[AssemblyCostRow], error) {
			f, err := mfgFilterFrom(p)
			if err != nil {
				return Page[AssemblyCostRow]{}, err
			}
			return s.AssemblyCost(ctx, f, pg)
		},
		func(x AssemblyCostRow) []string {
			return []string{x.Date, x.DocNo, x.Kind, sp(x.ItemCode), sp(x.ItemName), sp(x.Uom), ds(x.Qty), dp(x.ComponentCost), dp(x.Packing),
				dp(x.Labor), dp(x.Overhead), dp(x.Total), dp(x.OutputCost), dp(x.PerUnit), dp(x.PerKg)}
		})

	// ---------------- HR and payroll (§3.9) ----------------
	register(listReport{ID: "hr.attendance_summary", Title: "Attendance summary", Permission: PermHR,
		Header: []string{"Employee no", "Employee", "Department", "Present", "Half days", "Absent", "Leave", "Unpaid leave", "Holidays", "Weekly off",
			"Late count", "Late minutes", "Worked hours", "Overtime hours"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[AttendanceSummaryRow], error) {
			f, err := hrFilterFrom(p)
			if err != nil {
				return Page[AttendanceSummaryRow]{}, err
			}
			return s.AttendanceSummary(ctx, f, pg)
		},
		func(x AttendanceSummaryRow) []string {
			return []string{x.EmployeeNo, x.Name, sp(x.Department), i64(x.Present), i64(x.HalfDay), i64(x.Absent), i64(x.Leave), i64(x.UnpaidLeave),
				i64(x.Holiday), i64(x.WeeklyOff), i64(x.LateCount), i64(x.LateMinutes), ds(x.WorkedHours), ds(x.OTHours)}
		})

	register(listReport{ID: "hr.late_absent", Title: "Late and absent", Permission: PermHR,
		Header: []string{"Date", "Employee no", "Employee", "Shift", "First in", "Late minutes", "Early minutes", "Status"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[LateAbsentRow], error) {
			f, err := hrFilterFrom(p)
			if err != nil {
				return Page[LateAbsentRow]{}, err
			}
			return s.LateAbsent(ctx, f, p.str("only"), pg)
		},
		func(x LateAbsentRow) []string {
			return []string{x.Date, x.EmployeeNo, x.Name, sp(x.Shift), sp(x.FirstIn), ii(x.LateMinutes), ii(x.EarlyMinutes), x.Status}
		})

	register(listReport{ID: "hr.overtime", Title: "Overtime", Permission: PermHR,
		Header: []string{"Employee no", "Employee", "Department", "Overtime hours", "Holiday overtime hours", "Paid hours", "Amount"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[OvertimeRow], error) {
			f, err := hrFilterFrom(p)
			if err != nil {
				return Page[OvertimeRow]{}, err
			}
			return s.Overtime(ctx, f, pg)
		},
		func(x OvertimeRow) []string {
			return []string{x.EmployeeNo, x.Name, sp(x.Department), ds(x.OTHours), ds(x.HolidayHours), ds(x.PayHours), dp(x.Amount)}
		})

	register(listReport{ID: "hr.leave_balances", Title: "Leave balances", Permission: PermHR,
		Header: []string{"Employee no", "Employee", "Leave type", "Leave", "Year", "Opening", "Accrued", "Taken", "Encashed", "Lapsed", "Balance"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[LeaveBalanceRow], error) {
			f, err := hrFilterFrom(p)
			if err != nil {
				return Page[LeaveBalanceRow]{}, err
			}
			year, err := p.integer("year", 0, 1900, 2999)
			if err != nil {
				return Page[LeaveBalanceRow]{}, err
			}
			typeID, err := p.uuid("leave_type_id")
			if err != nil {
				return Page[LeaveBalanceRow]{}, err
			}
			return s.LeaveBalances(ctx, f, year, typeID, pg)
		},
		func(x LeaveBalanceRow) []string {
			return []string{x.EmployeeNo, x.Name, x.LeaveType, x.TypeName, ii(x.Year), ds(x.Opening), ds(x.Accrued), ds(x.Taken), ds(x.Encashed),
				ds(x.Lapsed), ds(x.Balance)}
		})

	register(listReport{ID: "payroll.register", Title: "Payroll register", Permission: PermHR,
		Header: []string{"Run", "Period start", "Period end", "Employee no", "Employee", "Department", "Gross", "Deductions",
			"Employer contributions", "Net", "Tax", "Components", "Error"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[PayrollRegisterRow], error) {
			f, err := hrFilterFrom(p)
			if err != nil {
				return Page[PayrollRegisterRow]{}, err
			}
			return s.PayrollRegister(ctx, f, pg)
		},
		func(x PayrollRegisterRow) []string {
			return []string{x.RunNo, x.PeriodStart, x.PeriodEnd, x.EmployeeNo, x.Name, sp(x.Department), ds(x.Gross), ds(x.Deductions),
				ds(x.EmployerContributions), ds(x.Net), ds(x.Tax), componentsCell(x.Components), sp(x.Error)}
		})

	register(listReport{ID: "payroll.salary_sheet", Title: "Salary sheet by department", Permission: PermHR,
		Header: []string{"Department code", "Department", "Headcount", "Gross", "Deductions", "Employer contributions", "Net"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[SalarySheetRow], error) {
			f, err := hrFilterFrom(p)
			if err != nil {
				return Page[SalarySheetRow]{}, err
			}
			return s.SalarySheet(ctx, f, pg)
		},
		func(x SalarySheetRow) []string {
			return []string{x.Code, x.Name, i64(x.Headcount), ds(x.Gross), ds(x.Deductions), ds(x.EmployerContributions), ds(x.Net)}
		})

	register(listReport{ID: "payroll.statutory", Title: "Statutory contributions", Permission: PermHR,
		Header: []string{"Period start", "Scheme", "Employee no", "Employee", "ID number", "Base", "Employee share", "Employer share", "Total"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[StatutoryRow], error) {
			f, err := hrFilterFrom(p)
			if err != nil {
				return Page[StatutoryRow]{}, err
			}
			return s.Statutory(ctx, f, pg)
		},
		func(x StatutoryRow) []string {
			return []string{x.PeriodStart, x.Scheme, x.EmployeeNo, x.Name, sp(x.NationalID), ds(x.Base), ds(x.EmployeeShare), ds(x.EmployerShare),
				ds(x.Total)}
		})

	register(listReport{ID: "hr.headcount_turnover", Title: "Headcount and turnover", Permission: PermHR,
		Header: []string{"Month", "Opening", "Joined", "Left", "Closing", "Turnover %"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[HeadcountRow], error) {
			f, err := hrFilterFrom(p)
			if err != nil {
				return Page[HeadcountRow]{}, err
			}
			return s.HeadcountTurnover(ctx, f, pg)
		},
		func(x HeadcountRow) []string {
			return []string{x.Month, i64(x.Opening), i64(x.Joined), i64(x.Left), i64(x.Closing), dp(x.TurnoverPct)}
		})

	// ---------------- customer credit (§3.11) ----------------
	register(listReport{ID: "credit.outstanding", Title: "Outstanding by customer", Permission: PermCredit,
		Header: []string{"Customer code", "Customer", "Phone", "Balance", "Overdue", "Oldest overdue", "Days overdue", "Credit limit",
			"Available credit", "Last payment date", "Last payment"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[OutstandingRow], error) {
			f, err := creditFilterFrom(p)
			if err != nil {
				return Page[OutstandingRow]{}, err
			}
			return s.Outstanding(ctx, f, pg)
		},
		func(x OutstandingRow) []string {
			return []string{x.Code, x.Name, sp(x.Phone), ds(x.Balance), ds(x.Overdue), sp(x.OldestDue), ii(x.DaysOverdue), ds(x.CreditLimit),
				dp(x.Available), sp(x.LastPaymentDate), dp(x.LastPayment)}
		})

	register(listReport{ID: "credit.installments", Title: "Installments", Permission: PermCredit,
		Header: []string{"Due date", "Customer", "Phone", "Plan", "Frequency", "Installment", "Of", "Amount", "Paid", "Open", "Status",
			"Days overdue", "Late fee", "Late fee open"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[InstallmentRow], error) {
			f, err := creditFilterFrom(p)
			if err != nil {
				return Page[InstallmentRow]{}, err
			}
			return s.Installments(ctx, f, p.str("status"), pg)
		},
		func(x InstallmentRow) []string {
			return []string{x.DueDate, x.Customer, sp(x.Phone), x.Plan, x.Frequency, ii(x.No), ii(x.Count), ds(x.Amount), ds(x.Paid), ds(x.Open),
				x.Status, ii(x.DaysOverdue), ds(x.LateFee), ds(x.LateFeeOpen)}
		})

	register(listReport{ID: "credit.limit_breaches", Title: "Credit limit breaches", Permission: PermCredit,
		Header: []string{"Customer code", "Customer", "Phone", "Credit limit", "Balance", "Over by", "Overdue", "Policy", "Last credit sale",
			"Last credit sale no", "Last credit sale by"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[LimitBreachRow], error) {
			f, err := creditFilterFrom(p)
			if err != nil {
				return Page[LimitBreachRow]{}, err
			}
			return s.LimitBreaches(ctx, f, pg)
		},
		func(x LimitBreachRow) []string {
			return []string{x.Code, x.Name, sp(x.Phone), ds(x.CreditLimit), ds(x.Balance), ds(x.OverBy), ds(x.Overdue), x.Policy, sp(x.LastSaleDate),
				sp(x.LastSaleNo), sp(x.LastSaleUser)}
		})

	register(listReport{ID: "credit.collections", Title: "Collections", Permission: PermCredit,
		Header: []string{"Date", "Receipt", "Customer", "Method", "Purpose", "Amount", "Allocated", "Reference", "Collected by"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[CollectionRow], error) {
			f, err := creditFilterFrom(p)
			if err != nil {
				return Page[CollectionRow]{}, err
			}
			collector, err := p.uuid("collected_by")
			if err != nil {
				return Page[CollectionRow]{}, err
			}
			return s.Collections(ctx, f, p.str("method"), collector, pg)
		},
		func(x CollectionRow) []string {
			return []string{x.Date, x.DocNo, x.Customer, x.Method, x.Purpose, ds(x.Amount), ds(x.Allocated), sp(x.Reference), sp(x.CollectedBy)}
		})

	register(listReport{ID: "credit.vendor_payables", Title: "Vendor payables", Permission: PermCredit,
		Header: []string{"Due date", "Vendor", "Source", "Document", "Document date", "Amount", "Open", "Days overdue"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[PayableRow], error) {
			f, err := creditFilterFrom(p)
			if err != nil {
				return Page[PayableRow]{}, err
			}
			return s.VendorPayables(ctx, f, pg)
		},
		func(x PayableRow) []string {
			return []string{x.DueDate, x.Vendor, x.SourceType, x.DocNo, x.DocDate, ds(x.Amount), ds(x.Open), ii(x.DaysOverdue)}
		})

	// The sales module's credit lists, for export and scheduling.
	wrap(listReport{ID: "credit.due_overdue", Title: "Due and overdue", Permission: PermCredit, Path: "/sales/due",
		Header: []string{"Customer", "Document", "Source", "Document date", "Due date", "Installment", "Amount", "Open", "Days overdue", "Bucket"}},
		func(ctx context.Context, s *Service, p Params) ([]sales.DueRow, any, error) {
			f, err := creditFilterFrom(p)
			if err != nil {
				return nil, nil, err
			}
			co, err := company(ctx, uuid.Nil)
			if err != nil {
				return nil, nil, err
			}
			dl, err := s.sales().DueList(ctx, sales.DueFilter{CompanyID: co, PartyID: f.PartyID, AsOf: f.AsOf, OverdueOnly: f.OverdueOnly, Side: acct.SideAR})
			if err != nil {
				return nil, nil, err
			}
			return dl.Rows, struct {
				AsOf      string              `json:"as_of"`
				Total     string              `json:"total"`
				Customers []sales.DueCustomer `json:"customers"`
			}{ymd(dl.AsOf), dl.Total.String(), dl.Customers}, nil
		},
		func(x sales.DueRow) []string {
			inst := ""
			if x.InstallmentNo > 0 {
				inst = ii(x.InstallmentNo)
			}
			return []string{x.PartyName, x.DocNo, x.SourceType, ymd(x.DocDate), ymd(x.DueDate), inst, ds(x.Amount), ds(x.Open), ii(x.DaysOverdue), x.Bucket}
		})

	wrap(listReport{ID: "credit.loans", Title: "Customer loans", Permission: PermCredit, Path: "/sales/loans/summary",
		Header: []string{"Party", "Lent", "Recovered", "Outstanding", "Overdue"}},
		func(ctx context.Context, s *Service, p Params) ([]sales.LoanSummaryRow, any, error) {
			f, err := creditFilterFrom(p)
			if err != nil {
				return nil, nil, err
			}
			co, err := company(ctx, uuid.Nil)
			if err != nil {
				return nil, nil, err
			}
			ls, err := s.sales().LoanSummary(ctx, co, f.Range.From, f.Range.To, f.AsOf)
			if err != nil {
				return nil, nil, err
			}
			return ls.Rows, struct {
				Lent        string `json:"lent"`
				Recovered   string `json:"recovered"`
				Outstanding string `json:"outstanding"`
			}{ls.Lent.String(), ls.Recovered.String(), ls.Outstanding.String()}, nil
		},
		func(x sales.LoanSummaryRow) []string {
			return []string{x.PartyName, ds(x.Lent), ds(x.Recovered), ds(x.Outstanding), ds(x.Overdue)}
		})

	wrap(listReport{ID: "credit.on_approval", Title: "Goods on approval", Permission: PermCredit, Path: "/sales/on-approval",
		Header: []string{"Note", "Date", "Return by", "Customer", "Item", "Qty", "Sale value"}},
		func(ctx context.Context, s *Service, p Params) ([]sales.OnApprovalRow, any, error) {
			f, err := creditFilterFrom(p)
			if err != nil {
				return nil, nil, err
			}
			co, err := company(ctx, uuid.Nil)
			if err != nil {
				return nil, nil, err
			}
			rows, err := s.sales().ItemsOnApproval(ctx, co, f.PartyID)
			return rows, nil, err
		},
		func(x sales.OnApprovalRow) []string {
			ret := ""
			if x.ReturnBy != nil {
				ret = ymd(*x.ReturnBy)
			}
			return []string{x.DocNo, ymd(x.DocDate), ret, x.CustomerName, x.ItemName, ds(x.Qty), ds(x.SaleValue)}
		})

	// ---------------- profit (§3.12) ----------------
	register(listReport{ID: "profit.by_bundle", Title: "Profit by bundle", Permission: PermProfit,
		Header: []string{"Item code", "Bundle", "Type", "Qty", "Revenue", "Component cost", "Packing", "Labor", "Cost", "Profit", "Margin %", "Estimated"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[BundleProfitRow], error) {
			f, err := profitParams(p)
			if err != nil {
				return Page[BundleProfitRow]{}, err
			}
			return s.ProfitByBundle(ctx, f, pg)
		},
		func(x BundleProfitRow) []string {
			return []string{x.Code, x.Name, x.ItemType, ds(x.Qty), ds(x.Revenue), ds(x.ComponentCost), ds(x.Packing), ds(x.Labor), ds(x.Cost),
				ds(x.Profit), dp(x.MarginPct), bs(x.Estimated)}
		})

	register(listReport{ID: "profit.by_vendor", Title: "Profit by vendor", Permission: PermProfit,
		Header: []string{"Vendor code", "Vendor", "Qty", "Revenue", "Cost", "Profit", "Margin %", "Estimated revenue", "Estimated"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[VendorProfitRow], error) {
			f, err := profitParams(p)
			if err != nil {
				return Page[VendorProfitRow]{}, err
			}
			return s.ProfitByVendor(ctx, f, pg)
		},
		func(x VendorProfitRow) []string {
			return []string{sp(x.Code), x.Name, ds(x.Qty), ds(x.Revenue), ds(x.Cost), ds(x.Profit), dp(x.MarginPct), ds(x.EstimatedRevenue), bs(x.Estimated)}
		})

	register(listReport{ID: "profit.by_salesperson", Title: "Profit by salesperson", Permission: PermProfit,
		Header: []string{"Salesperson", "Qty", "Revenue", "Cost", "Profit", "Margin %", "Commission", "Net profit"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[SalespersonProfitRow], error) {
			f, err := profitParams(p)
			if err != nil {
				return Page[SalespersonProfitRow]{}, err
			}
			return s.ProfitBySalesperson(ctx, f, pg)
		},
		func(x SalespersonProfitRow) []string {
			return []string{x.Name, ds(x.Qty), ds(x.Revenue), ds(x.Cost), ds(x.Profit), dp(x.MarginPct), ds(x.Commission), ds(x.NetProfit)}
		})

	register(listReport{ID: "profit.trend", Title: "Profit trend", Permission: PermProfit,
		Header: []string{"Month", "Revenue", "Cost", "Gross profit", "Margin %", "Expenses", "Net profit", "Net %"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[TrendRow], error) {
			f, err := profitParams(p)
			if err != nil {
				return Page[TrendRow]{}, err
			}
			return s.ProfitTrend(ctx, f, pg)
		},
		func(x TrendRow) []string {
			return []string{x.Month, ds(x.Revenue), ds(x.Cost), ds(x.GrossProfit), dp(x.MarginPct), ds(x.Expenses), ds(x.NetProfit), dp(x.NetPct)}
		})

	register(listReport{ID: "profit.loss", Title: "Losses", Permission: PermProfit,
		Header: []string{"Date", "Source", "Kind", "Document type", "Document", "Item", "Party", "Reason", "Amount"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[LossRow], error) {
			f, err := profitParams(p)
			if err != nil {
				return Page[LossRow]{}, err
			}
			return s.Losses(ctx, f, p.str("source"), pg)
		},
		func(x LossRow) []string {
			return []string{x.Date, x.Source, x.Kind, x.SourceType, x.DocNo, sp(x.Item), sp(x.Party), x.Reason, ds(x.Amount)}
		})

	register(listReport{ID: "profit.cost_reconciliation", Title: "Stock cost reconciliation", Permission: PermProfit,
		Header: []string{"Line", "Description", "Amount", "In total"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[ReconLine], error) {
			f, err := profitParams(p)
			if err != nil {
				return Page[ReconLine]{}, err
			}
			return s.CostReconciliation(ctx, f, pg)
		},
		func(x ReconLine) []string { return []string{x.Key, x.Label, ds(x.Amount), bs(x.InTotal)} })

	// ---------------- financial statements (acct module, §3.8) ----------------
	register(listReport{ID: "acct.trial_balance", Title: "Trial balance", Permission: PermAcct, Path: "/acct/reports/trial-balance",
		Header: []string{"Code", "Account", "Type", "Opening", "Debit", "Credit", "Closing", "Closing debit", "Closing credit"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[acct.TBRow], error) {
			return s.AcctTrialBalance(ctx, p, pg)
		},
		func(x acct.TBRow) []string {
			return []string{x.Code, x.Name, x.Type, ds(x.Opening), ds(x.Debit), ds(x.Credit), ds(x.Closing), ds(x.ClosingDebit), ds(x.ClosingCredit)}
		})

	statement := []string{"Section", "Kind", "Code", "Account", "Amount"}
	statementCells := func(x StatementRow) []string { return []string{x.Section, x.Kind, x.Code, x.Name, ds(x.Amount)} }
	register(listReport{ID: "acct.profit_and_loss", Title: "Profit and loss", Permission: PermAcct, Path: "/acct/reports/profit-loss",
		Header: statement},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[StatementRow], error) {
			return s.AcctProfitLoss(ctx, p, pg)
		},
		statementCells)
	register(listReport{ID: "acct.balance_sheet", Title: "Balance sheet", Permission: PermAcct, Path: "/acct/reports/balance-sheet",
		Header: statement},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[StatementRow], error) {
			return s.AcctBalanceSheet(ctx, p, pg)
		},
		statementCells)

	glCells := func(x acct.GLRow) []string {
		return []string{ymd(x.Date.Time), x.DocNo, x.Kind, x.SourceType, x.Memo, sp(x.PartyName), ds(x.Debit), ds(x.Credit), ds(x.Balance)}
	}
	register(listReport{ID: "acct.general_ledger", Title: "General ledger", Permission: PermAcct, Path: "/acct/reports/general-ledger",
		Header: []string{"Date", "Journal", "Kind", "Source", "Memo", "Party", "Debit", "Credit", "Balance"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[acct.GLRow], error) {
			return s.AcctGeneralLedger(ctx, p, pg)
		},
		glCells)

	register(listReport{ID: "acct.cash_book", Title: "Cash book", Permission: PermAcct, Path: "/acct/reports/cash-book",
		Header: []string{"Account code", "Account", "Kind", "Date", "Journal", "Source", "Memo", "Party", "Receipt", "Payment", "Balance"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[CashBookRow], error) {
			return s.AcctCashBook(ctx, p, pg)
		},
		func(x CashBookRow) []string {
			return []string{x.AccountCode, x.AccountName, x.Kind, ymd(x.Date.Time), x.DocNo, x.SourceType, x.Memo, sp(x.PartyName), ds(x.Debit),
				ds(x.Credit), ds(x.Balance)}
		})

	partyAgingHeader := []string{"Code", "Party", "Phone", "Not due", "1-30", "31-60", "61-90", "Over 90", "Credits", "Total", "Oldest due"}
	agingCells := func(x acct.AgingRow) []string {
		oldest := ""
		if x.OldestDue != nil {
			oldest = ymd(x.OldestDue.Time)
		}
		return []string{x.Code, x.Name, sp(x.Phone), ds(x.NotDue), ds(x.D1to30), ds(x.D31to60), ds(x.D61to90), ds(x.Over90), ds(x.Credits),
			ds(x.Total), oldest}
	}
	register(listReport{ID: "acct.ar_aging", Title: "Receivables aging", Permission: PermAcct, Path: "/acct/reports/ar-aging", Header: partyAgingHeader},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[acct.AgingRow], error) {
			return s.AcctAging(ctx, acct.SideAR, p, pg)
		}, agingCells)
	register(listReport{ID: "acct.ap_aging", Title: "Payables aging", Permission: PermAcct, Path: "/acct/reports/ap-aging", Header: partyAgingHeader},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[acct.AgingRow], error) {
			return s.AcctAging(ctx, acct.SideAP, p, pg)
		}, agingCells)
}
