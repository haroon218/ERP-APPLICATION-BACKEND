package reports

import (
	"context"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/shared/apperr"
)

// Catalog entries of round 2 (doc 13 §3.2–3.4, 3.6, 3.10): inventory, warehouse, purchase, POS and
// audit lists. Each reads its filters from Params, so JSON pages, CSV and XLSX exports and the
// scheduler share one parser per report.

// ---- more cell formatting ----

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func tp(t *time.Time) string {
	if t == nil {
		return ""
	}
	return ts(*t)
}

func up(id *uuid.UUID) string {
	if id == nil {
		return ""
	}
	return id.String()
}

func bs(b bool) string { return strconv.FormatBool(b) }

func ii(i int) string { return strconv.Itoa(i) }

// ---- param helpers ----

// uuids reads several uuid parameters at once, stopping at the first bad one.
func (p Params) uuids(keys []string, dst ...*uuid.UUID) error {
	for i, k := range keys {
		v, err := p.uuid(k)
		if err != nil {
			return err
		}
		*dst[i] = v
	}
	return nil
}

func (p Params) optBool(key string) (*bool, error) {
	switch p.str(key) {
	case "":
		return nil, nil
	case "true", "1", "yes":
		b := true
		return &b, nil
	case "false", "0", "no":
		b := false
		return &b, nil
	}
	return nil, apperr.Validation("invalid_query", "Parameter %q must be true or false.", key)
}

func posFilterFrom(p Params) (POSFilter, error) {
	var f POSFilter
	var err error
	if f.Range, err = p.rangeOf(); err != nil {
		return f, err
	}
	err = p.uuids([]string{"terminal_id", "user_id"}, &f.TerminalID, &f.UserID)
	return f, err
}

func auditFilterFrom(p Params) (AuditFilter, error) {
	var f AuditFilter
	var err error
	if f.Range, err = p.rangeOf(); err != nil {
		return f, err
	}
	if f.UserID, err = p.uuid("user_id"); err != nil {
		return f, err
	}
	f.Entity, f.Action = p.str("entity"), p.str("action")
	return f, nil
}

// agingHeader names the bucket columns of inventory.stock_aging from its buckets parameter.
func agingHeader(p Params) []string {
	edges, err := parseEdges(p.str("buckets"))
	if err != nil || edges == nil {
		edges = defaultEdges
	}
	h := []string{"Item code", "Item", "Unit", "Qty", "Value", "Oldest receipt"}
	for _, l := range bucketLabels(edges) {
		h = append(h, l+" days qty", l+" days value")
	}
	return h
}

func init() {
	// ---------------- inventory ----------------
	register(listReport{ID: "inventory.stock_ledger", Title: "Stock ledger", Permission: PermInventory,
		Header: []string{"Date", "Seq", "Move", "Document type", "Document", "Party", "Warehouse", "Lot", "State", "Qty", "Qty (2nd unit)",
			"Unit cost", "Value", "Balance qty", "Balance value"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[LedgerRow], error) {
			var f LedgerFilter
			var err error
			if f.Range, err = p.rangeOf(); err != nil {
				return Page[LedgerRow]{}, err
			}
			if err = p.uuids([]string{"item_id", "lot_id", "warehouse_id"}, &f.ItemID, &f.LotID, &f.WarehouseID); err != nil {
				return Page[LedgerRow]{}, err
			}
			return s.StockLedger(ctx, f, pg)
		},
		func(x LedgerRow) []string {
			return []string{x.Date, i64(x.Seq), x.MoveType, x.SourceType, x.DocNo, sp(x.PartyName), x.WarehouseCode, sp(x.LotNo), x.State,
				ds(x.Qty), ds(x.Qty2), dp(x.UnitCost), dp(x.Value), ds(x.BalanceQty), dp(x.BalanceValue)}
		})

	register(listReport{ID: "inventory.stock_aging", Title: "Stock aging", Permission: PermInventory,
		Header: agingHeader(Params{}), HeaderFor: agingHeader},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[AgingRow], error) {
			var f AgingFilter
			var err error
			if f.AsOf, err = p.date("as_of"); err != nil {
				return Page[AgingRow]{}, err
			}
			if f.Edges, err = parseEdges(p.str("buckets")); err != nil {
				return Page[AgingRow]{}, err
			}
			if f.CategoryID, err = p.uuid("category_id"); err != nil {
				return Page[AgingRow]{}, err
			}
			f.Query = p.str("q")
			return s.StockAging(ctx, f, pg)
		},
		func(x AgingRow) []string {
			out := []string{x.Code, x.Name, x.BaseUomCode, ds(x.Qty), dp(x.Value), sp(x.OldestDate)}
			for _, b := range x.Buckets {
				out = append(out, ds(b.Qty), dp(b.Value))
			}
			return out
		})

	register(listReport{ID: "inventory.abc", Title: "ABC analysis", Permission: PermInventory,
		Header: []string{"Item code", "Item", "Value", "Share %", "Cumulative %", "Class"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[ABCRow], error) {
			var f ABCFilter
			var err error
			if f.Range, err = p.rangeOf(); err != nil {
				return Page[ABCRow]{}, err
			}
			if f.APct, err = p.integer("a_pct", 80, 1, 99); err != nil {
				return Page[ABCRow]{}, err
			}
			if f.BPct, err = p.integer("b_pct", 95, 2, 100); err != nil {
				return Page[ABCRow]{}, err
			}
			if f.CategoryID, err = p.uuid("category_id"); err != nil {
				return Page[ABCRow]{}, err
			}
			f.Basis = p.str("basis")
			return s.ABC(ctx, f, pg)
		},
		func(x ABCRow) []string {
			return []string{x.Code, x.Name, dp(x.Value), ds(x.SharePct), ds(x.CumPct), x.Class}
		})

	register(listReport{ID: "inventory.turnover", Title: "Inventory turnover", Permission: PermInventory,
		Header: []string{"Item code", "Item", "COGS", "Avg stock value", "Turns", "Days on hand"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[TurnoverRow], error) {
			var f TurnoverFilter
			var err error
			if f.Range, err = p.rangeOf(); err != nil {
				return Page[TurnoverRow]{}, err
			}
			if f.CategoryID, err = p.uuid("category_id"); err != nil {
				return Page[TurnoverRow]{}, err
			}
			f.Query = p.str("q")
			return s.Turnover(ctx, f, pg)
		},
		func(x TurnoverRow) []string {
			return []string{x.Code, x.Name, dp(x.COGS), dp(x.AvgValue), dp(x.Turns), dp(x.DaysOnHand)}
		})

	register(listReport{ID: "inventory.adjustments", Title: "Stock adjustments", Permission: PermInventory,
		Header: []string{"Date", "Document", "Kind", "Status", "Warehouse", "Line", "Item code", "Item", "Lot", "Qty change", "Unit", "Value", "Reason", "User"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[AdjustmentRow], error) {
			var f AdjustmentFilter
			var err error
			if f.Range, err = p.rangeOf(); err != nil {
				return Page[AdjustmentRow]{}, err
			}
			if err = p.uuids([]string{"reason_id", "user_id", "warehouse_id"}, &f.ReasonID, &f.UserID, &f.WarehouseID); err != nil {
				return Page[AdjustmentRow]{}, err
			}
			f.Status = p.str("status")
			return s.Adjustments(ctx, f, pg)
		},
		func(x AdjustmentRow) []string {
			return []string{x.Date, x.DocNo, x.Kind, x.Status, x.WarehouseCode, ii(x.LineNo), x.ItemCode, x.ItemName, sp(x.LotNo), ds(x.QtyDelta), x.Uom,
				dp(x.Value), sp(x.Reason), sp(x.User)}
		})

	register(listReport{ID: "inventory.transfers", Title: "Stock transfers", Permission: PermInventory,
		Header: []string{"Date", "Document", "Status", "From", "To", "Line", "Item code", "Item", "Lot", "Unit", "Qty", "Received", "In transit", "Shipped at", "Received at"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[TransferRow], error) {
			var f TransferFilter
			var err error
			if f.Range, err = p.rangeOf(); err != nil {
				return Page[TransferRow]{}, err
			}
			if err = p.uuids([]string{"from_warehouse_id", "to_warehouse_id"}, &f.FromWarehouseID, &f.ToWarehouseID); err != nil {
				return Page[TransferRow]{}, err
			}
			f.Status = p.str("status")
			return s.Transfers(ctx, f, pg)
		},
		func(x TransferRow) []string {
			return []string{x.Date, x.DocNo, x.Status, x.FromCode, x.ToCode, ii(x.LineNo), x.ItemCode, x.ItemName, sp(x.LotNo), x.Uom, ds(x.Qty),
				ds(x.Received), ds(x.InTransit), tp(x.ShippedAt), tp(x.ReceivedAt)}
		})

	register(listReport{ID: "inventory.lot_trace", Title: "Lot trace", Permission: PermInventory,
		Header: []string{"Level", "Item code", "Item", "Lot", "Date", "Move", "Document type", "Document", "Party", "Qty", "Unit", "Value"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[LotTraceRow], error) {
			var f LotTraceFilter
			var err error
			if f.LotID, err = p.uuid("lot_id"); err != nil {
				return Page[LotTraceRow]{}, err
			}
			f.Direction = p.str("direction")
			return s.LotTrace(ctx, f, pg)
		},
		func(x LotTraceRow) []string {
			return []string{ii(x.Level), x.ItemCode, x.ItemName, x.LotNo, x.Date, x.MoveType, x.SourceType, x.DocNo, sp(x.PartyName), ds(x.Qty), x.Uom, dp(x.Value)}
		})

	register(listReport{ID: "inventory.weight_variance", Title: "Weight variance", Permission: PermInventory,
		Header: []string{"Date", "Document type", "Document", "Item code", "Item", "Lot", "Unit", "Expected", "Actual", "Difference", "Value"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[WeightVarianceRow], error) {
			var f WeightVarianceFilter
			var err error
			if f.Range, err = p.rangeOf(); err != nil {
				return Page[WeightVarianceRow]{}, err
			}
			if err = p.uuids([]string{"item_id", "lot_id"}, &f.ItemID, &f.LotID); err != nil {
				return Page[WeightVarianceRow]{}, err
			}
			return s.WeightVariance(ctx, f, pg)
		},
		func(x WeightVarianceRow) []string {
			return []string{x.Date, x.SourceType, x.DocNo, x.ItemCode, x.ItemName, sp(x.LotNo), sp(x.Uom2), ds(x.Expected), ds(x.Actual), ds(x.Diff), dp(x.Value)}
		})

	// ---------------- warehouse ----------------
	register(listReport{ID: "wms.inbound_outbound", Title: "Inbound and outbound", Permission: PermWMS,
		Header: []string{"Date", "Receipts", "Lines in", "Qty in", "Shipments", "Lines out", "Qty out"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[InOutRow], error) {
			var f WMSFilter
			var err error
			if f.Range, err = p.rangeOf(); err != nil {
				return Page[InOutRow]{}, err
			}
			if f.WarehouseID, err = p.uuid("warehouse_id"); err != nil {
				return Page[InOutRow]{}, err
			}
			return s.InboundOutbound(ctx, f, pg)
		},
		func(x InOutRow) []string {
			return []string{x.Date, i64(x.Receipts), i64(x.LinesIn), ds(x.QtyIn), i64(x.Shipments), i64(x.LinesOut), ds(x.QtyOut)}
		})

	register(listReport{ID: "wms.productivity", Title: "Warehouse productivity", Permission: PermWMS,
		Header: []string{"Worker", "Task type", "Tasks", "Short", "Qty", "Avg minutes"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[ProductivityRow], error) {
			var f ProductivityFilter
			var err error
			if f.Range, err = p.rangeOf(); err != nil {
				return Page[ProductivityRow]{}, err
			}
			if err = p.uuids([]string{"warehouse_id", "worker_id"}, &f.WarehouseID, &f.WorkerID); err != nil {
				return Page[ProductivityRow]{}, err
			}
			f.TaskType = p.str("task_type")
			return s.Productivity(ctx, f, pg)
		},
		func(x ProductivityRow) []string {
			return []string{x.WorkerName, x.TaskType, i64(x.Tasks), i64(x.Short), ds(x.Qty), dp(x.AvgMinutes)}
		})

	register(listReport{ID: "wms.putaway_pending", Title: "Putaway pending", Permission: PermWMS,
		Header: []string{"Created", "Waiting hours", "Status", "Warehouse", "Item code", "Item", "Lot", "Qty", "Unit", "From bin", "Suggested bin", "Assigned to"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[PutawayPendingRow], error) {
			var f PutawayPendingFilter
			if err := p.uuids([]string{"warehouse_id", "item_id"}, &f.WarehouseID, &f.ItemID); err != nil {
				return Page[PutawayPendingRow]{}, err
			}
			return s.PutawayPending(ctx, f, pg)
		},
		func(x PutawayPendingRow) []string {
			return []string{ts(x.CreatedAt), ds(x.WaitingHours), x.Status, x.WarehouseCode, x.ItemCode, x.ItemName, sp(x.LotNo), ds(x.Qty), x.Uom,
				sp(x.FromBin), sp(x.SuggestedBin), sp(x.AssignedTo)}
		})

	register(listReport{ID: "wms.bin_utilization", Title: "Bin utilization", Permission: PermWMS,
		Header: []string{"Warehouse", "Bin", "Path", "Type", "Frozen", "Items", "Capacity qty", "Used qty", "Used qty %", "Capacity weight", "Used weight", "Used weight %"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[BinUtilizationRow], error) {
			var f BinUtilizationFilter
			if err := p.uuids([]string{"warehouse_id", "zone_id"}, &f.WarehouseID, &f.ZoneID); err != nil {
				return Page[BinUtilizationRow]{}, err
			}
			f.BinType = p.str("bin_type")
			return s.BinUtilization(ctx, f, pg)
		},
		func(x BinUtilizationRow) []string {
			return []string{x.WarehouseCode, x.Code, x.Path, x.BinType, bs(x.Frozen), i64(x.Items), dp(x.CapacityQty), ds(x.UsedQty), dp(x.UsedQtyPct),
				dp(x.CapacityWeight), ds(x.UsedWeight), dp(x.UsedWeightPct)}
		})

	register(listReport{ID: "wms.count_variance", Title: "Count variance", Permission: PermWMS,
		Header: []string{"Date", "Count", "Count status", "Line", "Bin", "Item code", "Item", "Lot", "System qty", "Counted", "Variance", "Variance value", "Line status"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[CountVarianceRow], error) {
			var f CountVarianceFilter
			var err error
			if f.Range, err = p.rangeOf(); err != nil {
				return Page[CountVarianceRow]{}, err
			}
			if err = p.uuids([]string{"count_id", "warehouse_id"}, &f.CountID, &f.WarehouseID); err != nil {
				return Page[CountVarianceRow]{}, err
			}
			f.OnlyVariance = p.boolean("only_variance")
			return s.CountVariance(ctx, f, pg)
		},
		func(x CountVarianceRow) []string {
			return []string{x.Date, x.DocNo, x.CountStatus, ii(x.LineNo), sp(x.BinCode), x.ItemCode, x.ItemName, sp(x.LotNo), ds(x.SystemQty), dp(x.CountedQty),
				ds(x.Variance), dp(x.VarianceValue), x.LineStatus}
		})

	register(listReport{ID: "wms.dispatch", Title: "Dispatch", Permission: PermWMS,
		Header: []string{"Date", "Shipment", "Status", "Carrier", "Vehicle", "Tracking", "Packages", "Weight", "Dispatched at", "Delivered at", "POD", "Received by"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[DispatchRow], error) {
			var f DispatchFilter
			var err error
			if f.Range, err = p.rangeOf(); err != nil {
				return Page[DispatchRow]{}, err
			}
			if f.WarehouseID, err = p.uuid("warehouse_id"); err != nil {
				return Page[DispatchRow]{}, err
			}
			f.Carrier, f.Status = p.str("carrier"), p.str("status")
			return s.Dispatch(ctx, f, pg)
		},
		func(x DispatchRow) []string {
			return []string{x.Date, x.DocNo, x.Status, sp(x.Carrier), sp(x.VehicleNo), sp(x.TrackingNo), i64(x.Packages), dp(x.Weight), tp(x.DispatchedAt),
				tp(x.DeliveredAt), sp(x.PODRef), sp(x.ReceivedBy)}
		})

	// ---------------- purchase ----------------
	register(listReport{ID: "purchase.po_status", Title: "Purchase order status", Permission: PermPurchase,
		Header: []string{"Date", "PO", "Vendor", "Status", "Expected", "Total", "Received value", "Billed value", "Received %", "Billed %"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[POStatusRow], error) {
			var f POStatusFilter
			var err error
			if f.Range, err = p.rangeOf(); err != nil {
				return Page[POStatusRow]{}, err
			}
			if f.VendorID, err = p.uuid("vendor_id"); err != nil {
				return Page[POStatusRow]{}, err
			}
			f.Status = p.str("status")
			return s.POStatus(ctx, f, pg)
		},
		func(x POStatusRow) []string {
			return []string{x.Date, x.DocNo, x.VendorName, x.Status, sp(x.ExpectedDate), ds(x.Total), ds(x.ReceivedValue), ds(x.BilledValue),
				dp(x.ReceivedPct), dp(x.BilledPct)}
		})

	register(listReport{ID: "purchase.pending_grn", Title: "Ordered, not received", Permission: PermPurchase,
		Header: []string{"Date", "PO", "Vendor", "Line", "Item code", "Item", "Unit", "Ordered", "Received", "Pending", "Pending value", "Expected", "Days late"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[PendingGRNRow], error) {
			var f PendingGRNFilter
			var err error
			if f.AsOf, err = p.date("as_of"); err != nil {
				return Page[PendingGRNRow]{}, err
			}
			if err = p.uuids([]string{"vendor_id", "item_id"}, &f.VendorID, &f.ItemID); err != nil {
				return Page[PendingGRNRow]{}, err
			}
			return s.PendingGRN(ctx, f, pg)
		},
		func(x PendingGRNRow) []string {
			return []string{x.Date, x.DocNo, x.VendorName, ii(x.LineNo), x.ItemCode, x.ItemName, x.Uom, ds(x.Ordered), ds(x.Received), ds(x.Pending),
				ds(x.PendingValue), sp(x.ExpectedDate), ip(x.DaysLate)}
		})

	register(listReport{ID: "purchase.register", Title: "Purchase register", Permission: PermPurchase,
		Header: []string{"Date", "Bill", "Kind", "Status", "Vendor", "Vendor ref", "Subtotal", "Tax", "Freight", "Total", "Paid", "Due", "Due date"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[RegisterRow], error) {
			var f RegisterFilter
			var err error
			if f.Range, err = p.rangeOf(); err != nil {
				return Page[RegisterRow]{}, err
			}
			if f.VendorID, err = p.uuid("vendor_id"); err != nil {
				return Page[RegisterRow]{}, err
			}
			f.Kind, f.Status = p.str("kind"), p.str("status")
			return s.Register(ctx, f, pg)
		},
		func(x RegisterRow) []string {
			return []string{x.Date, x.DocNo, x.Kind, x.Status, x.VendorName, sp(x.VendorRef), ds(x.Subtotal), ds(x.Tax), ds(x.Freight), ds(x.Total),
				ds(x.Paid), ds(x.Due), x.DueDate}
		})

	register(listReport{ID: "purchase.price_variance", Title: "Purchase price variance", Permission: PermPurchase,
		Header: []string{"Date", "Bill", "Line", "Vendor", "Item code", "Item", "Unit", "Qty", "Price", "Previous price", "Previous date", "Previous vendor",
			"Change %", "Standard cost", "Vs standard %", "Variance"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[PriceVarianceRow], error) {
			var f PriceVarianceFilter
			var err error
			if f.Range, err = p.rangeOf(); err != nil {
				return Page[PriceVarianceRow]{}, err
			}
			if err = p.uuids([]string{"item_id", "vendor_id"}, &f.ItemID, &f.VendorID); err != nil {
				return Page[PriceVarianceRow]{}, err
			}
			f.ChangedOnly = p.boolean("changed_only")
			return s.PriceVariance(ctx, f, pg)
		},
		func(x PriceVarianceRow) []string {
			return []string{x.Date, x.DocNo, ii(x.LineNo), x.VendorName, x.ItemCode, x.ItemName, x.Uom, ds(x.Qty), ds(x.Price), dp(x.PrevPrice),
				sp(x.PrevDate), sp(x.PrevVendor), dp(x.ChangePct), dp(x.Standard), dp(x.VsStdPct), dp(x.Variance)}
		})

	register(listReport{ID: "purchase.vendor_performance", Title: "Vendor performance", Permission: PermPurchase,
		Header: []string{"Vendor", "Orders", "Receipts", "Lines received", "On-time lines", "On-time %", "Received qty", "Rejected qty", "Rejected %",
			"Billed value", "At order price", "Price variance %"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[VendorPerformanceRow], error) {
			var f VendorPerformanceFilter
			var err error
			if f.Range, err = p.rangeOf(); err != nil {
				return Page[VendorPerformanceRow]{}, err
			}
			if f.VendorID, err = p.uuid("vendor_id"); err != nil {
				return Page[VendorPerformanceRow]{}, err
			}
			return s.VendorPerformance(ctx, f, pg)
		},
		func(x VendorPerformanceRow) []string {
			return []string{x.VendorName, i64(x.Orders), i64(x.Receipts), i64(x.LinesReceived), i64(x.OnTimeLines), dp(x.OnTimePct), ds(x.ReceivedQty),
				ds(x.RejectedQty), dp(x.RejectedPct), ds(x.BilledValue), ds(x.OrderPriceValue), dp(x.PriceVariancePct)}
		})

	register(listReport{ID: "purchase.returns", Title: "Purchase returns", Permission: PermPurchase,
		Header: []string{"Date", "Return", "Status", "Vendor", "Bill / GRN", "Line", "Item code", "Item", "Lot", "Qty", "Unit", "Unit price", "Amount", "Reason"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[PurchaseReturnRow], error) {
			var f PurchaseReturnFilter
			var err error
			if f.Range, err = p.rangeOf(); err != nil {
				return Page[PurchaseReturnRow]{}, err
			}
			if err = p.uuids([]string{"vendor_id", "item_id"}, &f.VendorID, &f.ItemID); err != nil {
				return Page[PurchaseReturnRow]{}, err
			}
			f.Status = p.str("status")
			return s.PurchaseReturns(ctx, f, pg)
		},
		func(x PurchaseReturnRow) []string {
			return []string{x.Date, x.DocNo, x.Status, x.VendorName, sp(x.SourceNo), ii(x.LineNo), x.ItemCode, x.ItemName, sp(x.LotNo), ds(x.Qty), x.Uom,
				ds(x.UnitPrice), ds(x.Amount), sp(x.Reason)}
		})

	register(listReport{ID: "purchase.pending_bills", Title: "Received, not billed (GRNI)", Permission: PermPurchase,
		Header: []string{"Date", "GRN", "PO", "Vendor", "Line", "Item code", "Item", "Unit", "Received", "Billed", "Returned", "Pending", "Received value",
			"Cleared value", "Pending value"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[PendingBillRow], error) {
			var f PendingBillsFilter
			var err error
			if f.VendorID, err = p.uuid("vendor_id"); err != nil {
				return Page[PendingBillRow]{}, err
			}
			return s.PendingBills(ctx, f, pg)
		},
		func(x PendingBillRow) []string {
			return []string{x.Date, x.DocNo, sp(x.OrderNo), x.VendorName, ii(x.LineNo), x.ItemCode, x.ItemName, x.Uom, ds(x.Received), ds(x.Billed),
				ds(x.Returned), ds(x.Pending), ds(x.ReceivedValue), ds(x.ClearedValue), ds(x.PendingValue)}
		})

	// ---------------- POS ----------------
	pos := func(id, title string, header []string) listReport {
		return listReport{ID: id, Title: title, Permission: PermPOS, Header: header}
	}
	register(pos("pos.daily_summary", "POS daily summary",
		[]string{"Date", "Register", "Register name", "Receipts", "Gross", "Discounts", "Tax", "Sales", "Returns", "Net", "Voids", "Void total"}),
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[POSDailyRow], error) {
			f, err := posFilterFrom(p)
			if err != nil {
				return Page[POSDailyRow]{}, err
			}
			return s.POSDailySummary(ctx, f, pg)
		},
		func(x POSDailyRow) []string {
			return []string{x.Date, x.TerminalCode, x.TerminalName, i64(x.Receipts), ds(x.Gross), ds(x.Discounts), ds(x.Tax), ds(x.Sales), ds(x.Returns),
				ds(x.Net), i64(x.Voids), ds(x.VoidTotal)}
		})

	register(pos("pos.shift_variance", "Shift cash variance",
		[]string{"Register", "Shift", "Business date", "Opened by", "Closed by", "Opened at", "Closed at", "Opening float", "Expected cash", "Counted cash",
			"Variance", "Approved by"}),
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[ShiftVarianceRow], error) {
			f, err := posFilterFrom(p)
			if err != nil {
				return Page[ShiftVarianceRow]{}, err
			}
			return s.ShiftVariance(ctx, f, pg)
		},
		func(x ShiftVarianceRow) []string {
			return []string{x.TerminalCode, ii(x.ShiftNo), x.BusinessDate, sp(x.OpenedBy), sp(x.ClosedBy), ts(x.OpenedAt), ts(x.ClosedAt),
				ds(x.OpeningFloat), dp(x.Expected), dp(x.Counted), dp(x.Variance), sp(x.ApprovedBy)}
		})

	register(pos("pos.payment_methods", "POS payment methods", []string{"Method", "Receipts", "Payments", "Amount", "Share %"}),
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[PaymentMethodRow], error) {
			f, err := posFilterFrom(p)
			if err != nil {
				return Page[PaymentMethodRow]{}, err
			}
			return s.POSPaymentMethods(ctx, f, pg)
		},
		func(x PaymentMethodRow) []string {
			return []string{x.Method, i64(x.Receipts), i64(x.Payments), ds(x.Amount), dp(x.SharePct)}
		})

	register(pos("pos.cashier_performance", "Cashier performance",
		[]string{"Cashier", "Receipts", "Items", "Revenue", "Avg basket", "Discounts", "Voids", "Void total"}),
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[CashierRow], error) {
			f, err := posFilterFrom(p)
			if err != nil {
				return Page[CashierRow]{}, err
			}
			return s.CashierPerformance(ctx, f, pg)
		},
		func(x CashierRow) []string {
			return []string{x.Name, i64(x.Receipts), ds(x.Items), ds(x.Revenue), dp(x.AvgBasket), ds(x.Discounts), i64(x.Voids), ds(x.VoidTotal)}
		})

	register(pos("pos.void_discount_audit", "Voids, discounts and overrides",
		[]string{"Time", "Action", "Receipt", "Line", "Amount", "By", "Approved by", "Reason"}),
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[VoidAuditRow], error) {
			f, err := posFilterFrom(p)
			if err != nil {
				return Page[VoidAuditRow]{}, err
			}
			return s.VoidDiscountAudit(ctx, f, p.str("action"), pg)
		},
		func(x VoidAuditRow) []string {
			return []string{ts(x.At), x.Action, x.Receipt, ip(x.LineNo), dp(x.Amount), sp(x.By), sp(x.ApprovedBy), sp(x.Reason)}
		})

	register(pos("pos.hourly_heatmap", "POS sales by weekday and hour", []string{"Weekday", "Hour", "Receipts", "Revenue"}),
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[POSHeatRow], error) {
			f, err := posFilterFrom(p)
			if err != nil {
				return Page[POSHeatRow]{}, err
			}
			return s.POSHourlyHeatmap(ctx, f, pg)
		},
		func(x POSHeatRow) []string {
			return []string{ii(x.Weekday), ii(x.Hour), i64(x.Receipts), ds(x.Revenue)}
		})

	// ---------------- audit ----------------
	register(listReport{ID: "audit.user_activity", Title: "User activity", Permission: PermAudit,
		Header: []string{"Time", "User", "Impersonated by", "Action", "Entity", "Entity id", "Document", "IP", "Device", "Request"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[ActivityRow], error) {
			f, err := auditFilterFrom(p)
			if err != nil {
				return Page[ActivityRow]{}, err
			}
			return s.UserActivity(ctx, f, pg)
		},
		func(x ActivityRow) []string {
			return []string{ts(x.At), sp(x.User), sp(x.Impersonator), x.Action, x.Entity, up(x.EntityID), sp(x.Document), sp(x.IP), sp(x.Device), sp(x.RequestID)}
		})

	register(listReport{ID: "audit.document_history", Title: "Document history", Permission: PermAudit,
		Header: []string{"Time", "User", "Action", "Field", "Before", "After"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[HistoryRow], error) {
			id, err := p.uuid("entity_id")
			if err != nil {
				return Page[HistoryRow]{}, err
			}
			return s.DocumentHistory(ctx, uuid.Nil, p.str("entity"), id, pg)
		},
		func(x HistoryRow) []string {
			return []string{ts(x.At), sp(x.User), x.Action, x.Field, string(x.Before), string(x.After)}
		})

	register(listReport{ID: "audit.login_history", Title: "Login history", Permission: PermAudit,
		Header: []string{"Time", "User", "Email", "IP", "User agent", "Result", "Reason"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[LoginRow], error) {
			f, err := auditFilterFrom(p)
			if err != nil {
				return Page[LoginRow]{}, err
			}
			ok, err := p.optBool("success")
			if err != nil {
				return Page[LoginRow]{}, err
			}
			return s.LoginHistory(ctx, f, ok, pg)
		},
		func(x LoginRow) []string {
			return []string{ts(x.At), sp(x.User), sp(x.Email), sp(x.IP), sp(x.UserAgent), x.Result, sp(x.Reason)}
		})

	register(listReport{ID: "audit.deleted_voided", Title: "Deleted and voided documents", Permission: PermAudit,
		Header: []string{"Time", "Action", "Document type", "Document", "Amount", "User", "Reason"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[DeletedRow], error) {
			f, err := auditFilterFrom(p)
			if err != nil {
				return Page[DeletedRow]{}, err
			}
			return s.DeletedVoided(ctx, f, pg)
		},
		func(x DeletedRow) []string {
			return []string{ts(x.At), x.Action, x.Entity, sp(x.Document), dp(x.Amount), sp(x.User), sp(x.Reason)}
		})
}
