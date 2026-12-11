package httpx

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

// IdempotencyTTL is how long a key and its stored response are kept.
const IdempotencyTTL = 24 * time.Hour

// inProgressTakeover is how long an unfinished key blocks retries before it is considered abandoned
// (the first request crashed before it could store a response).
const inProgressTakeover = 60 * time.Second

type recorder struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (r *recorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	r.body.Write(b)
	return r.ResponseWriter.Write(b)
}

// Idempotency makes POST requests that carry an Idempotency-Key header safe to retry.
// It must run after authentication because keys are scoped to the tenant.
//
//   - first request: the key is reserved, the handler runs, the response is stored;
//   - same key, same request: the stored response is replayed with "Idempotent-Replay: true";
//   - same key, different request: 422 idempotency_key_reused;
//   - same key while the first request is still running: 409 request_in_progress.
//
// Responses with status 5xx are not stored, so the client can retry them.
//
// File uploads (multipart/form-data) pass through without idempotency: their bodies are larger than
// MaxBodyBytes and are streamed to storage, not buffered.
func Idempotency(pool *pgxpool.Pool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := r.Header.Get("Idempotency-Key")
			if r.Method != http.MethodPost || key == "" ||
				strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "multipart/form-data") {
				next.ServeHTTP(w, r)
				return
			}
			if len(key) > 200 {
				Error(w, r, apperr.Validation("invalid_idempotency_key", "Idempotency-Key must be at most 200 characters."))
				return
			}
			if _, ok := tenancy.From(r.Context()); !ok {
				Error(w, r, tenancy.ErrNoIdentity)
				return
			}
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBodyBytes))
			if err != nil {
				Error(w, r, err)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			sum := sha256.New()
			sum.Write([]byte(r.Method + " " + r.URL.Path + "\n"))
			sum.Write(body)
			hash := hex.EncodeToString(sum.Sum(nil))

			stored, err := reserveKey(r.Context(), pool, key, hash)
			if err != nil {
				Error(w, r, err)
				return
			}
			if stored != nil {
				w.Header().Set("Idempotent-Replay", "true")
				if stored.contentType != "" {
					w.Header().Set("Content-Type", stored.contentType)
				}
				w.WriteHeader(stored.status)
				_, _ = w.Write(stored.body)
				return
			}

			rec := &recorder{ResponseWriter: w}
			finished := false
			defer func() {
				if !finished { // the handler panicked: free the key so the client can retry
					_ = releaseKey(context.WithoutCancel(r.Context()), pool, key)
				}
			}()
			next.ServeHTTP(rec, r)
			finished = true
			if rec.status == 0 {
				rec.status = http.StatusOK
			}
			ctx := context.WithoutCancel(r.Context())
			if rec.status >= 500 {
				_ = releaseKey(ctx, pool, key)
				return
			}
			_ = storeResponse(ctx, pool, key, rec.status, w.Header().Get("Content-Type"), rec.body.Bytes())
		})
	}
}

type storedResponse struct {
	status      int
	contentType string
	body        []byte
}

// envelope is how a response is kept in the jsonb column: the body as text, so a replay is byte
// for byte what the first response was.
type envelope struct {
	ContentType string `json:"ct"`
	Body        string `json:"body"`
}

// reserveKey returns a stored response to replay, or nil when the caller should run the handler.
func reserveKey(ctx context.Context, pool *pgxpool.Pool, key, hash string) (*storedResponse, error) {
	var out *storedResponse
	err := tenancy.WithTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		if _, err := tx.Exec(ctx, `DELETE FROM core.idempotency_keys WHERE key = $1 AND expires_at < now()`, key); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO core.idempotency_keys (tenant_id, key, request_hash, expires_at)
			VALUES ($1, $2, $3, now() + $4 * interval '1 second')
			ON CONFLICT (tenant_id, key) DO NOTHING`,
			id.TenantID, key, hash, int(IdempotencyTTL.Seconds()))
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 1 {
			return nil
		}
		var gotHash string
		var status *int
		var body []byte
		var ageSec float64
		if err := tx.QueryRow(ctx, `
			SELECT request_hash, response_status, response_body, extract(epoch FROM now() - created_at)::float8
			FROM core.idempotency_keys WHERE key = $1 FOR UPDATE`, key).Scan(&gotHash, &status, &body, &ageSec); err != nil {
			return err
		}
		if gotHash != hash {
			return apperr.Validation("idempotency_key_reused", "This Idempotency-Key was already used for a different request. Use a new key.")
		}
		if status == nil {
			if ageSec > inProgressTakeover.Seconds() {
				_, err := tx.Exec(ctx, `UPDATE core.idempotency_keys SET created_at = now() WHERE key = $1`, key)
				return err
			}
			return apperr.Conflict("request_in_progress", "The first request with this Idempotency-Key is still being processed. Retry shortly.")
		}
		var env envelope
		if len(body) > 0 {
			if err := json.Unmarshal(body, &env); err != nil {
				return err
			}
		}
		out = &storedResponse{status: *status, contentType: env.ContentType, body: []byte(env.Body)}
		return nil
	})
	return out, err
}

func storeResponse(ctx context.Context, pool *pgxpool.Pool, key string, status int, contentType string, body []byte) error {
	stored, err := json.Marshal(envelope{ContentType: contentType, Body: string(body)})
	if err != nil {
		return err
	}
	return tenancy.WithTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE core.idempotency_keys SET response_status = $2, response_body = $3::jsonb WHERE key = $1`, key, status, string(stored))
		return err
	})
}

func releaseKey(ctx context.Context, pool *pgxpool.Pool, key string) error {
	return tenancy.WithTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM core.idempotency_keys WHERE key = $1 AND response_status IS NULL`, key)
		return err
	})
}
