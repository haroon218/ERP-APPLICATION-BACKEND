package notify

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

// The inbox of the signed-in user in the active company: their personal notifications (rows with
// their user_id, from rules) and the company-wide ones (rows without a user, from jobs such as the
// reorder suggestions). A company-wide row is marked read per user in core.notification_reads.

// Notification is one inbox entry.
type Notification struct {
	ID        uuid.UUID  `json:"id"`
	Kind      string     `json:"kind"`
	Title     string     `json:"title"`
	Body      *string    `json:"body"`
	Entity    *string    `json:"entity"`
	EntityID  *uuid.UUID `json:"entity_id"`
	Personal  bool       `json:"personal"`
	ReadAt    *time.Time `json:"read_at"`
	CreatedAt time.Time  `json:"created_at"`
}

type timeCursor struct {
	At time.Time `json:"t"`
	ID uuid.UUID `json:"i"`
}

func inboxUser(ctx context.Context) (tenancy.Identity, error) {
	who, err := activeCompany(ctx)
	if err != nil {
		return who, err
	}
	if who.UserID == uuid.Nil {
		return who, apperr.Validation("user_required", "The inbox belongs to a signed-in user.")
	}
	return who, nil
}

// inboxSQL selects the visible rows ($1 user, $2 company) with the read time of this user.
const inboxSQL = `
	SELECT n.id, n.kind, n.title, n.body, n.entity, n.entity_id, n.user_id IS NOT NULL AS personal,
	       CASE WHEN n.user_id IS NULL THEN r.read_at ELSE n.read_at END AS read_at, n.created_at
	FROM core.notifications n
	LEFT JOIN core.notification_reads r ON n.user_id IS NULL AND r.notification_id = n.id AND r.user_id = $1
	WHERE ((n.user_id = $1 AND (n.company_id IS NULL OR n.company_id = $2)) OR (n.user_id IS NULL AND n.company_id = $2))`

// Inbox lists the caller's notifications, newest first (unread only with unreadOnly).
func (s *Service) Inbox(ctx context.Context, unreadOnly bool, pg PageReq) (Page[Notification], error) {
	var out Page[Notification]
	who, err := inboxUser(ctx)
	if err != nil {
		return out, err
	}
	var cur timeCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return out, err
	}
	limit := pg.limit()
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT x.id, x.kind, x.title, x.body, x.entity, x.entity_id, x.personal, x.read_at, x.created_at FROM (`+inboxSQL+`) x
			WHERE (NOT $3 OR x.read_at IS NULL) AND (NOT $4 OR (x.created_at, x.id) < ($5, $6))
			ORDER BY x.created_at DESC, x.id DESC LIMIT $7`, who.UserID, who.CompanyID, unreadOnly, after, cur.At, cur.ID, limit+1)
		if err != nil {
			return err
		}
		out.Items, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Notification, error) {
			var n Notification
			err := r.Scan(&n.ID, &n.Kind, &n.Title, &n.Body, &n.Entity, &n.EntityID, &n.Personal, &n.ReadAt, &n.CreatedAt)
			return n, err
		})
		return err
	})
	if err != nil {
		return out, err
	}
	out.Items, out.NextCursor = paginate(out.Items, limit, func(x Notification) any { return timeCursor{x.CreatedAt, x.ID} })
	return out, nil
}

// maxUnreadCount caps the unread counter (the bell shows "99+").
const maxUnreadCount = 100

// UnreadCount counts the caller's unread notifications, up to maxUnreadCount.
func (s *Service) UnreadCount(ctx context.Context) (int, error) {
	who, err := inboxUser(ctx)
	if err != nil {
		return 0, err
	}
	var n int
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM (`+inboxSQL+`) x WHERE x.read_at IS NULL LIMIT $3) y`,
			who.UserID, who.CompanyID, maxUnreadCount).Scan(&n)
	})
	return n, err
}

// MarkRead marks one visible notification read for the caller.
func (s *Service) MarkRead(ctx context.Context, id uuid.UUID) error {
	who, err := inboxUser(ctx)
	if err != nil {
		return err
	}
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var personal bool
		err := tx.QueryRow(ctx, `SELECT x.personal FROM (SELECT n.id, n.user_id IS NOT NULL AS personal FROM core.notifications n
			WHERE n.id = $3 AND ((n.user_id = $1 AND (n.company_id IS NULL OR n.company_id = $2)) OR (n.user_id IS NULL AND n.company_id = $2))) x`,
			who.UserID, who.CompanyID, id).Scan(&personal)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("The notification")
		}
		if err != nil {
			return err
		}
		if personal {
			_, err = tx.Exec(ctx, `UPDATE core.notifications SET read_at = now() WHERE id = $1 AND read_at IS NULL`, id)
		} else {
			_, err = tx.Exec(ctx, `INSERT INTO core.notification_reads (tenant_id, notification_id, user_id) VALUES ($1, $2, $3)
				ON CONFLICT DO NOTHING`, who.TenantID, id, who.UserID)
		}
		return err
	})
}

// MarkAllRead marks every visible notification read for the caller and returns how many changed.
func (s *Service) MarkAllRead(ctx context.Context) (int64, error) {
	who, err := inboxUser(ctx)
	if err != nil {
		return 0, err
	}
	var n int64
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE core.notifications SET read_at = now()
			WHERE user_id = $1 AND (company_id IS NULL OR company_id = $2) AND read_at IS NULL`, who.UserID, who.CompanyID)
		if err != nil {
			return err
		}
		n = tag.RowsAffected()
		tag, err = tx.Exec(ctx, `
			INSERT INTO core.notification_reads (tenant_id, notification_id, user_id)
			SELECT $3, n.id, $1 FROM core.notifications n
			WHERE n.user_id IS NULL AND n.company_id = $2
			  AND NOT EXISTS (SELECT 1 FROM core.notification_reads r WHERE r.notification_id = n.id AND r.user_id = $1)
			ON CONFLICT DO NOTHING`, who.UserID, who.CompanyID, who.TenantID)
		if err != nil {
			return err
		}
		n += tag.RowsAffected()
		return nil
	})
	return n, err
}
