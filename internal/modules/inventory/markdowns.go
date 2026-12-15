package inventory

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// Apparel (X6, ADR-0051): markdowns and the size × colour grid.

// SrcMarkdown is the numbering and audit source of a markdown.
const SrcMarkdown = "inventory.markdown"

// MarkdownInput cuts the sale price of every item that matches all the scopes given (at least one): a season, a
// collection, a category, or a list of items. A style's variants match through their own season and collection
// (copied from the style) or category; items listed by id take their variants with them.
type MarkdownInput struct {
	CompanyID  uuid.UUID   `json:"-"`
	Name       string      `json:"name"`
	Percent    dec.Decimal `json:"percent"`
	Season     string      `json:"season"`
	Collection string      `json:"collection"`
	CategoryID uuid.UUID   `json:"category_id"`
	ItemIDs    []uuid.UUID `json:"item_ids"`
}

// Markdown is a markdown with the items it changed.
type Markdown struct {
	ID         uuid.UUID      `json:"id"`
	DocNo      string         `json:"doc_no"`
	Name       string         `json:"name"`
	Percent    dec.Decimal    `json:"percent"`
	Season     *string        `json:"season"`
	Collection *string        `json:"collection"`
	CategoryID *uuid.UUID     `json:"category_id"`
	Status     string         `json:"status"`
	CreatedAt  time.Time      `json:"created_at"`
	Items      int            `json:"items"`
	Lines      []MarkdownLine `json:"lines,omitempty"`
}

// MarkdownLine is one item's price before and after.
type MarkdownLine struct {
	ItemID   uuid.UUID   `json:"item_id"`
	Code     string      `json:"code"`
	Name     string      `json:"name"`
	OldPrice dec.Decimal `json:"old_price"`
	NewPrice dec.Decimal `json:"new_price"`
}

// markdownPrice is the price after the cut, to the cent.
func markdownPrice(old, percent dec.Decimal) dec.Decimal {
	return old.Mul(dec.I(100).Sub(percent)).Div(dec.I(100)).Round(2)
}

// ApplyMarkdown cuts the prices now and keeps the old ones.
func (s *Service) ApplyMarkdown(ctx context.Context, in MarkdownInput) (Markdown, error) {
	in.Name, in.Season, in.Collection = strings.TrimSpace(in.Name), strings.TrimSpace(in.Season), strings.TrimSpace(in.Collection)
	if in.Name == "" {
		return Markdown{}, apperr.Validation("name_required", "give the markdown a name")
	}
	if !in.Percent.IsPositive() || !in.Percent.LessThan(dec.I(100)) {
		return Markdown{}, apperr.Validation("bad_percent", "the markdown is a percent between 0 and 100")
	}
	if in.Season == "" && in.Collection == "" && in.CategoryID == uuid.Nil && len(in.ItemIDs) == 0 {
		return Markdown{}, apperr.Validation("no_scope", "choose a season, a collection, a category or items")
	}
	var out Markdown
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		rows, err := tx.Query(ctx, `
			SELECT i.id, i.code, i.name, i.sale_price FROM inventory.items i
			WHERE i.company_id = $1 AND i.deleted_at IS NULL AND i.sale_price > 0
			  AND ($2 = '' OR i.season = $2) AND ($3 = '' OR i.collection = $3)
			  AND ($4::uuid IS NULL OR i.category_id = $4)
			  AND (coalesce(cardinality($5::uuid[]), 0) = 0 OR i.id = ANY($5) OR i.template_id = ANY($5))
			ORDER BY i.code FOR UPDATE`,
			in.CompanyID, in.Season, in.Collection, nullUUID(in.CategoryID), in.ItemIDs)
		if err != nil {
			return err
		}
		lines, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (MarkdownLine, error) {
			var l MarkdownLine
			err := r.Scan(&l.ItemID, &l.Code, &l.Name, &l.OldPrice)
			l.NewPrice = markdownPrice(l.OldPrice, in.Percent)
			return l, err
		})
		if err != nil {
			return err
		}
		if len(lines) == 0 {
			return apperr.Validation("no_items", "no priced item matches this markdown")
		}
		docNo, err := numbering.Next(ctx, tx, in.CompanyID, SrcMarkdown, "MD")
		if err != nil {
			return err
		}
		out = Markdown{ID: ids.New(), DocNo: docNo, Name: in.Name, Percent: in.Percent, Status: "applied", CreatedAt: time.Now(), Items: len(lines), Lines: lines}
		if in.Season != "" {
			out.Season = &in.Season
		}
		if in.Collection != "" {
			out.Collection = &in.Collection
		}
		if in.CategoryID != uuid.Nil {
			out.CategoryID = &in.CategoryID
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO inventory.markdowns (id, tenant_id, company_id, doc_no, name, percent, season, collection, category_id, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
			out.ID, id.TenantID, in.CompanyID, docNo, in.Name, in.Percent, out.Season, out.Collection, out.CategoryID, nullUUID(id.UserID)); err != nil {
			return err
		}
		for _, l := range lines {
			if _, err := tx.Exec(ctx, `INSERT INTO inventory.markdown_lines (markdown_id, item_id, tenant_id, old_price, new_price) VALUES ($1, $2, $3, $4, $5)`,
				out.ID, l.ItemID, id.TenantID, l.OldPrice, l.NewPrice); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE inventory.items SET sale_price = $2, version = version + 1, updated_at = now(), updated_by = $3 WHERE id = $1`,
				l.ItemID, l.NewPrice, nullUUID(id.UserID)); err != nil {
				return err
			}
		}
		return trail(ctx, tx, SrcMarkdown, out.ID, audit.ActionCreate, nil, out, "", nil)
	})
	return out, err
}

// RevertMarkdown puts the old prices back on the items whose price is still the marked-down one; an item
// repriced since keeps its new price.
func (s *Service) RevertMarkdown(ctx context.Context, companyID, markdownID uuid.UUID) (Markdown, error) {
	var out Markdown
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		var status string
		if err := tx.QueryRow(ctx, `SELECT status FROM inventory.markdowns WHERE id = $1 AND company_id = $2 FOR UPDATE`, markdownID, companyID).Scan(&status); err != nil {
			if err == pgx.ErrNoRows {
				return apperr.NotFound("markdown")
			}
			return err
		}
		if status != "applied" {
			return apperr.Conflict("already_reverted", "this markdown was already undone")
		}
		if _, err := tx.Exec(ctx, `
			UPDATE inventory.items i SET sale_price = l.old_price, version = i.version + 1, updated_at = now(), updated_by = $2
			FROM inventory.markdown_lines l WHERE l.markdown_id = $1 AND i.id = l.item_id AND i.sale_price = l.new_price`,
			markdownID, nullUUID(id.UserID)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE inventory.markdowns SET status = 'reverted', reverted_at = now(), reverted_by = $2 WHERE id = $1`,
			markdownID, nullUUID(id.UserID)); err != nil {
			return err
		}
		var err error
		if out, err = getMarkdown(ctx, tx, markdownID); err != nil {
			return err
		}
		return trail(ctx, tx, SrcMarkdown, markdownID, audit.ActionUpdate, nil, map[string]any{"status": "reverted"}, "", nil)
	})
	return out, err
}

const markdownCols = `m.id, m.doc_no, m.name, m.percent, m.season, m.collection, m.category_id, m.status, m.created_at,
	(SELECT count(*) FROM inventory.markdown_lines l WHERE l.markdown_id = m.id)`

func scanMarkdown(r pgx.Row) (Markdown, error) {
	var m Markdown
	err := r.Scan(&m.ID, &m.DocNo, &m.Name, &m.Percent, &m.Season, &m.Collection, &m.CategoryID, &m.Status, &m.CreatedAt, &m.Items)
	return m, err
}

func getMarkdown(ctx context.Context, tx pgx.Tx, markdownID uuid.UUID) (Markdown, error) {
	m, err := scanMarkdown(tx.QueryRow(ctx, `SELECT `+markdownCols+` FROM inventory.markdowns m WHERE m.id = $1`, markdownID))
	if err == pgx.ErrNoRows {
		return m, apperr.NotFound("markdown")
	}
	if err != nil {
		return m, err
	}
	rows, err := tx.Query(ctx, `
		SELECT l.item_id, i.code, i.name, l.old_price, l.new_price FROM inventory.markdown_lines l JOIN inventory.items i ON i.id = l.item_id
		WHERE l.markdown_id = $1 ORDER BY i.code`, markdownID)
	if err != nil {
		return m, err
	}
	m.Lines, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (MarkdownLine, error) {
		var l MarkdownLine
		return l, r.Scan(&l.ItemID, &l.Code, &l.Name, &l.OldPrice, &l.NewPrice)
	})
	return m, err
}

// GetMarkdown returns a markdown with its lines.
func (s *Service) GetMarkdown(ctx context.Context, markdownID uuid.UUID) (Markdown, error) {
	var out Markdown
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = getMarkdown(ctx, tx, markdownID)
		return err
	})
	return out, err
}

// ListMarkdowns lists the company's markdowns, newest first (at most 200).
func (s *Service) ListMarkdowns(ctx context.Context, companyID uuid.UUID) ([]Markdown, error) {
	out := []Markdown{}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+markdownCols+` FROM inventory.markdowns m WHERE m.company_id = $1 ORDER BY m.created_at DESC, m.id LIMIT 200`, companyID)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Markdown, error) { return scanMarkdown(r) })
		return err
	})
	return out, err
}

// VariantCell is one variant in the grid.
type VariantCell struct {
	ItemID    uuid.UUID   `json:"item_id"`
	Code      string      `json:"code"`
	Barcode   string      `json:"barcode"`
	SalePrice dec.Decimal `json:"sale_price"`
	OnHand    dec.Decimal `json:"on_hand"`
	Row       string      `json:"row"`
	Col       string      `json:"col"`
}

// VariantGrid is a style's variants as rows (the first attribute, e.g. size) × columns (the second, e.g. colour),
// with the stock on hand (available, every warehouse) of each and the totals.
type VariantGrid struct {
	RowAxis   string        `json:"row_axis"`
	ColAxis   string        `json:"col_axis"`
	Rows      []string      `json:"rows"`
	Cols      []string      `json:"cols"`
	Cells     []VariantCell `json:"cells"`
	RowTotals []dec.Decimal `json:"row_totals"`
	ColTotals []dec.Decimal `json:"col_totals"`
	Total     dec.Decimal   `json:"total"`
}

// GetVariantGrid builds the grid of a style. Values keep the order the variants were made in.
func (s *Service) GetVariantGrid(ctx context.Context, templateID uuid.UUID) (VariantGrid, error) {
	g := VariantGrid{Rows: []string{}, Cols: []string{}, Cells: []VariantCell{}, Total: dec.Zero}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT i.id, i.code, coalesce((SELECT b.barcode FROM inventory.item_barcodes b WHERE b.item_id = i.id ORDER BY b.barcode LIMIT 1), ''),
			       i.sale_price, coalesce((SELECT sum(sb.qty) FROM inventory.stock_balances sb WHERE sb.item_id = i.id AND sb.state = 'available'), 0),
			       i.variant_values
			FROM inventory.items i WHERE i.template_id = $1 AND i.deleted_at IS NULL ORDER BY i.created_at, i.id`, templateID)
		if err != nil {
			return err
		}
		type raw struct {
			c VariantCell
			v map[string]string
		}
		var list []raw
		for rows.Next() {
			var x raw
			var vals []byte
			if err := rows.Scan(&x.c.ItemID, &x.c.Code, &x.c.Barcode, &x.c.SalePrice, &x.c.OnHand, &vals); err != nil {
				rows.Close()
				return err
			}
			_ = json.Unmarshal(vals, &x.v)
			list = append(list, x)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		keys := axisKeys(list, func(r raw) map[string]string { return r.v })
		if len(keys) > 0 {
			g.RowAxis = keys[0]
		}
		if len(keys) > 1 {
			g.ColAxis = strings.Join(keys[1:], " / ")
		}
		rowAt, colAt := map[string]int{}, map[string]int{}
		for _, x := range list {
			r, c := x.v[g.RowAxis], ""
			var parts []string
			for _, k := range keys[min(1, len(keys)):] {
				parts = append(parts, x.v[k])
			}
			c = strings.Join(parts, " / ")
			if _, ok := rowAt[r]; !ok {
				rowAt[r] = len(g.Rows)
				g.Rows = append(g.Rows, r)
				g.RowTotals = append(g.RowTotals, dec.Zero)
			}
			if _, ok := colAt[c]; !ok {
				colAt[c] = len(g.Cols)
				g.Cols = append(g.Cols, c)
				g.ColTotals = append(g.ColTotals, dec.Zero)
			}
			x.c.Row, x.c.Col = r, c
			g.Cells = append(g.Cells, x.c)
			g.RowTotals[rowAt[r]] = g.RowTotals[rowAt[r]].Add(x.c.OnHand)
			g.ColTotals[colAt[c]] = g.ColTotals[colAt[c]].Add(x.c.OnHand)
			g.Total = g.Total.Add(x.c.OnHand)
		}
		return nil
	})
	return g, err
}

// axisKeys are the variants' attribute names: size first, then colour, then the rest by name (jsonb does not keep
// the order the axes were given in).
func axisKeys[T any](list []T, vals func(T) map[string]string) []string {
	seen := map[string]bool{}
	var keys []string
	for _, x := range list {
		for k := range vals(x) {
			if !seen[k] {
				seen[k] = true
				keys = append(keys, k)
			}
		}
	}
	rank := func(k string) int {
		switch strings.ToLower(k) {
		case "size":
			return 0
		case "color", "colour":
			return 1
		}
		return 2
	}
	sort.Slice(keys, func(i, j int) bool {
		if rank(keys[i]) != rank(keys[j]) {
			return rank(keys[i]) < rank(keys[j])
		}
		return keys[i] < keys[j]
	})
	return keys
}
