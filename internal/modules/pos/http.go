package pos

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Mount registers the POS routes under /pos. It satisfies httpx.Module.
func Mount(r chi.Router, d httpx.Deps) {
	r.Mount("/pos", New(d.Pool).Routes())
}

// Routes returns the POS router. The company is the caller's (X-Company-Id).
func (s *Service) Routes() chi.Router {
	r := chi.NewRouter()
	r.Use(auth.RequireCompany)
	anyPOS := auth.RequireAny(PermSaleCreate, PermShiftOpen, PermShiftClose, PermShiftView, PermRegisterManage)

	// Terminals.
	r.With(auth.Require(PermRegisterManage)).Post("/terminals", post(http.StatusCreated, func(r *http.Request, in TerminalInput) (any, error) {
		return s.CreateTerminal(r.Context(), in)
	}))
	r.With(anyPOS).Get("/terminals", get(func(r *http.Request) (any, error) {
		items, err := s.ListTerminals(r.Context())
		return httpx.Page[Terminal]{Items: items}, err
	}))
	r.With(anyPOS).Get("/terminals/{id}", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.GetTerminal(r.Context(), id)
	}))
	r.With(auth.Require(PermRegisterManage)).Put("/terminals/{id}", post(http.StatusOK, func(r *http.Request, in TerminalInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.UpdateTerminal(r.Context(), id, in)
	}))

	// Item lookup for the register.
	r.With(auth.Require(PermSaleCreate)).Get("/lookup", get(func(r *http.Request) (any, error) {
		terminalID, err := httpx.QueryUUID(r, "terminal_id")
		if err != nil {
			return nil, err
		}
		if terminalID == uuid.Nil {
			return nil, apperr.Validation("invalid_query", "terminal_id is required")
		}
		out, err := s.Lookup(r.Context(), terminalID, r.URL.Query().Get("code"))
		if err == nil && !canSeeCost(r.Context()) {
			out.MinPrice = dec.Zero
		}
		return out, err
	}))

	// Offline register: bootstrap and catalog delta feed (docs/10 §8.1, §13).
	anySync := auth.RequireAny(PermCatalogSync, PermSaleCreate, PermRegisterManage)
	r.With(anySync).Get("/registers/{id}/bootstrap", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		limit, err := httpx.Limit(r, 500, 2000)
		if err != nil {
			return nil, err
		}
		out, err := s.RegisterBootstrap(r.Context(), id, limit)
		if err == nil && !canSeeCost(r.Context()) {
			hideMinPrice(out.Catalog.Items)
		}
		return out, err
	}))
	r.With(anySync).Get("/catalog", get(func(r *http.Request) (any, error) {
		terminalID, err := httpx.QueryUUID(r, "terminal_id")
		if err != nil {
			return nil, err
		}
		if terminalID == uuid.Nil {
			return nil, apperr.Validation("invalid_query", "terminal_id is required")
		}
		limit, err := httpx.Limit(r, 500, 2000)
		if err != nil {
			return nil, err
		}
		var cur CatalogCursor
		if _, err := httpx.DecodeCursor(r, &cur); err != nil {
			return nil, err
		}
		out, err := s.Catalog(r.Context(), terminalID, cur, limit)
		if err == nil && !canSeeCost(r.Context()) {
			hideMinPrice(out.Items)
		}
		return out, err
	}))
	r.With(anySync).Get("/customers", get(func(r *http.Request) (any, error) {
		limit, err := httpx.Limit(r, 500, 2000)
		if err != nil {
			return nil, err
		}
		var cur CustomerCursor
		if _, err := httpx.DecodeCursor(r, &cur); err != nil {
			return nil, err
		}
		return s.Customers(r.Context(), cur, limit)
	}))

	// Shifts.
	r.With(auth.Require(PermShiftOpen)).Post("/shifts", post(http.StatusCreated, func(r *http.Request, in OpenShiftInput) (any, error) {
		return s.OpenShift(r.Context(), in)
	}))
	r.With(anyPOS).Get("/shifts/{id}", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.GetShift(r.Context(), id)
	}))
	r.With(auth.RequireAny(PermShiftView, PermShiftClose)).Get("/shifts/{id}/x-report", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.XReport(r.Context(), id)
	}))
	r.With(auth.RequireAny(PermShiftView, PermShiftClose)).Get("/shifts/{id}/z-report", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.ZReport(r.Context(), id)
	}))
	r.With(auth.Require(PermShiftClose)).Post("/shifts/{id}/close", post(http.StatusOK, func(r *http.Request, in CloseShiftInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.ShiftID = id
		return s.CloseShift(r.Context(), in)
	}))
	r.With(auth.Require(PermCashMove)).Post("/shifts/{id}/cash-movements", post(http.StatusCreated, func(r *http.Request, in CashMovementInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.ShiftID = id
		return s.MoveCash(r.Context(), in)
	}))

	// No-sale drawer opening; a cashier without pos.drawer.open sends a supervisor's override token.
	r.With(auth.RequireAny(PermDrawerOpen, PermSaleCreate)).Post("/shifts/{id}/drawer-open", post(http.StatusCreated, func(r *http.Request, in DrawerOpenInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.ShiftID = id
		return s.OpenDrawer(r.Context(), in)
	}))

	// Selling, voids, returns.
	r.With(auth.Require(PermSaleCreate)).Post("/sales", post(http.StatusCreated, func(r *http.Request, in SaleInput) (any, error) {
		out, err := s.Sell(r.Context(), in)
		return hideCost(r.Context(), out), err
	}))
	// A cashier without pos.sale.void voids with a supervisor's override token.
	r.With(auth.RequireAny(PermSaleVoid, PermSaleCreate)).Post("/receipts/{id}/void", post(http.StatusOK, func(r *http.Request, in VoidInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.InvoiceID = id
		if err := s.Void(r.Context(), in); err != nil {
			return nil, err
		}
		return map[string]any{"invoice_id": id, "status": "cancelled"}, nil
	}))
	// A cashier without pos.return.create returns with a supervisor's override token.
	r.With(auth.RequireAny(PermReturnCreate, PermSaleCreate, PermReturnNoReceipt)).Post("/returns", post(http.StatusCreated, func(r *http.Request, in ReturnInput) (any, error) {
		out, err := s.Return(r.Context(), in)
		if !canSeeCost(r.Context()) {
			out.CostTotal = dec.Zero
		}
		return out, err
	}))
	// Exchange: a return and a new sale in one cart (ADR-0020).
	r.With(auth.Require(PermSaleCreate)).Post("/exchanges", post(http.StatusCreated, func(r *http.Request, in ExchangeInput) (any, error) {
		out, err := s.Exchange(r.Context(), in)
		if !canSeeCost(r.Context()) {
			out.Return.CostTotal = dec.Zero
			if out.Sale != nil {
				sale := hideCost(r.Context(), *out.Sale)
				out.Sale = &sale
			}
		}
		return out, err
	}))

	// Stored value: gift cards, store-credit vouchers, loyalty points (ADR-0020).
	r.With(auth.Require(PermSaleCreate)).Post("/gift-cards", post(http.StatusCreated, func(r *http.Request, in GiftCardSaleInput) (any, error) {
		return s.SellGiftCard(r.Context(), in)
	}))
	r.With(anyPOS).Get("/gift-cards/{code}", get(func(r *http.Request) (any, error) {
		return s.GetCard(r.Context(), chi.URLParam(r, "code"))
	}))
	r.With(auth.Require(PermStoredValueManage)).Post("/gift-cards/{code}/status", post(http.StatusOK, func(r *http.Request, in CardStatusInput) (any, error) {
		in.Code = chi.URLParam(r, "code")
		return s.SetCardStatus(r.Context(), in)
	}))
	r.With(anyPOS).Get("/loyalty/program", get(func(r *http.Request) (any, error) {
		return s.GetLoyaltyProgram(r.Context())
	}))
	r.With(auth.Require(PermStoredValueManage)).Put("/loyalty/program", post(http.StatusOK, func(r *http.Request, in LoyaltyProgram) (any, error) {
		return s.SaveLoyaltyProgram(r.Context(), in)
	}))
	r.With(anyPOS).Get("/loyalty/accounts/{customer_id}", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "customer_id")
		if err != nil {
			return nil, err
		}
		return s.GetLoyaltyAccount(r.Context(), id)
	}))

	// Fiscal integration: FBR, ZATCA or the mock (ADR-0021).
	anyFiscal := auth.RequireAny(PermFiscalManage, PermShiftView)
	r.With(anyFiscal).Get("/fiscal/settings", get(func(r *http.Request) (any, error) {
		return s.GetFiscalSettings(r.Context())
	}))
	r.With(auth.Require(PermFiscalManage)).Put("/fiscal/settings", post(http.StatusOK, func(r *http.Request, in FiscalSettingsInput) (any, error) {
		return s.SaveFiscalSettings(r.Context(), in)
	}))
	r.With(anyFiscal).Get("/fiscal/submissions", get(func(r *http.Request) (any, error) {
		limit, err := httpx.Limit(r, 50, 200)
		if err != nil {
			return nil, err
		}
		f := FiscalFilter{Status: r.URL.Query().Get("status"), Limit: limit}
		var cur FiscalCursor
		ok, err := httpx.DecodeCursor(r, &cur)
		if err != nil {
			return nil, err
		}
		if ok {
			f.After = &cur
		}
		items, next, err := s.ListFiscal(r.Context(), f)
		page := httpx.Page[FiscalSubmission]{Items: items}
		if next != nil {
			page.NextCursor = httpx.EncodeCursor(next)
		}
		return page, err
	}))
	r.With(auth.Require(PermFiscalManage)).Post("/fiscal/submissions/{id}/retry", post(http.StatusOK, func(r *http.Request, _ struct{}) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.RetryFiscal(r.Context(), id)
	}))
	r.With(anyPOS).Get("/receipts/{id}/fiscal", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.ReceiptFiscal(r.Context(), id)
	}))

	// Held carts.
	r.With(auth.RequireAny(PermSaleCreate, PermShiftOpen, PermShiftClose, PermShiftView, PermRegisterManage, PermTableManage)).Get("/tables", get(func(r *http.Request) (any, error) {
		items, err := s.ListTables(r.Context(), r.URL.Query().Get("all") == "true")
		return httpx.Page[Table]{Items: items}, err
	}))
	r.With(auth.Require(PermTableManage)).Post("/tables", post(http.StatusCreated, func(r *http.Request, in TableInput) (any, error) {
		return s.SaveTable(r.Context(), uuid.Nil, in)
	}))
	r.With(auth.Require(PermTableManage)).Put("/tables/{id}", post(http.StatusOK, func(r *http.Request, in TableInput) (any, error) {
		tableID, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			return nil, apperr.NotFound("table")
		}
		return s.SaveTable(r.Context(), tableID, in)
	}))
	r.With(auth.Require(PermSaleCreate)).Post("/held-carts", post(http.StatusCreated, func(r *http.Request, in HoldInput) (any, error) {
		return s.Hold(r.Context(), in)
	}))
	r.With(auth.Require(PermSaleCreate)).Get("/held-carts", get(func(r *http.Request) (any, error) {
		terminalID, err := httpx.QueryUUID(r, "terminal_id")
		if err != nil {
			return nil, err
		}
		if terminalID == uuid.Nil {
			return nil, apperr.Validation("invalid_query", "terminal_id is required")
		}
		items, err := s.ListHeld(r.Context(), terminalID)
		return httpx.Page[HeldCart]{Items: items}, err
	}))
	r.With(auth.Require(PermSaleCreate)).Post("/held-carts/{id}/resume", post(http.StatusOK, func(r *http.Request, _ struct{}) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.Resume(r.Context(), id)
	}))
	r.With(auth.Require(PermKitchenSend)).Post("/held-carts/{id}/move", post(http.StatusOK, func(r *http.Request, in MoveTableInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.MoveTable(r.Context(), id, in)
	}))
	r.With(auth.Require(PermSaleCreate)).Delete("/held-carts/{id}", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.Discard(r.Context(), id)
	}))

	// Delivery (R3, ADR-0040).
	deliveryView := auth.RequireAny(PermDeliveryView, PermDeliveryDispatch, PermDeliverySetup, PermSaleCreate)
	r.With(deliveryView).Get("/delivery-zones", get(func(r *http.Request) (any, error) {
		items, err := s.ListZones(r.Context())
		return httpx.Page[Zone]{Items: items}, err
	}))
	r.With(auth.Require(PermDeliverySetup)).Post("/delivery-zones", post(http.StatusCreated, func(r *http.Request, in ZoneInput) (any, error) {
		return s.SaveZone(r.Context(), uuid.Nil, in)
	}))
	r.With(auth.Require(PermDeliverySetup)).Put("/delivery-zones/{id}", post(http.StatusOK, func(r *http.Request, in ZoneInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.SaveZone(r.Context(), id, in)
	}))
	r.With(deliveryView).Get("/riders", get(func(r *http.Request) (any, error) {
		items, err := s.ListRiders(r.Context())
		return httpx.Page[Rider]{Items: items}, err
	}))
	r.With(auth.Require(PermDeliverySetup)).Post("/riders", post(http.StatusCreated, func(r *http.Request, in RiderInput) (any, error) {
		return s.SaveRider(r.Context(), uuid.Nil, in)
	}))
	r.With(auth.Require(PermDeliverySetup)).Put("/riders/{id}", post(http.StatusOK, func(r *http.Request, in RiderInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.SaveRider(r.Context(), id, in)
	}))
	r.With(auth.Require(PermDeliveryDispatch)).Post("/riders/{id}/settle", post(http.StatusOK, func(r *http.Request, in SettleInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.SettleRider(r.Context(), id, in)
	}))
	r.With(deliveryView).Get("/deliveries", get(func(r *http.Request) (any, error) {
		items, err := s.ListDeliveries(r.Context(), r.URL.Query().Get("status"))
		return httpx.Page[Delivery]{Items: items}, err
	}))
	r.With(deliveryView).Get("/deliveries/lookup", get(func(r *http.Request) (any, error) {
		return s.LookupPhone(r.Context(), r.URL.Query().Get("phone"))
	}))
	r.With(auth.Require(PermDeliveryDispatch)).Post("/deliveries/{id}/actions", post(http.StatusOK, func(r *http.Request, in DeliveryAction) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.MoveDelivery(r.Context(), id, in)
	}))

	// Kitchens (R4, ADR-0041).
	kitchenAny := auth.RequireAny(PermKitchenView, PermKitchenSend, PermKitchenPrepare, PermKitchenSetup)
	r.With(kitchenAny).Get("/kitchen-stations", get(func(r *http.Request) (any, error) {
		items, err := s.ListStations(r.Context())
		return httpx.Page[Station]{Items: items}, err
	}))
	r.With(auth.Require(PermKitchenSetup)).Post("/kitchen-stations", post(http.StatusCreated, func(r *http.Request, in StationInput) (any, error) {
		return s.SaveStation(r.Context(), uuid.Nil, in)
	}))
	r.With(auth.Require(PermKitchenSetup)).Put("/kitchen-stations/{id}", post(http.StatusOK, func(r *http.Request, in StationInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.SaveStation(r.Context(), id, in)
	}))
	r.With(auth.Require(PermKitchenSend)).Post("/kitchen-tickets", post(http.StatusCreated, func(r *http.Request, in TicketInput) (any, error) {
		return s.SendTicket(r.Context(), in)
	}))
	r.With(auth.RequireAny(PermKitchenView, PermKitchenPrepare, PermKitchenSend)).Get("/kitchen-tickets", get(func(r *http.Request) (any, error) {
		station, err := httpx.QueryUUID(r, "station_id")
		if err != nil {
			return nil, err
		}
		items, err := s.ListTickets(r.Context(), station, r.URL.Query().Get("served") == "true")
		return httpx.Page[Ticket]{Items: items}, err
	}))
	r.With(auth.RequireAny(PermKitchenView, PermKitchenPrepare, PermKitchenSend)).Get("/kitchen-tickets/{id}", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.GetTicket(r.Context(), id)
	}))
	kitchenSee := auth.RequireAny(PermKitchenView, PermKitchenPrepare, PermKitchenSend)
	r.With(kitchenAny).Get("/order-settings", get(func(r *http.Request) (any, error) {
		return s.GetOrderSettings(r.Context())
	}))
	r.With(auth.Require(PermKitchenSetup)).Put("/order-settings", post(http.StatusOK, func(r *http.Request, in OrderSettingsInput) (any, error) {
		return s.SaveOrderSettings(r.Context(), in)
	}))
	r.With(kitchenSee).Get("/order-board", get(func(r *http.Request) (any, error) {
		return s.OrderBoard(r.Context())
	}))
	r.With(auth.RequireAny(PermKitchenAccept, PermKitchenReject)).Post("/kitchen-tickets/{id}/decide", post(http.StatusOK, func(r *http.Request, in DecideInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.DecideTicket(r.Context(), id, in)
	}))
	r.With(auth.Require(PermKitchenPrepare)).Post("/kitchen-lines/recall", post(http.StatusOK, func(r *http.Request, in LinesInput) (any, error) {
		items, err := s.RecallLines(r.Context(), in)
		return httpx.Page[KitchenLine]{Items: items}, err
	}))
	r.With(auth.Require(PermKitchenSend)).Post("/kitchen-lines/seen", post(http.StatusOK, func(r *http.Request, in LinesInput) (any, error) {
		return s.SeenRejects(r.Context(), in)
	}))
	r.With(kitchenSee).Post("/kitchen-lines/lookup", post(http.StatusOK, func(r *http.Request, in LinesInput) (any, error) {
		items, err := s.LinesLeft(r.Context(), in)
		return httpx.Page[KitchenLine]{Items: items}, err
	}))
	r.With(auth.Require(PermKitchenSoldOut)).Post("/sold-out", post(http.StatusOK, func(r *http.Request, in SoldOutInput) (any, error) {
		return s.SetSoldOut(r.Context(), in)
	}))
	r.With(auth.RequireAny(PermKitchenPrepare, PermKitchenSend)).Post("/kitchen-lines/status", post(http.StatusOK, func(r *http.Request, in LineStatusInput) (any, error) {
		items, err := s.MoveLines(r.Context(), in)
		return httpx.Page[KitchenLine]{Items: items}, err
	}))
	r.With(auth.RequireAny(PermKitchenSend, PermKitchenVoid)).Post("/kitchen-lines/{id}/void", post(http.StatusOK, func(r *http.Request, in KitchenVoidInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.VoidKitchenLine(r.Context(), id, in)
	}))

	// Foodpanda.
	manage := auth.Require(PermFoodpandaManage)
	fpOrder := func(fn func(context.Context, uuid.UUID) (FoodpandaOrder, error)) http.HandlerFunc {
		return post(http.StatusOK, func(r *http.Request, _ struct{}) (any, error) {
			id, err := httpx.PathUUID(r, "id")
			if err != nil {
				return nil, err
			}
			return fn(r.Context(), id)
		})
	}
	r.With(manage).Get("/foodpanda/settings", get(func(r *http.Request) (any, error) {
		return s.GetFoodpanda(r.Context())
	}))
	r.With(manage).Put("/foodpanda/settings", post(http.StatusOK, func(r *http.Request, in FoodpandaSettingsInput) (any, error) {
		return s.SaveFoodpanda(r.Context(), in)
	}))
	r.With(manage).Post("/foodpanda/check", post(http.StatusOK, func(r *http.Request, _ struct{}) (any, error) {
		return s.CheckFoodpanda(r.Context())
	}))
	r.With(manage).Post("/foodpanda/outlets", post(http.StatusCreated, func(r *http.Request, in FoodpandaOutletInput) (any, error) {
		return s.SaveFoodpandaOutlet(r.Context(), uuid.Nil, in)
	}))
	r.With(manage).Put("/foodpanda/outlets/{id}", post(http.StatusOK, func(r *http.Request, in FoodpandaOutletInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.SaveFoodpandaOutlet(r.Context(), id, in)
	}))
	r.With(manage).Get("/foodpanda/outlets/{id}/store", get(func(r *http.Request) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		items, err := s.GetFoodpandaStore(r.Context(), id)
		return httpx.Page[FoodpandaStore]{Items: items}, err
	}))
	r.With(manage).Put("/foodpanda/outlets/{id}/store", post(http.StatusOK, func(r *http.Request, in FoodpandaStoreInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		items, err := s.SetFoodpandaStore(r.Context(), id, in)
		return httpx.Page[FoodpandaStore]{Items: items}, err
	}))
	r.With(manage).Post("/foodpanda/payouts", post(http.StatusCreated, func(r *http.Request, in FoodpandaPayoutInput) (any, error) {
		return s.FoodpandaPayout(r.Context(), in)
	}))
	fpDecide := auth.RequireAny(PermKitchenAccept, PermKitchenReject)
	r.With(auth.RequireAny(PermFoodpandaManage, PermKitchenAccept)).Post("/foodpanda/match", post(http.StatusOK, func(r *http.Request, in FoodpandaMatchInput) (any, error) {
		return s.MatchFoodpanda(r.Context(), in)
	}))
	r.With(auth.RequireAny(PermFoodpandaManage, PermKitchenView, PermKitchenPrepare, PermKitchenSend)).Get("/foodpanda/orders", get(func(r *http.Request) (any, error) {
		limit, err := httpx.Limit(r, 50, 200)
		if err != nil {
			return nil, err
		}
		items, err := s.ListFoodpandaOrders(r.Context(), r.URL.Query().Get("status"), limit)
		return httpx.Page[FoodpandaOrder]{Items: items}, err
	}))
	r.With(fpDecide).Post("/foodpanda/orders/{id}/decide", post(http.StatusOK, func(r *http.Request, in FoodpandaDecideInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.DecideFoodpanda(r.Context(), id, in)
	}))
	r.With(auth.RequireAny(PermKitchenAccept, PermKitchenPrepare, PermKitchenSend)).Post("/foodpanda/orders/{id}/handed-over", fpOrder(s.HandOverFoodpanda))
	r.With(kitchenSee).Post("/foodpanda/orders/{id}/seen", fpOrder(s.SeenFoodpanda))
	r.With(auth.RequireAny(PermFoodpandaManage, PermKitchenAccept)).Post("/foodpanda/orders/{id}/send-again", fpOrder(s.RetellFoodpanda))

	// Coupons (R5, ADR-0042).
	r.With(auth.RequireAny(PermCouponManage, PermSaleCreate)).Get("/coupons", get(func(r *http.Request) (any, error) {
		items, err := s.ListCoupons(r.Context())
		return httpx.Page[Coupon]{Items: items}, err
	}))
	r.With(auth.Require(PermCouponManage)).Post("/coupons", post(http.StatusCreated, func(r *http.Request, in CouponInput) (any, error) {
		return s.SaveCoupon(r.Context(), uuid.Nil, in)
	}))
	r.With(auth.Require(PermCouponManage)).Put("/coupons/{id}", post(http.StatusOK, func(r *http.Request, in CouponInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		return s.SaveCoupon(r.Context(), id, in)
	}))
	// Promotions running now on a cart (X1, ADR-0047).
	r.With(auth.Require(PermSaleCreate)).Post("/promotions/quote", post(http.StatusOK, func(r *http.Request, in QuoteInput) (any, error) {
		return s.QuotePromotions(r.Context(), in)
	}))
	r.With(auth.Require(PermSaleCreate)).Post("/coupons/check", post(http.StatusOK, func(r *http.Request, in CouponCheck) (any, error) {
		return s.CheckCoupon(r.Context(), in)
	}))

	// Offline sync.
	r.With(auth.Require(PermSaleCreate)).Post("/sync", post(http.StatusOK, func(r *http.Request, in SyncInput) (any, error) {
		return s.Sync(r.Context(), in)
	}))
	r.With(auth.RequireAny(PermShiftClose, PermShiftView)).Get("/sync/failed", get(func(r *http.Request) (any, error) {
		limit, err := httpx.Limit(r, 50, 200)
		if err != nil {
			return nil, err
		}
		items, err := s.FailedSync(r.Context(), limit)
		return httpx.Page[FailedItem]{Items: items}, err
	}))

	// Offline-sync review queue (docs/10 §8.3).
	r.With(auth.RequireAny(PermConflictResolve, PermShiftView)).Get("/sync/conflicts", get(func(r *http.Request) (any, error) {
		limit, err := httpx.Limit(r, 50, 200)
		if err != nil {
			return nil, err
		}
		f := ConflictFilter{Status: r.URL.Query().Get("status"), Code: r.URL.Query().Get("code"), Limit: limit}
		if f.ShiftID, err = httpx.QueryUUID(r, "shift_id"); err != nil {
			return nil, err
		}
		if f.TerminalID, err = httpx.QueryUUID(r, "terminal_id"); err != nil {
			return nil, err
		}
		var cur ConflictCursor
		ok, err := httpx.DecodeCursor(r, &cur)
		if err != nil {
			return nil, err
		}
		if ok {
			f.After = &cur
		}
		items, next, err := s.ListConflicts(r.Context(), f)
		page := httpx.Page[Conflict]{Items: items}
		if next != nil {
			page.NextCursor = httpx.EncodeCursor(next)
		}
		return page, err
	}))
	r.With(auth.Require(PermConflictResolve)).Post("/sync/conflicts/{id}/resolve", post(http.StatusOK, func(r *http.Request, in ResolveInput) (any, error) {
		id, err := httpx.PathUUID(r, "id")
		if err != nil {
			return nil, err
		}
		in.ConflictID = id
		out, err := s.ResolveConflict(r.Context(), in)
		if err == nil && out.Receipt != nil {
			rc := hideCost(r.Context(), *out.Receipt)
			out.Receipt = &rc
		}
		return out, err
	}))
	return r
}

func canSeeCost(ctx context.Context) bool {
	id, _ := tenancy.From(ctx)
	return id.Can(sales.PermProfitView)
}

// hideMinPrice blanks the item minimum price, as Lookup does, for users without sales.profit.view.
func hideMinPrice(items []CatalogItem) {
	for i := range items {
		items[i].MinPrice = nil
	}
}

// hideCost blanks cost and profit for users without sales.profit.view (docs/15 field rules).
func hideCost(ctx context.Context, out SaleResult) SaleResult {
	if canSeeCost(ctx) {
		return out
	}
	out.CostTotal, out.Profit = dec.Zero, dec.Zero
	for i := range out.Lines {
		l := &out.Lines[i]
		l.UnitCost, l.CostTotal, l.Profit = dec.Zero, dec.Zero, dec.Zero
	}
	w := out.Warnings[:0:0]
	for _, x := range out.Warnings {
		if x != "below_cost" {
			w = append(w, x)
		}
	}
	out.Warnings = w
	return out
}

// post builds a handler that decodes a JSON body into T, runs fn and writes the result.
func post[T any](status int, fn func(r *http.Request, in T) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in T
		if r.ContentLength != 0 {
			if err := httpx.Decode(w, r, &in); err != nil {
				httpx.Error(w, r, err)
				return
			}
		}
		out, err := fn(r, in)
		if err != nil {
			httpx.Error(w, r, err)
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
