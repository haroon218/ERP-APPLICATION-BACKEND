package inventory

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/shared/dec"
)

// WarningNegativeStock is the code of the warning a move gives when the company's negative-stock
// policy is "warn" and the move takes a balance below zero. With "block" the move fails instead,
// with "allow" it passes silently.
const WarningNegativeStock = "negative_stock"

// EventStockNegative is emitted (outbox) for every move that takes a balance below zero under the
// "warn" policy, so a store manager can be told even when nobody saw the warning on screen.
const EventStockNegative = "inventory.stock.negative"

// Warning is something a posting allowed but the user should know about.
type Warning struct {
	Code        string      `json:"code"`
	Message     string      `json:"message"`
	ItemID      uuid.UUID   `json:"item_id"`
	ItemName    string      `json:"item_name"`
	WarehouseID uuid.UUID   `json:"warehouse_id"`
	LotID       uuid.UUID   `json:"lot_id"`
	State       string      `json:"state"`
	Before      dec.Decimal `json:"balance_before"`
	After       dec.Decimal `json:"balance_after"`
}

// Warnings collects the warnings of one request or command. It is safe for concurrent use.
type Warnings struct {
	mu   sync.Mutex
	list []Warning
}

// Add records warnings.
func (w *Warnings) Add(ws ...Warning) {
	if w == nil || len(ws) == 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.list = append(w.list, ws...)
}

// List returns a copy of the warnings collected so far.
func (w *Warnings) List() []Warning {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]Warning(nil), w.list...)
}

type warningsKey struct{}

// WithWarnings returns a context whose postings record their warnings in the returned collector.
// When ctx already carries a collector it is reused, so nested commands share one list.
//
//	ctx, ws := inventory.WithWarnings(ctx)
//	res, err := svc.CreateSale(ctx, in)
//	... ws.List() ...
func WithWarnings(ctx context.Context) (context.Context, *Warnings) {
	if w := WarningsFrom(ctx); w != nil {
		return ctx, w
	}
	w := &Warnings{}
	return context.WithValue(ctx, warningsKey{}, w), w
}

// WarningsFrom returns the collector of ctx, or nil.
func WarningsFrom(ctx context.Context) *Warnings {
	w, _ := ctx.Value(warningsKey{}).(*Warnings)
	return w
}

// warnNegative builds the warning for a move that takes a balance from before to below zero under
// the "warn" policy, records it in the context's collector (if any) and emits EventStockNegative
// in the posting's transaction.
func warnNegative(ctx context.Context, tx pgx.Tx, it Item, m Move, before dec.Decimal) (*Warning, error) {
	after := before.Add(m.Qty)
	where := ""
	if m.State != "" && m.State != StateAvailable {
		where = " (" + m.State + ")"
	}
	w := Warning{
		Code: WarningNegativeStock,
		Message: fmt.Sprintf("%s%s: stock goes below zero, %s %s in stock, %s taken, %s left",
			it.Name, where, before.String(), it.BaseUomCode, m.Qty.Neg().String(), after.String()),
		ItemID: it.ID, ItemName: it.Name, WarehouseID: m.WarehouseID, LotID: m.LotID, State: m.State, Before: before, After: after,
	}
	WarningsFrom(ctx).Add(w)
	payload := map[string]any{"warning": w, "move_type": m.MoveType, "source_type": m.SourceType, "source_id": m.SourceID, "date": m.Date}
	if err := events.Emit(ctx, tx, EventStockNegative, "inventory.item", it.ID, payload); err != nil {
		return nil, err
	}
	return &w, nil
}

// WarningsHeader is the response header that carries the warnings of a successful request: a
// JSON array of Warning, with non-ASCII characters escaped.
const WarningsHeader = "X-Stock-Warnings"

// WarningsMiddleware gives every request a warnings collector and, when the request succeeds
// (status below 400) with warnings, sends them in the X-Stock-Warnings header. Mount it once on
// the API router, after authentication; documents posted by any module (sales, POS, manufacturing,
// stock adjustments …) then report negative stock under the "warn" policy without each handler
// having to. Browsers outside the API's origin need the header in Access-Control-Expose-Headers.
func WarningsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, ws := WithWarnings(r.Context())
		next.ServeHTTP(&warningWriter{ResponseWriter: w, ws: ws}, r.WithContext(ctx))
	})
}

type warningWriter struct {
	http.ResponseWriter
	ws    *Warnings
	wrote bool
}

func (w *warningWriter) WriteHeader(code int) {
	if !w.wrote {
		w.wrote = true
		if code < 400 {
			if v := EncodeWarnings(w.ws.List()); v != "" {
				w.Header().Set(WarningsHeader, v)
			}
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *warningWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

// Flush passes through to the underlying writer, for streamed responses.
func (w *warningWriter) Flush() {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *warningWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// EncodeWarnings renders warnings for the X-Stock-Warnings header: a JSON array with every
// non-ASCII character escaped (header values are ASCII). Empty when there are none.
func EncodeWarnings(ws []Warning) string {
	if len(ws) == 0 {
		return ""
	}
	b, err := json.Marshal(ws)
	if err != nil {
		return ""
	}
	out := make([]byte, 0, len(b))
	for _, r := range string(b) {
		switch {
		case r < 0x20 || r == 0x7f:
			out = append(out, fmt.Sprintf(`\u%04x`, r)...)
		case r < 0x80:
			out = append(out, byte(r))
		case r <= 0xffff:
			out = append(out, fmt.Sprintf(`\u%04x`, r)...)
		default:
			// Outside the basic plane JSON needs a surrogate pair.
			r -= 0x10000
			out = append(out, fmt.Sprintf(`\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff))...)
		}
	}
	return string(out)
}
