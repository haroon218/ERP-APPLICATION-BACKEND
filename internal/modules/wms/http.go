package wms

import (
	"context"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

// Permissions checked by the HTTP layer (names from the permission catalog of the core module).
const (
	PermTaskRead        = "wms.task.view"
	PermTaskExecute     = "wms.task.execute"
	PermTaskAssign      = "wms.task.assign"
	PermTaskCreate      = "wms.task.create"
	PermTaskCancel      = "wms.task.cancel"
	PermBinView         = "wms.bin.view"
	PermBinCreate       = "wms.bin.create"
	PermBinEdit         = "wms.bin.edit"
	PermBinDelete       = "wms.bin.delete"
	PermPutawayRule     = "wms.putaway_rule.create"
	PermPutawayEdit     = "wms.putaway_rule.edit"
	PermPutawayDelete   = "wms.putaway_rule.delete"
	PermASNCreate       = "wms.asn.create"
	PermASNView         = "wms.asn.view"
	PermASNReceive      = "wms.asn.post"
	PermGateEntryView   = "wms.gate_entry.view"
	PermGateEntry       = "wms.gate_entry.create"
	PermGateEntryEdit   = "wms.gate_entry.edit"
	PermQCDecide        = "wms.qc.decide"
	PermGRNQCDecide     = "purchase.grn.approve"
	PermWaveCreate      = "wms.wave.create"
	PermWaveView        = "wms.wave.view"
	PermWaveRelease     = "wms.wave.post"
	PermPackageCreate   = "wms.package.create"
	PermPackageView     = "wms.package.view"
	PermShipmentCreate  = "wms.shipment.create"
	PermShipmentView    = "wms.shipment.view"
	PermShipmentEdit    = "wms.shipment.edit"
	PermCountCreate     = "wms.count.create"
	PermCountView       = "wms.count.view"
	PermCountEdit       = "wms.count.edit"
	PermCountPost       = "wms.count.approve_variance"
	PermCountCancel     = "wms.count.cancel"
	PermCountFreeze     = "wms.count.freeze"
	PermTransferCreate  = "inventory.transfer.create"
	PermTransferShip    = "inventory.transfer.post"
	PermTransferReceive = "inventory.transfer.receive"
	PermTransferView    = "inventory.transfer.view"
	PermKitComplete     = "mfg.assembly.create"
	PermDashboard       = "reports.wms.view"
)

// Mount registers the warehouse routes under /wms and the warehouse event consumers on the API's
// bus (the API runs an outbox dispatcher too). It satisfies httpx.Module.
func Mount(r chi.Router, d httpx.Deps) {
	s := &Service{Pool: d.Pool, Deliverer: SalesDeliverer}
	if d.Bus != nil {
		s.Subscribe(d.Bus)
	}
	r.Mount("/wms", s.Routes())
}

// Routes returns the warehouse API. Handlers decode, check the permission, call one use case and
// encode. The company and the user come from the request identity (X-Company-Id); a warehouse,
// task or document of another company of the tenant is reported as not found. Dates are RFC 3339
// and default to today.
func (s *Service) Routes() chi.Router {
	r := chi.NewRouter()
	r.Use(auth.RequireCompany)

	// Lists (keyset pages, newest first: ?limit=&cursor=).
	r.With(auth.Require(PermASNView)).Get("/asns", get(func(r *http.Request) (any, error) {
		return listPage(r, s.ListASNs)
	}))
	r.With(auth.Require(PermTaskRead)).Get("/tasks", get(func(r *http.Request) (any, error) {
		return listPage(r, s.ListTasks)
	}))
	r.With(auth.Require(PermShipmentView)).Get("/shipments", get(func(r *http.Request) (any, error) {
		return listPage(r, s.ListShipments)
	}))
	r.With(auth.Require(PermCountView)).Get("/counts", get(func(r *http.Request) (any, error) {
		return listPage(r, s.ListCounts)
	}))
	r.With(auth.Require(PermTransferView)).Get("/transfers", get(func(r *http.Request) (any, error) {
		return listPage(r, s.ListTransfers)
	}))
	// The gate register: ?status=in is the vehicles inside now, out the ones that left.
	r.With(auth.Require(PermGateEntryView)).Get("/gate-entries", get(func(r *http.Request) (any, error) {
		return listPage(r, s.ListGateEntries)
	}))
	r.With(auth.Require(PermCountView)).Get("/counts/{id}", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.GetCount(r.Context(), companyOf(r), id)
	}))
	r.With(auth.Require(PermTransferView)).Get("/transfers/{id}", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.GetTransfer(r.Context(), companyOf(r), id)
	}))

	// Handheld (scanner) API.
	r.With(auth.Require(PermTaskRead)).Get("/tasks/mine", get(func(r *http.Request) (any, error) {
		wh, err := s.warehouseParam(r)
		if err != nil {
			return nil, err
		}
		tasks, err := s.MyTasks(r.Context(), wh)
		return list(tasks), err
	}))
	r.With(auth.Require(PermTaskExecute)).Post("/tasks/{id}/start", func(w http.ResponseWriter, r *http.Request) {
		taskID, err := s.ownTask(r)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		t, err := s.StartTask(r.Context(), taskID)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		httpx.JSON(w, http.StatusOK, t)
	})
	r.With(auth.Require(PermTaskExecute)).Post("/tasks/{id}/confirm", post(http.StatusOK, func(r *http.Request, body confirmBody) (any, error) {
		taskID, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		var out Task
		err = s.tx(r.Context(), func(ctx context.Context, tx pgx.Tx) error {
			t, err := GetTask(ctx, tx, taskID)
			if err != nil {
				return err
			}
			if t.CompanyID != companyOf(r) {
				return apperr.NotFound("task")
			}
			in := ConfirmInput{TaskID: taskID, Qty: body.Qty, Qty2: body.Qty2, BinID: body.BinID, ItemID: body.ItemID, Short: body.Short}
			if body.BinCode != "" {
				b, err := BinByCode(ctx, tx, t.WarehouseID, body.BinCode)
				if err != nil {
					return err
				}
				in.BinID = b.ID
			}
			if body.Barcode != "" {
				if in.ItemID, err = ItemByBarcode(ctx, tx, t.CompanyID, body.Barcode); err != nil {
					return err
				}
			}
			out, err = ConfirmTaskTx(ctx, tx, in)
			return err
		})
		return out, err
	}))
	r.With(auth.Require(PermTaskAssign)).Post("/tasks/{id}/assign", post(http.StatusNoContent, func(r *http.Request, body struct {
		UserID uuid.UUID `json:"user_id"`
	}) (any, error) {
		taskID, err := s.ownTask(r)
		if err != nil {
			return nil, err
		}
		return nil, s.AssignTask(r.Context(), taskID, body.UserID)
	}))
	r.With(auth.Require(PermTaskCancel)).Post("/tasks/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		taskID, err := s.ownTask(r)
		if err == nil {
			err = s.CancelTask(r.Context(), taskID)
		}
		noContent(w, r, err)
	})
	// Pull the next task: the caller's own open task, else the most urgent unassigned one is
	// claimed for them. 204 when there is no work.
	r.With(auth.Require(PermTaskExecute)).Post("/tasks/next", func(w http.ResponseWriter, r *http.Request) {
		var in PullInput
		if err := httpx.Decode(w, r, &in); err != nil {
			httpx.Error(w, r, err)
			return
		}
		if err := s.ownWarehouse(r.Context(), companyOf(r), in.WarehouseID); err != nil {
			httpx.Error(w, r, err)
			return
		}
		t, found, err := s.PullNextTask(r.Context(), in.WarehouseID, in.TaskTypes)
		if err != nil || !found {
			noContent(w, r, err)
			return
		}
		httpx.JSON(w, http.StatusOK, t)
	})
	r.With(auth.Require(PermTaskRead)).Get("/scan/bin", get(func(r *http.Request) (any, error) {
		wh, err := s.warehouseParam(r)
		if err != nil {
			return nil, err
		}
		out, err := s.ScanBin(r.Context(), wh, r.URL.Query().Get("code"))
		if out.Contents == nil {
			out.Contents = []BinQty{}
		}
		return out, err
	}))
	r.With(auth.Require(PermTaskRead)).Get("/scan/item", get(func(r *http.Request) (any, error) {
		wh, err := s.warehouseParam(r)
		if err != nil {
			return nil, err
		}
		out, err := s.ScanItem(r.Context(), companyOf(r), wh, r.URL.Query().Get("barcode"))
		if out.Locations == nil {
			out.Locations = []BinQty{}
		}
		return out, err
	}))

	// Locations.
	r.With(auth.Require(PermBinView)).Get("/bins", get(func(r *http.Request) (any, error) {
		wh, err := s.warehouseParam(r)
		if err != nil {
			return nil, err
		}
		bins, err := s.ListBins(r.Context(), wh)
		return list(bins), err
	}))
	r.With(auth.Require(PermBinCreate)).Post("/bins", post(http.StatusCreated, func(r *http.Request, in BinInput) (any, error) {
		in.CompanyID = companyOf(r)
		return s.CreateBin(r.Context(), in)
	}))
	r.With(auth.Require(PermBinEdit)).Put("/bins/{id}", post(http.StatusOK, func(r *http.Request, in BinInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.CompanyID = companyOf(r)
		return s.UpdateBin(r.Context(), id, in)
	}))
	r.With(auth.Require(PermBinDelete)).Delete("/bins/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := httpx.PathUUID(r, "id")
		if err == nil {
			err = s.DeleteBin(r.Context(), companyOf(r), id)
		}
		noContent(w, r, err)
	})
	// Turn WMS on for a warehouse: creates the missing system bins RECV, QC, STAGE and DMG.
	r.With(auth.Require(PermBinCreate)).Post("/warehouses/{id}/setup", func(w http.ResponseWriter, r *http.Request) {
		wh, err := httpx.PathUUID(r, "id")
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		bins, err := s.SetupWarehouse(r.Context(), companyOf(r), wh)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		httpx.JSON(w, http.StatusOK, list(bins))
	})
	r.With(auth.Require(PermCountFreeze)).Post("/bins/freeze", post(http.StatusNoContent, func(r *http.Request, in struct {
		WarehouseID uuid.UUID   `json:"warehouse_id"`
		BinIDs      []uuid.UUID `json:"bin_ids"`
		Frozen      bool        `json:"frozen"`
	}) (any, error) {
		if err := s.ownWarehouse(r.Context(), companyOf(r), in.WarehouseID); err != nil {
			return nil, err
		}
		return nil, s.SetFrozen(r.Context(), in.WarehouseID, in.BinIDs, in.Frozen)
	}))
	r.With(auth.Require(PermBinView)).Get("/putaway-rules", get(func(r *http.Request) (any, error) {
		wh, err := s.warehouseParam(r)
		if err != nil {
			return nil, err
		}
		rules, err := s.ListPutawayRules(r.Context(), wh)
		return list(rules), err
	}))
	r.With(auth.Require(PermPutawayRule)).Post("/putaway-rules", post(http.StatusCreated, func(r *http.Request, in PutawayRuleInput) (any, error) {
		in.CompanyID = companyOf(r)
		if err := s.ownWarehouse(r.Context(), in.CompanyID, in.WarehouseID); err != nil {
			return nil, err
		}
		id, err := s.AddPutawayRule(r.Context(), in)
		return map[string]any{"id": id}, err
	}))
	r.With(auth.Require(PermPutawayEdit)).Put("/putaway-rules/{id}", post(http.StatusNoContent, func(r *http.Request, in PutawayRuleInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.CompanyID = companyOf(r)
		return nil, s.UpdatePutawayRule(r.Context(), id, in)
	}))
	r.With(auth.Require(PermPutawayDelete)).Delete("/putaway-rules/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := httpx.PathUUID(r, "id")
		if err == nil {
			err = s.DeletePutawayRule(r.Context(), companyOf(r), id)
		}
		noContent(w, r, err)
	})

	// Inbound.
	r.With(auth.Require(PermASNCreate)).Post("/asns", post(http.StatusCreated, func(r *http.Request, in ASNInput) (any, error) {
		in.CompanyID, in.Date = companyOf(r), dateOr(in.Date)
		if err := s.ownWarehouse(r.Context(), in.CompanyID, in.WarehouseID); err != nil {
			return nil, err
		}
		return s.CreateASN(r.Context(), in)
	}))
	r.With(auth.Require(PermASNView)).Get("/asns/{id}/receiving-list", get(func(r *http.Request) (any, error) {
		asnID, err := s.ownDoc(r, "wms.asns", "ASN")
		if err != nil {
			return nil, err
		}
		lines, err := s.ReceivingList(r.Context(), asnID)
		return list(lines), err
	}))
	r.With(auth.Require(PermASNReceive)).Post("/asns/{id}/receipts", post(http.StatusOK, func(r *http.Request, in ReceiptInput) (any, error) {
		asnID, err := s.ownDoc(r, "wms.asns", "ASN")
		if err != nil {
			return nil, err
		}
		in.ASNID = asnID
		status, err := s.RecordReceipt(r.Context(), in)
		return map[string]any{"status": status}, err
	}))
	r.With(auth.Require(PermGateEntry)).Post("/gate-entries", post(http.StatusCreated, func(r *http.Request, in GateInput) (any, error) {
		in.CompanyID = companyOf(r)
		if err := s.ownWarehouse(r.Context(), in.CompanyID, in.WarehouseID); err != nil {
			return nil, err
		}
		return s.GateIn(r.Context(), in)
	}))
	r.With(auth.Require(PermGateEntryEdit)).Post("/gate-entries/{id}/out", func(w http.ResponseWriter, r *http.Request) {
		id, err := s.ownDoc(r, "wms.gate_entries", "gate entry")
		if err == nil {
			err = s.GateOut(r.Context(), id)
		}
		noContent(w, r, err)
	})
	r.With(auth.Require(PermQCDecide)).Post("/qc-inspections", post(http.StatusCreated, func(r *http.Request, in QCInput) (any, error) {
		in.CompanyID, in.Date = companyOf(r), dateOr(in.Date)
		if err := s.ownWarehouse(r.Context(), in.CompanyID, in.WarehouseID); err != nil {
			return nil, err
		}
		// Lines of a vendor receipt are decided by the purchase module (ADR-0009): the caller also
		// needs the purchase QC permission, as on POST /purchase/grns/{id}/qc.
		for _, l := range in.Lines {
			if l.GRNLineID != uuid.Nil {
				if err := auth.Check(r.Context(), PermGRNQCDecide); err != nil {
					return nil, err
				}
				break
			}
		}
		return s.Inspect(r.Context(), in)
	}))
	r.With(auth.Require(PermTaskCreate)).Post("/putaway-tasks", post(http.StatusCreated, func(r *http.Request, in PutawayInput) (any, error) {
		in.CompanyID = companyOf(r)
		if err := s.ownWarehouse(r.Context(), in.CompanyID, in.WarehouseID); err != nil {
			return nil, err
		}
		tasks, err := s.CreatePutawayTasks(r.Context(), in)
		return list(tasks), err
	}))

	// Outbound.
	r.With(auth.Require(PermWaveCreate)).Post("/picks", post(http.StatusCreated, func(r *http.Request, in PickRequest) (any, error) {
		in.CompanyID = companyOf(r)
		if err := s.ownWarehouse(r.Context(), in.CompanyID, in.WarehouseID); err != nil {
			return nil, err
		}
		return s.CreatePicks(r.Context(), in)
	}))
	r.With(auth.Require(PermWaveView)).Get("/waves/{id}/pick-list", get(func(r *http.Request) (any, error) {
		waveID, err := s.ownDoc(r, "wms.waves", "wave")
		if err != nil {
			return nil, err
		}
		stops, err := s.PickList(r.Context(), waveID)
		return list(stops), err
	}))
	r.With(auth.Require(PermWaveRelease)).Post("/waves/{id}/release", func(w http.ResponseWriter, r *http.Request) {
		waveID, err := s.ownDoc(r, "wms.waves", "wave")
		if err == nil {
			err = s.ReleaseWave(r.Context(), waveID)
		}
		noContent(w, r, err)
	})
	r.With(auth.Require(PermTaskCreate)).Post("/cross-docks", post(http.StatusCreated, func(r *http.Request, in CrossDockInput) (any, error) {
		in.CompanyID = companyOf(r)
		if err := s.ownWarehouse(r.Context(), in.CompanyID, in.WarehouseID); err != nil {
			return nil, err
		}
		return s.CrossDock(r.Context(), in)
	}))
	r.With(auth.Require(PermPackageCreate)).Post("/packages", post(http.StatusCreated, func(r *http.Request, in PackInput) (any, error) {
		in.CompanyID = companyOf(r)
		if err := s.ownWarehouse(r.Context(), in.CompanyID, in.WarehouseID); err != nil {
			return nil, err
		}
		return s.Pack(r.Context(), in)
	}))
	r.With(auth.Require(PermPackageView)).Get("/packing-slips/{source_id}", get(func(r *http.Request) (any, error) {
		sourceID, err := httpx.PathUUID(r, "source_id")
		if err != nil {
			return nil, err
		}
		slip, err := s.GetPackingSlip(r.Context(), sourceID)
		if err == nil && slip.CartonCount == 0 {
			err = apperr.NotFound("packing slip")
		}
		return slip, err
	}))
	r.With(auth.Require(PermShipmentCreate)).Post("/shipments", post(http.StatusCreated, func(r *http.Request, in ShipInput) (any, error) {
		in.CompanyID, in.Date = companyOf(r), dateOr(in.Date)
		if err := s.ownWarehouse(r.Context(), in.CompanyID, in.WarehouseID); err != nil {
			return nil, err
		}
		return s.Ship(r.Context(), in)
	}))
	r.With(auth.Require(PermShipmentView)).Get("/shipments/{id}", get(func(r *http.Request) (any, error) {
		id, err := s.ownDoc(r, "wms.shipments", "shipment")
		if err != nil {
			return nil, err
		}
		return s.GetShipment(r.Context(), id)
	}))
	r.With(auth.Require(PermShipmentEdit)).Post("/shipments/{id}/delivered", post(http.StatusNoContent, func(r *http.Request, in PODInput) (any, error) {
		id, err := s.ownDoc(r, "wms.shipments", "shipment")
		if err != nil {
			return nil, err
		}
		in.ShipmentID = id
		return nil, s.ConfirmDelivery(r.Context(), in)
	}))

	// Kitting.
	r.With(auth.Require(PermTaskCreate)).Post("/kits", post(http.StatusCreated, func(r *http.Request, in KitInput) (any, error) {
		in.CompanyID = companyOf(r)
		if err := s.ownWarehouse(r.Context(), in.CompanyID, in.WarehouseID); err != nil {
			return nil, err
		}
		kit, plan, err := s.CreateKitPicks(r.Context(), in)
		return map[string]any{"kit": kit, "picks": plan}, err
	}))
	r.With(auth.Require(PermTaskRead)).Get("/kits/{id}", get(func(r *http.Request) (any, error) {
		id, err := s.ownDoc(r, "wms.kits", "kit")
		if err != nil {
			return nil, err
		}
		return s.GetKit(r.Context(), id)
	}))
	r.With(auth.Require(PermKitComplete)).Post("/kits/{id}/complete", post(http.StatusOK, func(r *http.Request, in struct {
		Date time.Time `json:"date"`
	}) (any, error) {
		id, err := s.ownDoc(r, "wms.kits", "kit")
		if err != nil {
			return nil, err
		}
		return s.CompleteKit(r.Context(), MfgKitter{}, id, dateOr(in.Date))
	}))

	// Replenishment.
	r.With(auth.Require(PermBinView)).Get("/replenishment-rules", get(func(r *http.Request) (any, error) {
		wh, err := s.warehouseParam(r)
		if err != nil {
			return nil, err
		}
		rules, err := s.ListReplenishmentRules(r.Context(), wh)
		return list(rules), err
	}))
	r.With(auth.Require(PermBinEdit)).Post("/replenishment-rules", post(http.StatusNoContent, func(r *http.Request, in ReplenishRuleInput) (any, error) {
		in.CompanyID = companyOf(r)
		if err := s.ownWarehouse(r.Context(), in.CompanyID, in.WarehouseID); err != nil {
			return nil, err
		}
		return nil, s.SetReplenishmentRule(r.Context(), in)
	}))
	r.With(auth.Require(PermBinEdit)).Put("/replenishment-rules/{id}", post(http.StatusNoContent, func(r *http.Request, in ReplenishRuleUpdate) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return nil, s.UpdateReplenishmentRule(r.Context(), companyOf(r), id, in)
	}))
	r.With(auth.Require(PermBinEdit)).Delete("/replenishment-rules/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := httpx.PathUUID(r, "id")
		if err == nil {
			err = s.DeleteReplenishmentRule(r.Context(), companyOf(r), id)
		}
		noContent(w, r, err)
	})
	r.With(auth.Require(PermTaskCreate)).Post("/replenishment/run", post(http.StatusOK, func(r *http.Request, in struct {
		WarehouseID uuid.UUID `json:"warehouse_id"`
	}) (any, error) {
		if err := s.ownWarehouse(r.Context(), companyOf(r), in.WarehouseID); err != nil {
			return nil, err
		}
		tasks, err := s.RunReplenishment(r.Context(), companyOf(r), in.WarehouseID)
		return list(tasks), err
	}))

	// Counting.
	r.With(auth.Require(PermCountCreate)).Post("/counts", post(http.StatusCreated, func(r *http.Request, in CountInput) (any, error) {
		in.CompanyID, in.Date = companyOf(r), dateOr(in.Date)
		if err := s.ownWarehouse(r.Context(), in.CompanyID, in.WarehouseID); err != nil {
			return nil, err
		}
		if in.Freeze {
			if err := auth.Check(r.Context(), PermCountFreeze); err != nil {
				return nil, err
			}
		}
		return s.CreateCount(r.Context(), in)
	}))
	r.With(auth.Require(PermCountView)).Get("/counts/due", get(func(r *http.Request) (any, error) {
		asOf := time.Now()
		if v := r.URL.Query().Get("as_of"); v != "" {
			t, err := time.Parse(time.DateOnly, v)
			if err != nil {
				return nil, apperr.Validation("invalid_query", "Query parameter \"as_of\" must be a date (YYYY-MM-DD).")
			}
			asOf = t
		}
		counts, err := s.DueCounts(r.Context(), companyOf(r), asOf)
		return list(counts), err
	}))
	r.With(auth.Require(PermCountEdit)).Post("/counts/{id}/start", func(w http.ResponseWriter, r *http.Request) {
		id, err := s.ownDoc(r, "wms.counts", "count")
		if err == nil {
			err = s.StartCount(r.Context(), id)
		}
		noContent(w, r, err)
	})
	r.With(auth.Require(PermCountView)).Get("/counts/{id}/sheet", get(func(r *http.Request) (any, error) {
		id, err := s.ownDoc(r, "wms.counts", "count")
		if err != nil {
			return nil, err
		}
		sheet, err := s.CountSheet(r.Context(), id)
		return list(sheet), err
	}))
	r.With(auth.Require(PermCountEdit)).Post("/counts/{id}/entries", post(http.StatusOK, func(r *http.Request, in CountEntry) (any, error) {
		id, err := s.ownDoc(r, "wms.counts", "count")
		if err != nil {
			return nil, err
		}
		in.CountID = id
		status, err := s.RecordCount(r.Context(), in)
		return map[string]any{"status": status}, err
	}))
	r.With(auth.Require(PermCountPost)).Post("/counts/{id}/post", post(http.StatusOK, func(r *http.Request, in struct {
		Date time.Time `json:"date"`
	}) (any, error) {
		id, err := s.ownDoc(r, "wms.counts", "count")
		if err != nil {
			return nil, err
		}
		return s.PostCount(r.Context(), id, dateOr(in.Date))
	}))
	r.With(auth.Require(PermCountCancel)).Post("/counts/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		id, err := s.ownDoc(r, "wms.counts", "count")
		if err == nil {
			err = s.CancelCount(r.Context(), id)
		}
		noContent(w, r, err)
	})

	// Warehouse-to-warehouse transfers.
	r.With(auth.Require(PermTransferCreate)).Post("/transfers", post(http.StatusCreated, func(r *http.Request, in TransferInput) (any, error) {
		in.CompanyID, in.Date = companyOf(r), dateOr(in.Date)
		return s.CreateTransfer(r.Context(), in)
	}))
	r.With(auth.Require(PermTransferShip)).Post("/transfers/{id}/ship", post(http.StatusNoContent, func(r *http.Request, in ShipTransferInput) (any, error) {
		id, err := s.ownDoc(r, "inventory.transfers", "transfer")
		if err != nil {
			return nil, err
		}
		in.TransferID, in.Date = id, dateOr(in.Date)
		return nil, s.ShipTransfer(r.Context(), in)
	}))
	r.With(auth.Require(PermTransferReceive)).Post("/transfers/{id}/receive", post(http.StatusOK, func(r *http.Request, in ReceiveTransferInput) (any, error) {
		id, err := s.ownDoc(r, "inventory.transfers", "transfer")
		if err != nil {
			return nil, err
		}
		in.TransferID, in.Date = id, dateOr(in.Date)
		status, err := s.ReceiveTransfer(r.Context(), in)
		return map[string]any{"status": status}, err
	}))

	// Supervisor.
	r.With(auth.Require(PermDashboard)).Get("/dashboard", get(func(r *http.Request) (any, error) {
		wh, err := s.warehouseParam(r)
		if err != nil {
			return nil, err
		}
		return s.GetDashboard(r.Context(), companyOf(r), wh)
	}))
	return r
}

// confirmBody is the JSON a handheld posts to confirm a task. The bin and the item may be given
// by id or as scanned text (bin label, item barcode).
type confirmBody struct {
	ConfirmInput
	BinCode string `json:"bin_code"`
	Barcode string `json:"barcode"`
}

func companyOf(r *http.Request) uuid.UUID {
	id, _ := tenancy.From(r.Context())
	return id.CompanyID
}

// dateOr returns t, or today (UTC) when t is zero.
func dateOr(t time.Time) time.Time {
	if t.IsZero() {
		n := time.Now().UTC()
		return time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, time.UTC)
	}
	return t
}

// listPage reads the list filter of a request (warehouse_id, status, type, assigned_to, limit,
// cursor), runs fn for the caller's company and returns an httpx.Page.
func listPage[T any](r *http.Request, fn func(context.Context, ListFilter) ([]T, uuid.UUID, error)) (any, error) {
	f := ListFilter{CompanyID: companyOf(r), Status: r.URL.Query().Get("status"), Type: r.URL.Query().Get("type")}
	var err error
	if f.WarehouseID, err = httpx.QueryUUID(r, "warehouse_id"); err != nil {
		return nil, err
	}
	if f.AssignedTo, err = httpx.QueryUUID(r, "assigned_to"); err != nil {
		return nil, err
	}
	if f.Limit, err = httpx.Limit(r, DefaultPageSize, MaxPageSize); err != nil {
		return nil, err
	}
	var cur struct {
		ID uuid.UUID `json:"id"`
	}
	if _, err := httpx.DecodeCursor(r, &cur); err != nil {
		return nil, err
	}
	f.After = cur.ID
	items, next, err := fn(r.Context(), f)
	if err != nil {
		return nil, err
	}
	page := httpx.Page[T]{Items: items}
	if next != uuid.Nil {
		page.NextCursor = httpx.EncodeCursor(map[string]any{"id": next})
	}
	return page, nil
}

// list turns a nil slice into an empty one so the response is {"data": []}.
func list[T any](items []T) map[string]any {
	if items == nil {
		items = []T{}
	}
	return map[string]any{"data": items}
}

// post builds a handler that decodes a JSON body into T, runs fn and writes the result (no body
// for 204).
func post[T any](status int, fn func(r *http.Request, in T) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in T
		if err := httpx.Decode(w, r, &in); err != nil {
			httpx.Error(w, r, err)
			return
		}
		out, err := fn(r, in)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		if status == http.StatusNoContent {
			w.WriteHeader(status)
			return
		}
		httpx.JSON(w, status, out)
	}
}

// get builds a handler without a body.
func get(fn func(r *http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		out, err := fn(r)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		httpx.JSON(w, http.StatusOK, out)
	}
}

func noContent(w http.ResponseWriter, r *http.Request, err error) {
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ownWarehouse fails with 404 unless the warehouse belongs to the company.
func (s *Service) ownWarehouse(ctx context.Context, companyID, warehouseID uuid.UUID) error {
	if warehouseID == uuid.Nil {
		return apperr.Validation("warehouse_required", "warehouse_id is required.")
	}
	return s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM core.warehouses WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL)`,
			warehouseID, companyID).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return apperr.NotFound("warehouse")
		}
		return nil
	})
}

// warehouseParam reads the required warehouse_id query parameter and checks the company owns it.
func (s *Service) warehouseParam(r *http.Request) (uuid.UUID, error) {
	wh, err := httpx.QueryUUID(r, "warehouse_id")
	if err != nil {
		return uuid.Nil, err
	}
	if wh == uuid.Nil {
		return uuid.Nil, apperr.Validation("warehouse_required", "Query parameter \"warehouse_id\" is required.")
	}
	return wh, s.ownWarehouse(r.Context(), companyOf(r), wh)
}

// ownDoc reads the {id} path parameter and checks that the document (a table with company_id)
// belongs to the caller's company. table is a constant chosen by the route, never user input.
func (s *Service) ownDoc(r *http.Request, table, what string) (uuid.UUID, error) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		return uuid.Nil, err
	}
	err = s.tx(r.Context(), func(ctx context.Context, tx pgx.Tx) error {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+table+` WHERE id = $1 AND company_id = $2)`, id, companyOf(r)).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return apperr.NotFound(what)
		}
		return nil
	})
	return id, err
}

// ownTask reads the {id} path parameter of a task of the caller's company.
func (s *Service) ownTask(r *http.Request) (uuid.UUID, error) {
	return s.ownDoc(r, "wms.tasks", "task")
}
