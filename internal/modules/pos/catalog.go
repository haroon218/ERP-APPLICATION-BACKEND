package pos

import (
	"context"
	"encoding/json"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Register bootstrap and catalog delta feed for the offline register (docs/10 §8.1, §13).
//
// A register starts with GET /pos/registers/{id}/bootstrap: its settings, the cashier's limits,
// the tenders, and the first page of a full catalog pass. It then calls GET /pos/catalog with the
// returned cursor until has_more is false, and from then on every 60 s with the last cursor to get
// what changed. The client upserts by id, so an entity sent twice is harmless.
//
// The full pass walks inventory.items by id (keyset). The delta pass walks pos.catalog_feed, which
// triggers keep (migration 0071), by (xid, entity, entity_id). The cursor's "since" is the oldest
// transaction still running when the previous pass started: every older transaction had finished,
// so nothing committed later can carry a smaller id.

// PermCatalogSync reads the register bootstrap and the catalog feed. A cashier (pos.sale.create)
// and a register manager may read them too.
const PermCatalogSync = "pos.catalog.sync"

// CatalogUnit is an alternate unit of an item.
type CatalogUnit struct {
	UomID          uuid.UUID    `json:"uom_id"`
	Uom            string       `json:"uom"`
	Factor         dec.Decimal  `json:"factor"`
	SalePrice      *dec.Decimal `json:"sale_price"`
	IsSalesDefault bool         `json:"is_sales_default"`
}

// CatalogBarcode is a barcode of an item, optionally of one of its units.
type CatalogBarcode struct {
	Barcode string     `json:"barcode"`
	UomID   *uuid.UUID `json:"uom_id"`
	Kind    string     `json:"kind"`
}

// CatalogPrice is a price-list price of an item.
type CatalogPrice struct {
	PriceListID uuid.UUID   `json:"price_list_id"`
	UomID       uuid.UUID   `json:"uom_id"`
	MinQty      dec.Decimal `json:"min_qty"`
	Price       dec.Decimal `json:"price"`
	ValidFrom   *string     `json:"valid_from"`
	ValidTo     *string     `json:"valid_to"`
}

// CatalogItem is what the register keeps of an item. Deleted is true for an item that was removed:
// the register drops it. A blocked or discontinued item, or one no longer sold, comes with its
// status and is_sold so the register stops offering it.
type CatalogItem struct {
	ID            uuid.UUID        `json:"id"`
	Code          string           `json:"code"`
	Name          string           `json:"name"`
	ItemType      string           `json:"item_type"`
	Status        string           `json:"status"`
	IsSold        bool             `json:"is_sold"`
	CategoryID    *uuid.UUID       `json:"category_id"`
	BaseUomID     uuid.UUID        `json:"base_uom_id"`
	BaseUom       string           `json:"base_uom"`
	SalesUomID    *uuid.UUID       `json:"sales_uom_id"`
	TrackMode     string           `json:"track_mode"`
	SecondaryUom  *string          `json:"secondary_uom"`
	StdQty2PerQty *dec.Decimal     `json:"std_qty2_per_qty"`
	Tracking      string           `json:"tracking"`
	SalePrice     dec.Decimal      `json:"sale_price"`
	MinPrice      *dec.Decimal     `json:"min_price"`
	Units         []CatalogUnit    `json:"units"`
	Barcodes      []CatalogBarcode `json:"barcodes"`
	Prices        []CatalogPrice   `json:"prices"`
	// Accessories are the items the till suggests when this one is sold (X7).
	Accessories []uuid.UUID `json:"accessories"`
	Deleted     bool        `json:"deleted"`
}

// CatalogPromotion is a promotion rule.
type CatalogPromotion struct {
	ID        uuid.UUID       `json:"id"`
	Name      string          `json:"name"`
	Kind      string          `json:"kind"`
	Rule      json.RawMessage `json:"rule"`
	ValidFrom *string         `json:"valid_from"`
	ValidTo   *string         `json:"valid_to"`
	Priority  int             `json:"priority"`
	IsActive  bool            `json:"is_active"`
}

// CatalogPriceList is a sale price list that applies to the register's branch.
type CatalogPriceList struct {
	ID        uuid.UUID  `json:"id"`
	Code      string     `json:"code"`
	Name      string     `json:"name"`
	Currency  string     `json:"currency"`
	BranchID  *uuid.UUID `json:"branch_id"`
	ValidFrom *string    `json:"valid_from"`
	ValidTo   *string    `json:"valid_to"`
	IsDefault bool       `json:"is_default"`
}

// CatalogRemoval names an entity the register must drop.
type CatalogRemoval struct {
	Entity string    `json:"entity"` // item, promotion, scale_format, price_list
	ID     uuid.UUID `json:"id"`
}

// CatalogPage is one page of the catalog feed. NextCursor is always set: on the last page of a
// pass (HasMore false) it is the cursor to poll with next time.
type CatalogPage struct {
	Full         bool                    `json:"full"` // a full pass: the register may drop what it was not sent
	Items        []CatalogItem           `json:"items"`
	Promotions   []CatalogPromotion      `json:"promotions"`
	ScaleFormats []inventory.ScaleFormat `json:"scale_formats"`
	PriceLists   []CatalogPriceList      `json:"price_lists"`
	Removed      []CatalogRemoval        `json:"removed"`
	NextCursor   string                  `json:"next_cursor"`
	HasMore      bool                    `json:"has_more"`
}

// CatalogCursor is the position in the feed. Clients treat it as opaque (base64 JSON).
type CatalogCursor struct {
	Mode string `json:"m"` // full or delta
	// Since: a delta pass returns feed rows with xid >= Since.
	Since int64 `json:"s"`
	// Until: the oldest running transaction when the pass started; the next pass starts there.
	Until int64 `json:"u"`
	// Keyset position inside the pass.
	AfterItem   uuid.UUID `json:"ai,omitempty"`
	AfterXid    int64     `json:"ax,omitempty"`
	AfterEntity string    `json:"ae,omitempty"`
	AfterID     uuid.UUID `json:"aid,omitempty"`
}

// TenderMethod is a payment method the register accepts.
type TenderMethod struct {
	Method string `json:"method"`
	Name   string `json:"name"`
	// GivesChange: the amount is what the customer hands over; the rest is change (cash only).
	GivesChange bool `json:"gives_change"`
	// NeedsReference: the register asks for a reference (card slip, wallet transaction, cheque no).
	NeedsReference bool `json:"needs_reference"`
}

// Tenders are the methods sellTx accepts.
var Tenders = []TenderMethod{
	{Method: "cash", Name: "Cash", GivesChange: true},
	{Method: "card", Name: "Card", NeedsReference: true},
	{Method: "wallet", Name: "Wallet", NeedsReference: true},
	{Method: "bank", Name: "Bank transfer", NeedsReference: true},
	{Method: "cheque", Name: "Cheque", NeedsReference: true},
	// Stored value (ADR-0020): the reference is the card or voucher number; points need a customer.
	{Method: TenderGiftCard, Name: "Gift card", NeedsReference: true},
	{Method: TenderStoreCredit, Name: "Store credit", NeedsReference: true},
	{Method: TenderPoints, Name: "Loyalty points"},
}

// cashierPerms are the permissions the register checks locally (buttons, limits).
var cashierPerms = []string{
	PermSaleCreate, PermSaleVoid, PermReturnCreate, PermDiscountOverride, PermShiftOpen, PermShiftClose, PermShiftView,
	PermApproveVariance, PermCashMove, PermDrawerOpen, PermConflictResolve, PermReturnNoReceipt, PermStoredValueManage,
	sales.PermPriceOverride, sales.PermPriceBelowMin, sales.PermDiscountApply, sales.PermSellOnCredit, sales.PermOverrideCredit,
	sales.PermProfitView,
}

// BootstrapCompany is the company the register sells for.
type BootstrapCompany struct {
	ID           uuid.UUID `json:"id"`
	Code         string    `json:"code"`
	Name         string    `json:"name"`
	BaseCurrency string    `json:"base_currency"`
	Timezone     string    `json:"timezone"`
}

// CashierLimits is what the signed-in cashier may do at this register.
type CashierLimits struct {
	UserID             uuid.UUID       `json:"user_id"`
	Permissions        map[string]bool `json:"permissions"`
	MaxLineDiscountPct *dec.Decimal    `json:"max_line_discount_pct"`
}

// Bootstrap is everything a register needs to start selling offline.
type Bootstrap struct {
	ServerTime time.Time        `json:"server_time"`
	Terminal   Terminal         `json:"terminal"`
	Company    BootstrapCompany `json:"company"`
	OpenShift  *Shift           `json:"open_shift"`
	Cashier    CashierLimits    `json:"cashier"`
	Tenders    []TenderMethod   `json:"tenders"`
	// Catalog is the first page of a full pass: continue with GET /pos/catalog?cursor=next_cursor
	// until has_more is false, then poll with the last cursor.
	Catalog CatalogPage `json:"catalog"`
}

// RegisterBootstrap returns the register's settings and the first page of a full catalog pass.
func (s *Service) RegisterBootstrap(ctx context.Context, terminalID uuid.UUID, limit int) (Bootstrap, error) {
	var out Bootstrap
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		if out.Terminal, err = getTerminalTx(ctx, tx, id.CompanyID, terminalID); err != nil {
			return err
		}
		if !out.Terminal.IsActive {
			return apperr.Conflict("terminal_inactive", "This register is switched off.")
		}
		c := &out.Company
		if err := tx.QueryRow(ctx, `SELECT id, code, name, base_currency, timezone, now() FROM core.companies WHERE id = $1`, id.CompanyID).
			Scan(&c.ID, &c.Code, &c.Name, &c.BaseCurrency, &c.Timezone, &out.ServerTime); err != nil {
			return err
		}
		if out.Terminal.OpenShiftID != nil {
			sh, err := lockShift(ctx, tx, id.CompanyID, *out.Terminal.OpenShiftID, "")
			if err != nil {
				return err
			}
			out.OpenShift = &sh
		}
		out.Cashier = CashierLimits{UserID: id.UserID, Permissions: map[string]bool{}, MaxLineDiscountPct: out.Terminal.MaxLineDiscountPct}
		for _, p := range cashierPerms {
			out.Cashier.Permissions[p] = id.Can(p)
		}
		out.Tenders = Tenders
		out.Catalog, err = catalogTx(ctx, tx, id.CompanyID, out.Terminal, CatalogCursor{}, limit)
		return err
	})
	return out, err
}

// Catalog returns one page of the catalog feed for a register. An empty cursor starts a full pass.
func (s *Service) Catalog(ctx context.Context, terminalID uuid.UUID, cur CatalogCursor, limit int) (CatalogPage, error) {
	var out CatalogPage
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		term, err := getTerminalTx(ctx, tx, id.CompanyID, terminalID)
		if err != nil {
			return err
		}
		out, err = catalogTx(ctx, tx, id.CompanyID, term, cur, limit)
		return err
	})
	return out, err
}

// snapshotXmin is the oldest transaction still running: every smaller id has finished.
func snapshotXmin(ctx context.Context, tx pgx.Tx) (int64, error) {
	var x int64
	err := tx.QueryRow(ctx, `SELECT pg_snapshot_xmin(pg_current_snapshot())::text::bigint`).Scan(&x)
	return x, err
}

func catalogTx(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, term Terminal, cur CatalogCursor, limit int) (CatalogPage, error) {
	if limit <= 0 {
		limit = 500
	}
	switch cur.Mode {
	case "":
		x, err := snapshotXmin(ctx, tx)
		if err != nil {
			return CatalogPage{}, err
		}
		cur = CatalogCursor{Mode: "full", Until: x}
		return fullPage(ctx, tx, companyID, term, cur, limit)
	case "full":
		return fullPage(ctx, tx, companyID, term, cur, limit)
	case "delta":
		if cur.AfterXid == 0 && cur.AfterEntity == "" {
			x, err := snapshotXmin(ctx, tx)
			if err != nil {
				return CatalogPage{}, err
			}
			cur.Until = x
		}
		return deltaPage(ctx, tx, companyID, term, cur, limit)
	}
	return CatalogPage{}, apperr.Validation("invalid_cursor", "The cursor is not valid. Start again from the first page.")
}

func emptyPage() CatalogPage {
	return CatalogPage{Items: []CatalogItem{}, Promotions: []CatalogPromotion{}, ScaleFormats: []inventory.ScaleFormat{},
		PriceLists: []CatalogPriceList{}, Removed: []CatalogRemoval{}}
}

// fullPage is a page of the full pass: items by id; promotions, scale formats and price lists (a
// handful per company) all on the first page.
func fullPage(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, term Terminal, cur CatalogCursor, limit int) (CatalogPage, error) {
	page := emptyPage()
	page.Full = true
	if cur.AfterItem == uuid.Nil {
		var err error
		if page.Promotions, err = loadPromotions(ctx, tx, companyID, nil); err != nil {
			return page, err
		}
		if page.ScaleFormats, err = loadScaleFormats(ctx, tx, companyID, nil); err != nil {
			return page, err
		}
		if page.PriceLists, _, err = loadPriceLists(ctx, tx, companyID, term, nil); err != nil {
			return page, err
		}
		// Inactive scale formats matter only to a delta.
		active := page.ScaleFormats[:0]
		for _, f := range page.ScaleFormats {
			if f.Active {
				active = append(active, f)
			}
		}
		page.ScaleFormats = active
	}
	rows, err := tx.Query(ctx, `
		SELECT id FROM inventory.items
		WHERE company_id = $1 AND deleted_at IS NULL AND is_sold AND id > $2
		ORDER BY id LIMIT $3`, companyID, cur.AfterItem, limit)
	if err != nil {
		return page, err
	}
	itemIDs, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return page, err
	}
	if page.Items, _, err = loadItems(ctx, tx, companyID, term, itemIDs); err != nil {
		return page, err
	}
	next := cur
	if len(itemIDs) == limit {
		next.AfterItem = itemIDs[len(itemIDs)-1]
		page.HasMore = true
	} else {
		next = CatalogCursor{Mode: "delta", Since: cur.Until, Until: cur.Until}
	}
	page.NextCursor = encodeCatalogCursor(next)
	return page, nil
}

type feedRow struct {
	entity string
	id     uuid.UUID
	xid    int64
}

// deltaPage is a page of changes since cur.Since.
func deltaPage(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, term Terminal, cur CatalogCursor, limit int) (CatalogPage, error) {
	page := emptyPage()
	rows, err := tx.Query(ctx, `
		SELECT entity, entity_id, xid FROM pos.catalog_feed
		WHERE company_id = $1 AND xid >= $2 AND (xid, entity, entity_id) > ($3::bigint, $4::text, $5::uuid)
		ORDER BY xid, entity, entity_id LIMIT $6`,
		companyID, cur.Since, cur.AfterXid, cur.AfterEntity, cur.AfterID, limit)
	if err != nil {
		return page, err
	}
	feed, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (feedRow, error) {
		var f feedRow
		err := r.Scan(&f.entity, &f.id, &f.xid)
		return f, err
	})
	if err != nil {
		return page, err
	}
	byEntity := map[string][]uuid.UUID{}
	for _, f := range feed {
		byEntity[f.entity] = append(byEntity[f.entity], f.id)
	}
	removed := func(entity string, want []uuid.UUID, found map[uuid.UUID]bool) {
		for _, id := range want {
			if !found[id] {
				page.Removed = append(page.Removed, CatalogRemoval{Entity: entity, ID: id})
			}
		}
	}
	if ids := byEntity["item"]; len(ids) > 0 {
		items, found, err := loadItems(ctx, tx, companyID, term, ids)
		if err != nil {
			return page, err
		}
		page.Items = items
		removed("item", ids, found)
	}
	if ids := byEntity["promotion"]; len(ids) > 0 {
		if page.Promotions, err = loadPromotions(ctx, tx, companyID, ids); err != nil {
			return page, err
		}
		found := map[uuid.UUID]bool{}
		for _, p := range page.Promotions {
			found[p.ID] = true
		}
		removed("promotion", ids, found)
	}
	if ids := byEntity["scale_format"]; len(ids) > 0 {
		if page.ScaleFormats, err = loadScaleFormats(ctx, tx, companyID, ids); err != nil {
			return page, err
		}
		found := map[uuid.UUID]bool{}
		for _, f := range page.ScaleFormats {
			found[f.ID] = true
		}
		removed("scale_format", ids, found)
	}
	if ids := byEntity["price_list"]; len(ids) > 0 {
		var found map[uuid.UUID]bool
		if page.PriceLists, found, err = loadPriceLists(ctx, tx, companyID, term, ids); err != nil {
			return page, err
		}
		removed("price_list", ids, found)
	}
	next := cur
	if len(feed) == limit {
		last := feed[len(feed)-1]
		next.AfterXid, next.AfterEntity, next.AfterID = last.xid, last.entity, last.id
		page.HasMore = true
	} else {
		next = CatalogCursor{Mode: "delta", Since: cur.Until, Until: cur.Until}
	}
	page.NextCursor = encodeCatalogCursor(next)
	return page, nil
}

// loadItems loads items with their units, barcodes and prices, in the order of ids. found holds
// every id that exists in the company (deleted ones come back with Deleted set).
func loadItems(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, term Terminal, ids []uuid.UUID) ([]CatalogItem, map[uuid.UUID]bool, error) {
	out := []CatalogItem{}
	found := map[uuid.UUID]bool{}
	if len(ids) == 0 {
		return out, found, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT i.id, i.code, i.name, i.item_type, i.status, i.is_sold, i.category_id, i.base_uom_id, bu.code, i.sales_uom_id,
			i.track_mode, su.code, i.std_qty2_per_qty, i.tracking, i.sale_price, i.min_price, i.deleted_at IS NOT NULL
		FROM inventory.items i
		JOIN inventory.uoms bu ON bu.id = i.base_uom_id
		LEFT JOIN inventory.uoms su ON su.id = i.secondary_uom_id
		WHERE i.company_id = $1 AND i.id = ANY($2)
		ORDER BY i.id`, companyID, ids)
	if err != nil {
		return nil, nil, err
	}
	idx := map[uuid.UUID]int{}
	for rows.Next() {
		var it CatalogItem
		if err := rows.Scan(&it.ID, &it.Code, &it.Name, &it.ItemType, &it.Status, &it.IsSold, &it.CategoryID, &it.BaseUomID, &it.BaseUom,
			&it.SalesUomID, &it.TrackMode, &it.SecondaryUom, &it.StdQty2PerQty, &it.Tracking, &it.SalePrice, &it.MinPrice, &it.Deleted); err != nil {
			rows.Close()
			return nil, nil, err
		}
		it.SalePrice = dec.Cost(it.SalePrice)
		it.Units, it.Barcodes, it.Prices, it.Accessories = []CatalogUnit{}, []CatalogBarcode{}, []CatalogPrice{}, []uuid.UUID{}
		found[it.ID] = true
		idx[it.ID] = len(out)
		out = append(out, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	live := make([]uuid.UUID, 0, len(out))
	for _, it := range out {
		if !it.Deleted {
			live = append(live, it.ID)
		}
	}
	if len(live) == 0 {
		return out, found, nil
	}

	rows, err = tx.Query(ctx, `
		SELECT iu.item_id, iu.uom_id, u.code, iu.factor, iu.sale_price, iu.is_sales_default
		FROM inventory.item_uoms iu JOIN inventory.uoms u ON u.id = iu.uom_id
		WHERE iu.item_id = ANY($1) ORDER BY iu.item_id, iu.factor, u.code`, live)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var itemID uuid.UUID
		var u CatalogUnit
		if err := rows.Scan(&itemID, &u.UomID, &u.Uom, &u.Factor, &u.SalePrice, &u.IsSalesDefault); err != nil {
			rows.Close()
			return nil, nil, err
		}
		out[idx[itemID]].Units = append(out[idx[itemID]].Units, u)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	rows, err = tx.Query(ctx, `
		SELECT item_id, barcode, uom_id, kind FROM inventory.item_barcodes
		WHERE company_id = $1 AND item_id = ANY($2) AND serial_id IS NULL ORDER BY item_id, barcode`, companyID, live)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var itemID uuid.UUID
		var b CatalogBarcode
		if err := rows.Scan(&itemID, &b.Barcode, &b.UomID, &b.Kind); err != nil {
			rows.Close()
			return nil, nil, err
		}
		out[idx[itemID]].Barcodes = append(out[idx[itemID]].Barcodes, b)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	rows, err = tx.Query(ctx, `
		SELECT pli.item_id, pli.price_list_id, pli.uom_id, pli.min_qty, pli.price, to_char(pli.valid_from, 'YYYY-MM-DD'), to_char(pli.valid_to, 'YYYY-MM-DD')
		FROM inventory.price_list_items pli JOIN inventory.price_lists pl ON pl.id = pli.price_list_id
		WHERE pl.company_id = $1 AND pl.kind = 'sale' AND (pl.branch_id IS NULL OR pl.branch_id = $3) AND pli.item_id = ANY($2)
		ORDER BY pli.item_id, pli.price_list_id, pli.uom_id, pli.min_qty`, companyID, live, term.BranchID)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var itemID uuid.UUID
		var p CatalogPrice
		if err := rows.Scan(&itemID, &p.PriceListID, &p.UomID, &p.MinQty, &p.Price, &p.ValidFrom, &p.ValidTo); err != nil {
			rows.Close()
			return nil, nil, err
		}
		p.Price = dec.Cost(p.Price)
		out[idx[itemID]].Prices = append(out[idx[itemID]].Prices, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	rows, err = tx.Query(ctx, `
		SELECT a.item_id, a.accessory_id FROM inventory.item_accessories a JOIN inventory.items i ON i.id = a.accessory_id
		WHERE a.item_id = ANY($1) AND i.deleted_at IS NULL ORDER BY a.item_id, a.sort`, live)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var itemID, accID uuid.UUID
		if err := rows.Scan(&itemID, &accID); err != nil {
			rows.Close()
			return nil, nil, err
		}
		out[idx[itemID]].Accessories = append(out[idx[itemID]].Accessories, accID)
	}
	rows.Close()
	return out, found, rows.Err()
}

// loadPromotions loads the company's promotions (all active ones when ids is nil).
func loadPromotions(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, ids []uuid.UUID) ([]CatalogPromotion, error) {
	q := `SELECT id, name, kind, rule, to_char(valid_from, 'YYYY-MM-DD'), to_char(valid_to, 'YYYY-MM-DD'), priority, is_active
		FROM inventory.promotions WHERE company_id = $1 AND `
	args := []any{companyID}
	if ids == nil {
		q += `is_active ORDER BY priority DESC, id LIMIT 1000`
	} else {
		q += `id = ANY($2) ORDER BY id`
		args = append(args, ids)
	}
	rows, err := tx.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (CatalogPromotion, error) {
		var p CatalogPromotion
		var rule []byte
		err := r.Scan(&p.ID, &p.Name, &p.Kind, &rule, &p.ValidFrom, &p.ValidTo, &p.Priority, &p.IsActive)
		p.Rule = rule
		return p, err
	})
	if out == nil {
		out = []CatalogPromotion{}
	}
	return out, err
}

// loadScaleFormats loads the company's scale barcode formats (every one when ids is nil).
func loadScaleFormats(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, ids []uuid.UUID) ([]inventory.ScaleFormat, error) {
	q := `SELECT id, company_id, name, prefix, item_digits, value_digits, value_kind, decimals, has_check_digit, is_active
		FROM inventory.scale_barcode_formats WHERE company_id = $1`
	args := []any{companyID}
	if ids != nil {
		q += ` AND id = ANY($2)`
		args = append(args, ids)
	}
	rows, err := tx.Query(ctx, q+` ORDER BY length(prefix) DESC, prefix LIMIT 1000`, args...)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (inventory.ScaleFormat, error) {
		var f inventory.ScaleFormat
		err := r.Scan(&f.ID, &f.CompanyID, &f.Name, &f.Prefix, &f.ItemDigits, &f.ValueDigits, &f.ValueKind, &f.Decimals, &f.HasCheckDigit, &f.Active)
		return f, err
	})
	if out == nil {
		out = []inventory.ScaleFormat{}
	}
	return out, err
}

// loadPriceLists loads the sale price lists of the register's branch (and of no branch). found
// holds the ids that still apply; a list that moved to another branch or became a purchase list
// is not found, so the delta removes it.
func loadPriceLists(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, term Terminal, ids []uuid.UUID) ([]CatalogPriceList, map[uuid.UUID]bool, error) {
	q := `SELECT id, code, name, currency_code, branch_id, to_char(valid_from, 'YYYY-MM-DD'), to_char(valid_to, 'YYYY-MM-DD'), is_default
		FROM inventory.price_lists WHERE company_id = $1 AND kind = 'sale' AND (branch_id IS NULL OR branch_id = $2)`
	args := []any{companyID, term.BranchID}
	if ids != nil {
		q += ` AND id = ANY($3)`
		args = append(args, ids)
	}
	rows, err := tx.Query(ctx, q+` ORDER BY code LIMIT 1000`, args...)
	if err != nil {
		return nil, nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (CatalogPriceList, error) {
		var p CatalogPriceList
		err := r.Scan(&p.ID, &p.Code, &p.Name, &p.Currency, &p.BranchID, &p.ValidFrom, &p.ValidTo, &p.IsDefault)
		return p, err
	})
	if err != nil {
		return nil, nil, err
	}
	found := map[uuid.UUID]bool{}
	for _, p := range out {
		found[p.ID] = true
	}
	if out == nil {
		out = []CatalogPriceList{}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].IsDefault && !out[j].IsDefault })
	return out, found, nil
}

func encodeCatalogCursor(c CatalogCursor) string { return httpx.EncodeCursor(c) }
