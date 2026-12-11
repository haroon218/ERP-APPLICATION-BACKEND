package pos

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Customer delta feed (docs/10 §8.1 store "customers", §13 GET /pos/customers?cursor=).
//
// The same design as the catalog feed: a full pass over the company's customers by id, then delta
// passes over pos.customer_feed (migration 0083) by (xid, party_id). Triggers upsert a feed row when
// the party, its customer profile, its khata (a sale, payment or return changes the balance) or its
// loyalty account changes. A party that stopped being a customer, or was deleted, comes back in
// Removed.

// CustomerCursor is the position in the customer feed. Clients treat it as opaque (base64 JSON).
type CustomerCursor struct {
	Mode  string `json:"m"` // full or delta
	Since int64  `json:"s"`
	Until int64  `json:"u"`
	// Keyset position inside the pass: the last party (full) or the last (xid, party) (delta).
	AfterID  uuid.UUID `json:"aid,omitempty"`
	AfterXid int64     `json:"ax,omitempty"`
}

// FeedCustomer is what a register keeps of a customer: enough to find them, sell on credit within
// the limit and show the khata balance and loyalty points offline.
type FeedCustomer struct {
	ID           uuid.UUID   `json:"id"`
	Code         string      `json:"code"`
	Name         string      `json:"name"`
	Phone        *string     `json:"phone"`
	WhatsApp     *string     `json:"whatsapp"`
	Email        *string     `json:"email"`
	TaxID        *string     `json:"tax_id"`
	PriceListID  *uuid.UUID  `json:"price_list_id"`
	CreditLimit  dec.Decimal `json:"credit_limit"`
	CreditDays   int         `json:"credit_days"`
	CreditPolicy string      `json:"credit_policy"`
	// Balance is the khata (receivable) balance: positive = the customer owes.
	Balance       dec.Decimal `json:"balance"`
	LoyaltyPoints dec.Decimal `json:"loyalty_points"`
	LoyaltyValue  dec.Decimal `json:"loyalty_value"`
}

// CustomerPage is one page of the customer feed. NextCursor is always set: on the last page of a
// pass (HasMore false) it is the cursor to poll with next time.
type CustomerPage struct {
	Full       bool           `json:"full"`
	Customers  []FeedCustomer `json:"customers"`
	Removed    []uuid.UUID    `json:"removed"`
	NextCursor string         `json:"next_cursor"`
	HasMore    bool           `json:"has_more"`
}

// Customers returns one page of the customer feed. An empty cursor starts a full pass.
func (s *Service) Customers(ctx context.Context, cur CustomerCursor, limit int) (CustomerPage, error) {
	var out CustomerPage
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		out, err = customersTx(ctx, tx, id.CompanyID, cur, limit)
		return err
	})
	return out, err
}

func customersTx(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, cur CustomerCursor, limit int) (CustomerPage, error) {
	if limit <= 0 {
		limit = 500
	}
	page := CustomerPage{Customers: []FeedCustomer{}, Removed: []uuid.UUID{}}
	switch cur.Mode {
	case "":
		x, err := snapshotXmin(ctx, tx)
		if err != nil {
			return page, err
		}
		cur = CustomerCursor{Mode: "full", Until: x}
	case "full":
	case "delta":
		if cur.AfterXid == 0 && cur.AfterID == uuid.Nil {
			x, err := snapshotXmin(ctx, tx)
			if err != nil {
				return page, err
			}
			cur.Until = x
		}
	default:
		return page, apperr.Validation("invalid_cursor", "The cursor is not valid. Start again from the first page.")
	}

	var ids []uuid.UUID
	var lastXid int64
	if cur.Mode == "full" {
		page.Full = true
		rows, err := tx.Query(ctx, `
			SELECT id FROM core.parties
			WHERE company_id = $1 AND is_customer AND deleted_at IS NULL AND id > $2
			ORDER BY id LIMIT $3`, companyID, cur.AfterID, limit)
		if err != nil {
			return page, err
		}
		if ids, err = pgx.CollectRows(rows, pgx.RowTo[uuid.UUID]); err != nil {
			return page, err
		}
	} else {
		rows, err := tx.Query(ctx, `
			SELECT party_id, xid FROM pos.customer_feed
			WHERE company_id = $1 AND xid >= $2 AND (xid, party_id) > ($3::bigint, $4::uuid)
			ORDER BY xid, party_id LIMIT $5`, companyID, cur.Since, cur.AfterXid, cur.AfterID, limit)
		if err != nil {
			return page, err
		}
		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id, &lastXid); err != nil {
				rows.Close()
				return page, err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return page, err
		}
	}

	found, err := loadFeedCustomers(ctx, tx, companyID, ids)
	if err != nil {
		return page, err
	}
	for _, id := range ids {
		if c, ok := found[id]; ok {
			page.Customers = append(page.Customers, c)
		} else {
			page.Removed = append(page.Removed, id)
		}
	}

	next := cur
	if len(ids) == limit {
		next.AfterID = ids[len(ids)-1]
		if cur.Mode == "delta" {
			next.AfterXid = lastXid
		}
		page.HasMore = true
	} else {
		next = CustomerCursor{Mode: "delta", Since: cur.Until, Until: cur.Until}
	}
	page.NextCursor = httpx.EncodeCursor(next)
	return page, nil
}

// loadFeedCustomers loads the customers among ids that still are customers of the company.
func loadFeedCustomers(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]FeedCustomer, error) {
	out := map[uuid.UUID]FeedCustomer{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT p.id, p.code, p.name, p.phone, p.whatsapp, p.email, p.tax_id,
		       cp.price_list_id, coalesce(cp.credit_limit, 0), coalesce(cp.credit_days, 0), coalesce(cp.credit_policy, 'warn'),
		       coalesce((SELECT sum(l.debit - l.credit) FROM acct.party_ledger l
		                 WHERE l.company_id = p.company_id AND l.party_id = p.id AND l.side = 'ar'), 0),
		       coalesce(la.points, 0), coalesce(la.value, 0)
		FROM core.parties p
		LEFT JOIN core.customer_profiles cp ON cp.party_id = p.id
		LEFT JOIN pos.loyalty_accounts la ON la.company_id = p.company_id AND la.party_id = p.id
		WHERE p.company_id = $1 AND p.id = ANY($2) AND p.is_customer AND p.deleted_at IS NULL`, companyID, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var c FeedCustomer
		if err := rows.Scan(&c.ID, &c.Code, &c.Name, &c.Phone, &c.WhatsApp, &c.Email, &c.TaxID,
			&c.PriceListID, &c.CreditLimit, &c.CreditDays, &c.CreditPolicy, &c.Balance, &c.LoyaltyPoints, &c.LoyaltyValue); err != nil {
			return nil, err
		}
		out[c.ID] = c
	}
	return out, rows.Err()
}
