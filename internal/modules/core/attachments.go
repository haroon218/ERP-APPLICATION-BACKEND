package core

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/storage"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
)

// Attachments: files kept with any record of the active company (docs/04 core.attachments, docs/15
// "Uploads"). The bytes go to the file store under an application-generated key; the type is taken
// from the content (sniffed), never from the client; downloads always carry
// Content-Disposition: attachment.

const (
	// DefaultMaxUploadBytes is the upload limit when Service.MaxUploadBytes is not set (20 MiB).
	DefaultMaxUploadBytes = 20 << 20
	// AttachmentLinkTTL is how long a signed download link works.
	AttachmentLinkTTL = 5 * time.Minute

	maxAttachmentNote = 1000
	maxFileNameBytes  = 255
)

// Attachment is the metadata of one stored file.
type Attachment struct {
	ID            uuid.UUID  `json:"id"`
	Entity        string     `json:"entity"`
	EntityID      uuid.UUID  `json:"entity_id"`
	FileName      string     `json:"file_name"`
	ContentType   string     `json:"content_type"`
	SizeBytes     int64      `json:"size_bytes"`
	SHA256        string     `json:"sha256"`
	Note          *string    `json:"note,omitempty"`
	CreatedBy     *uuid.UUID `json:"created_by,omitempty"`
	CreatedByName *string    `json:"created_by_name,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`

	storageKey string
	companyID  uuid.UUID
}

// AttachmentLink is a signed URL that downloads one file without a bearer token, for a short time.
type AttachmentLink struct {
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expires_at"`
}

// AttachmentEntity says which permissions guard the files of one kind of record.
type AttachmentEntity struct {
	// View lists and downloads the files; Edit uploads them.
	View, Edit string
	// Exists, when set, reports whether the record exists in the active company.
	Exists func(ctx context.Context, tx pgx.Tx, companyID, id uuid.UUID) (bool, error)
}

var (
	attachEntMu sync.RWMutex
	attachEnts  = map[string]AttachmentEntity{}
	entityRe    = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$`)
)

// RegisterAttachmentEntity sets the permissions (and an optional existence check) for files attached
// to one kind of record, e.g. "sales.invoice". Kinds that are not registered still work when the
// catalog has "<entity>.view" and "<entity>.edit" (or "<entity>.create"): those guard view and upload.
func RegisterAttachmentEntity(entity string, e AttachmentEntity) {
	attachEntMu.Lock()
	attachEnts[entity] = e
	attachEntMu.Unlock()
}

func existsIn(query string) func(ctx context.Context, tx pgx.Tx, companyID, id uuid.UUID) (bool, error) {
	return func(ctx context.Context, tx pgx.Tx, companyID, id uuid.UUID) (bool, error) {
		var ok bool
		err := tx.QueryRow(ctx, query, id, companyID).Scan(&ok)
		return ok, err
	}
}

func init() {
	RegisterAttachmentEntity("core.company", AttachmentEntity{View: PermCompanyView, Edit: PermCompanyEdit,
		Exists: existsIn(`SELECT EXISTS (SELECT 1 FROM core.companies WHERE id = $1 AND id = $2 AND deleted_at IS NULL)`)})
	RegisterAttachmentEntity("core.branch", AttachmentEntity{View: PermBranchView, Edit: PermBranchEdit,
		Exists: existsIn(`SELECT EXISTS (SELECT 1 FROM core.branches WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL)`)})
	RegisterAttachmentEntity("core.warehouse", AttachmentEntity{View: PermWarehouseView, Edit: PermWarehouseEdit,
		Exists: existsIn(`SELECT EXISTS (SELECT 1 FROM core.warehouses WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL)`)})
}

func unknownEntity() error {
	e := apperr.Validation("unknown_entity", "Files cannot be attached to this kind of record.")
	e.Fields = map[string]string{"entity": "not a record type that takes attachments"}
	return e
}

// attachmentEntityFor resolves the permissions for an entity code.
func attachmentEntityFor(entity string) (AttachmentEntity, error) {
	if len(entity) > 100 || !entityRe.MatchString(entity) {
		return AttachmentEntity{}, unknownEntity()
	}
	attachEntMu.RLock()
	e, ok := attachEnts[entity]
	attachEntMu.RUnlock()
	if ok {
		return e, nil
	}
	view := entity + ".view"
	if !IsPermission(view) {
		return AttachmentEntity{}, unknownEntity()
	}
	for _, p := range []string{entity + ".edit", entity + ".create"} {
		if IsPermission(p) {
			return AttachmentEntity{View: view, Edit: p}, nil
		}
	}
	return AttachmentEntity{}, unknownEntity()
}

var (
	errFileTooLarge = &apperr.Error{Status: http.StatusRequestEntityTooLarge, Code: "file_too_large", Title: "File too large",
		Detail: "The file is larger than the upload limit."}
	errStorageUnavailable = &apperr.Error{Status: http.StatusServiceUnavailable, Code: "storage_unavailable", Title: "Storage unavailable",
		Detail: "File storage is not configured."}
	errFileMissing = &apperr.Error{Status: http.StatusGone, Code: "file_missing", Title: "File missing",
		Detail: "The file of this attachment is no longer in storage."}
)

func (s *Service) files() (storage.Store, error) {
	if s.Files == nil {
		return nil, errStorageUnavailable
	}
	return s.Files, nil
}

func (s *Service) maxUpload() int64 {
	if s.MaxUploadBytes > 0 {
		return s.MaxUploadBytes
	}
	return DefaultMaxUploadBytes
}

// checkAttachTarget checks the caller's permission on the record kind and, for uploads, that the
// record exists in the active company.
func (s *Service) checkAttachTarget(ctx context.Context, entity string, entityID uuid.UUID, write bool) (tenancy.Identity, error) {
	idn, ok := tenancy.From(ctx)
	if !ok {
		return idn, tenancy.ErrNoIdentity
	}
	if idn.CompanyID == uuid.Nil {
		return idn, apperr.Validation("company_required", "Send the active company in the X-Company-Id header.")
	}
	ent, err := attachmentEntityFor(entity)
	if err != nil {
		return idn, err
	}
	perm := ent.View
	if write {
		perm = ent.Edit
	}
	if err := auth.Check(ctx, perm); err != nil {
		return idn, err
	}
	if entityID == uuid.Nil {
		return idn, invalid(map[string]string{"entity_id": "required"})
	}
	if write && ent.Exists != nil {
		var found bool
		if err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
			var err error
			found, err = ent.Exists(ctx, tx, idn.CompanyID, entityID)
			return err
		}); err != nil {
			return idn, err
		}
		if !found {
			return idn, apperr.NotFound("record")
		}
	}
	return idn, nil
}

func validAttachmentNote(note string) error {
	if utf8.RuneCountInString(note) > maxAttachmentNote {
		return invalid(map[string]string{"note": fmt.Sprintf("at most %d characters", maxAttachmentNote)})
	}
	return nil
}

// storedBlob is a file written to storage but not yet recorded.
type storedBlob struct {
	id          uuid.UUID
	key         string
	size        int64
	sha256      string
	contentType string
	fileName    string
}

// capReader fails with errFileTooLarge once more than left bytes have been read.
type capReader struct {
	r    io.Reader
	left int64
}

func (c *capReader) Read(p []byte) (int, error) {
	if c.left < 0 {
		return 0, errFileTooLarge
	}
	if int64(len(p)) > c.left+1 {
		p = p[:c.left+1]
	}
	n, err := c.r.Read(p)
	c.left -= int64(n)
	if c.left < 0 {
		return n, errFileTooLarge
	}
	return n, err
}

// storeAttachmentBlob sniffs, limits, hashes and stores the body.
func (s *Service) storeAttachmentBlob(ctx context.Context, idn tenancy.Identity, fileName string, body io.Reader) (storedBlob, error) {
	store, err := s.files()
	if err != nil {
		return storedBlob{}, err
	}
	name := cleanFileName(fileName)
	br := bufio.NewReaderSize(body, 4096)
	head, err := br.Peek(512)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, bufio.ErrBufferFull) {
		return storedBlob{}, uploadReadError(err)
	}
	if len(head) == 0 {
		return storedBlob{}, invalid(map[string]string{"file": "the file is empty"})
	}
	ctype, ok := detectFileType(head, name)
	if !ok {
		return storedBlob{}, &apperr.Error{Status: http.StatusUnsupportedMediaType, Code: "unsupported_file_type", Title: "Unsupported file type",
			Detail: "Upload a PDF, an image (PNG, JPEG, GIF, WebP), a text or CSV file, or an Office document."}
	}
	b := storedBlob{id: ids.New(), contentType: ctype, fileName: name}
	now := time.Now().UTC()
	b.key = fmt.Sprintf("%s/%s/%04d/%02d/%s", idn.TenantID, idn.CompanyID, now.Year(), int(now.Month()), b.id)
	h := sha256.New()
	n, err := store.Put(ctx, b.key, &capReader{r: io.TeeReader(br, h), left: s.maxUpload()})
	if err != nil {
		_ = store.Delete(context.WithoutCancel(ctx), b.key)
		if errors.Is(err, errFileTooLarge) {
			return storedBlob{}, errFileTooLarge
		}
		return storedBlob{}, uploadReadError(err)
	}
	b.size, b.sha256 = n, hex.EncodeToString(h.Sum(nil))
	return b, nil
}

func uploadReadError(err error) error {
	var mbe *http.MaxBytesError
	switch {
	case errors.As(err, &mbe):
		return errFileTooLarge
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	}
	var ae *apperr.Error
	if errors.As(err, &ae) {
		return ae
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || strings.Contains(err.Error(), "multipart") {
		return &apperr.Error{Status: http.StatusBadRequest, Code: "bad_upload", Title: "Bad request", Detail: "The upload could not be read."}
	}
	return err
}

var (
	textTypes = map[string]string{".txt": "text/plain", ".csv": "text/csv", ".tsv": "text/tab-separated-values", ".md": "text/markdown", "": "text/plain"}
	zipTypes  = map[string]string{
		".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		".pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
		".ods":  "application/vnd.oasis.opendocument.spreadsheet",
		".odt":  "application/vnd.oasis.opendocument.text",
	}
	oleTypes = map[string]string{".xls": "application/vnd.ms-excel", ".doc": "application/msword"}
	oleMagic = []byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}
)

// detectFileType decides the stored content type from the first bytes and, for container formats
// that sniff alike (zip, OLE, plain text), the file extension. HTML, SVG, XML and scripts are refused.
func detectFileType(head []byte, name string) (string, bool) {
	ext := strings.ToLower(path.Ext(name))
	sniffed := http.DetectContentType(head)
	base, params, _ := strings.Cut(sniffed, ";")
	base = strings.TrimSpace(base)
	switch base {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "image/bmp", "application/pdf":
		return base, true
	case "text/plain":
		t, ok := textTypes[ext]
		if !ok {
			return "", false
		}
		if params = strings.TrimSpace(params); params != "" {
			t += "; " + params
		}
		return t, true
	case "application/zip":
		t, ok := zipTypes[ext]
		return t, ok
	case "application/octet-stream":
		if t, ok := oleTypes[ext]; ok && bytes.HasPrefix(head, oleMagic) {
			return t, true
		}
	}
	return "", false
}

// cleanFileName keeps the last path element, drops control characters and limits the length,
// keeping the extension.
func cleanFileName(name string) string {
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	name = strings.Map(func(r rune) rune {
		if r == utf8.RuneError || unicode.IsControl(r) {
			return -1
		}
		return r
	}, name)
	name = strings.Trim(strings.TrimSpace(name), ".")
	if name == "" {
		return "file"
	}
	if len(name) > maxFileNameBytes {
		ext := path.Ext(name)
		if len(ext) > 16 {
			ext = ""
		}
		stem := name[:len(name)-len(ext)]
		for len(stem)+len(ext) > maxFileNameBytes {
			_, size := utf8.DecodeLastRuneInString(stem)
			stem = stem[:len(stem)-size]
		}
		name = stem + ext
	}
	return name
}

func optUUID(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}

const attachmentCols = `a.id, a.entity, a.entity_id, a.file_name, a.content_type, a.size_bytes, a.sha256, a.note,
	a.created_by, u.full_name, a.created_at, a.storage_key, a.company_id
	FROM core.attachments a LEFT JOIN core.users u ON u.id = a.created_by`

func scanAttachment(row pgx.Row) (Attachment, error) {
	var a Attachment
	err := row.Scan(&a.ID, &a.Entity, &a.EntityID, &a.FileName, &a.ContentType, &a.SizeBytes, &a.SHA256, &a.Note,
		&a.CreatedBy, &a.CreatedByName, &a.CreatedAt, &a.storageKey, &a.companyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, apperr.NotFound("attachment")
	}
	return a, err
}

func getAttachmentTx(ctx context.Context, tx pgx.Tx, id, companyID uuid.UUID, lock bool) (Attachment, error) {
	q := `SELECT ` + attachmentCols + ` WHERE a.id = $1 AND a.company_id = $2 AND a.deleted_at IS NULL`
	if lock {
		q += ` FOR UPDATE OF a`
	}
	return scanAttachment(tx.QueryRow(ctx, q, id, companyID))
}

// insertAttachment records a stored file. On failure the file is removed from storage.
func (s *Service) insertAttachment(ctx context.Context, entity string, entityID uuid.UUID, note string, b storedBlob) (Attachment, error) {
	var out Attachment
	err := validAttachmentNote(note)
	if err == nil {
		err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
			idn, _ := tenancy.From(ctx)
			if _, err := tx.Exec(ctx, `
				INSERT INTO core.attachments (id, tenant_id, company_id, entity, entity_id, file_name, content_type,
					size_bytes, sha256, storage_key, note, created_by)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
				b.id, idn.TenantID, idn.CompanyID, entity, entityID, b.fileName, b.contentType,
				b.size, b.sha256, b.key, nz(note), optUUID(idn.UserID)); err != nil {
				return err
			}
			var err error
			if out, err = getAttachmentTx(ctx, tx, b.id, idn.CompanyID, false); err != nil {
				return err
			}
			return audit.Write(ctx, tx, "core.attachment", out.ID, audit.ActionCreate, nil, out)
		})
	}
	if err != nil {
		if store, ferr := s.files(); ferr == nil {
			_ = store.Delete(context.WithoutCancel(ctx), b.key)
		}
		return Attachment{}, err
	}
	return out, nil
}

// AttachmentUpload is a file to attach to a record of the active company.
type AttachmentUpload struct {
	Entity   string
	EntityID uuid.UUID
	FileName string
	Note     string
	Body     io.Reader
}

// UploadAttachment stores a file and attaches it to a record of the active company. Other modules
// use it to keep generated documents (PDFs, exports) with their record.
func (s *Service) UploadAttachment(ctx context.Context, in AttachmentUpload) (Attachment, error) {
	if err := validAttachmentNote(in.Note); err != nil {
		return Attachment{}, err
	}
	idn, err := s.checkAttachTarget(ctx, in.Entity, in.EntityID, true)
	if err != nil {
		return Attachment{}, err
	}
	b, err := s.storeAttachmentBlob(ctx, idn, in.FileName, in.Body)
	if err != nil {
		return Attachment{}, err
	}
	return s.insertAttachment(ctx, in.Entity, in.EntityID, in.Note, b)
}

// AttachmentFilter selects the files of one record, newest first. BeforeAt/BeforeID is the keyset cursor.
type AttachmentFilter struct {
	Entity   string
	EntityID uuid.UUID
	BeforeAt time.Time
	BeforeID uuid.UUID
	Limit    int
}

// ListAttachments returns the files of one record.
func (s *Service) ListAttachments(ctx context.Context, f AttachmentFilter) ([]Attachment, error) {
	idn, err := s.checkAttachTarget(ctx, f.Entity, f.EntityID, false)
	if err != nil {
		return nil, err
	}
	if f.Limit <= 0 {
		f.Limit = 50
	}
	var before *time.Time
	if !f.BeforeAt.IsZero() {
		before = &f.BeforeAt
	}
	out := []Attachment{}
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+attachmentCols+`
			WHERE a.company_id = $1 AND a.entity = $2 AND a.entity_id = $3 AND a.deleted_at IS NULL
			  AND ($4::timestamptz IS NULL OR (a.created_at, a.id) < ($4, $5))
			ORDER BY a.created_at DESC, a.id DESC
			LIMIT $6`, idn.CompanyID, f.Entity, f.EntityID, before, f.BeforeID, f.Limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			a, err := scanAttachment(rows)
			if err != nil {
				return err
			}
			out = append(out, a)
		}
		return rows.Err()
	})
	return out, err
}

// GetAttachment returns one attachment of the active company, if the caller may see its record kind.
func (s *Service) GetAttachment(ctx context.Context, id uuid.UUID) (Attachment, error) {
	idn, ok := tenancy.From(ctx)
	if !ok {
		return Attachment{}, tenancy.ErrNoIdentity
	}
	var a Attachment
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		a, err = getAttachmentTx(ctx, tx, id, idn.CompanyID, false)
		return err
	})
	if err != nil {
		return Attachment{}, err
	}
	ent, err := attachmentEntityFor(a.Entity)
	if err != nil {
		return Attachment{}, apperr.NotFound("attachment")
	}
	if err := auth.Check(ctx, ent.View); err != nil {
		return Attachment{}, err
	}
	return a, nil
}

func (s *Service) openBlob(ctx context.Context, a Attachment) (io.ReadCloser, error) {
	store, err := s.files()
	if err != nil {
		return nil, err
	}
	rc, err := store.Open(ctx, a.storageKey)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, errFileMissing
	}
	return rc, err
}

// OpenAttachment returns the metadata and the content of one attachment. The caller closes the reader.
func (s *Service) OpenAttachment(ctx context.Context, id uuid.UUID) (Attachment, io.ReadCloser, error) {
	a, err := s.GetAttachment(ctx, id)
	if err != nil {
		return a, nil, err
	}
	rc, err := s.openBlob(ctx, a)
	return a, rc, err
}

// DeleteAttachment removes an attachment: the row is soft-deleted (audit keeps it) and the file is
// removed from storage after the commit.
func (s *Service) DeleteAttachment(ctx context.Context, id uuid.UUID) error {
	if err := auth.Check(ctx, PermAttachmentDelete); err != nil {
		return err
	}
	idn, ok := tenancy.From(ctx)
	if !ok {
		return tenancy.ErrNoIdentity
	}
	var a Attachment
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		if a, err = getAttachmentTx(ctx, tx, id, idn.CompanyID, true); err != nil {
			return err
		}
		ent, err := attachmentEntityFor(a.Entity)
		if err == nil {
			err = auth.Check(ctx, ent.View)
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE core.attachments SET deleted_at = now(), deleted_by = $2 WHERE id = $1`,
			id, optUUID(idn.UserID)); err != nil {
			return err
		}
		return audit.Write(ctx, tx, "core.attachment", id, audit.ActionDelete, a, nil)
	})
	if err != nil {
		return err
	}
	if store, ferr := s.files(); ferr == nil {
		if derr := store.Delete(context.WithoutCancel(ctx), a.storageKey); derr != nil {
			slog.Default().Warn("attachment file not removed", "attachment_id", id, "err", derr)
		}
	}
	return nil
}

// ---------- signed links ----------

var b64 = base64.RawURLEncoding

const fileTokenPayload = 16 + 16 + 16 + 8 // tenant, company, attachment, expiry (unix seconds)

func (s *Service) linkKey() ([]byte, error) {
	if s.Auth == nil {
		return nil, errStorageUnavailable
	}
	return s.Auth.SubKey("files/v1"), nil
}

func signFileToken(key []byte, tenantID, companyID, attID uuid.UUID, exp time.Time) string {
	p := make([]byte, fileTokenPayload)
	copy(p[0:16], tenantID[:])
	copy(p[16:32], companyID[:])
	copy(p[32:48], attID[:])
	binary.BigEndian.PutUint64(p[48:], uint64(exp.Unix()))
	m := hmac.New(sha256.New, key)
	m.Write(p)
	return b64.EncodeToString(p) + "." + b64.EncodeToString(m.Sum(nil))
}

var errBadLink = &apperr.Error{Status: http.StatusNotFound, Code: "not_found", Title: "Not found", Detail: "This download link is not valid."}

func parseFileToken(key []byte, token string, now time.Time) (tenantID, companyID, attID uuid.UUID, err error) {
	ps, ss, ok := strings.Cut(token, ".")
	if !ok || len(token) > 200 {
		return tenantID, companyID, attID, errBadLink
	}
	p, err1 := b64.DecodeString(ps)
	sig, err2 := b64.DecodeString(ss)
	if err1 != nil || err2 != nil || len(p) != fileTokenPayload || len(sig) != sha256.Size {
		return tenantID, companyID, attID, errBadLink
	}
	m := hmac.New(sha256.New, key)
	m.Write(p)
	if !hmac.Equal(sig, m.Sum(nil)) {
		return tenantID, companyID, attID, errBadLink
	}
	if now.Unix() > int64(binary.BigEndian.Uint64(p[48:])) {
		return tenantID, companyID, attID, &apperr.Error{Status: http.StatusGone, Code: "link_expired", Title: "Link expired",
			Detail: "This download link has expired. Ask for a new one."}
	}
	copy(tenantID[:], p[0:16])
	copy(companyID[:], p[16:32])
	copy(attID[:], p[32:48])
	return tenantID, companyID, attID, nil
}

// AttachmentLinkFor returns a signed download link for an attachment the caller may see.
func (s *Service) AttachmentLinkFor(ctx context.Context, id uuid.UUID) (AttachmentLink, error) {
	a, err := s.GetAttachment(ctx, id)
	if err != nil {
		return AttachmentLink{}, err
	}
	key, err := s.linkKey()
	if err != nil {
		return AttachmentLink{}, err
	}
	idn, _ := tenancy.From(ctx)
	exp := time.Now().Add(AttachmentLinkTTL).Truncate(time.Second)
	return AttachmentLink{URL: "/api/v1/files/" + signFileToken(key, idn.TenantID, a.companyID, a.ID, exp), ExpiresAt: exp}, nil
}

// OpenAttachmentByLink opens the file named by a signed link. Links stop working when they expire,
// when the attachment is deleted, or when the tenant is suspended.
func (s *Service) OpenAttachmentByLink(ctx context.Context, token string) (Attachment, io.ReadCloser, error) {
	key, err := s.linkKey()
	if err != nil {
		return Attachment{}, nil, err
	}
	tenantID, companyID, attID, err := parseFileToken(key, token, time.Now())
	if err != nil {
		return Attachment{}, nil, err
	}
	ctx = tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: tenantID, CompanyID: companyID})
	var a Attachment
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var active bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM platform.tenants WHERE id = $1 AND status IN ('trial', 'active'))`,
			tenantID).Scan(&active); err != nil {
			return err
		}
		if !active {
			return errBadLink
		}
		var err error
		a, err = getAttachmentTx(ctx, tx, attID, companyID, false)
		return err
	})
	if err != nil {
		var ae *apperr.Error
		if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
			err = errBadLink
		}
		return Attachment{}, nil, err
	}
	rc, err := s.openBlob(ctx, a)
	return a, rc, err
}

// ---------- HTTP ----------

func (h *HTTP) mountAttachments(r chi.Router) {
	r.Route("/attachments", func(r chi.Router) {
		r.Use(auth.RequireCompany, requireSomeView)
		// View and upload permissions depend on the record kind (?entity=), checked by the service.
		r.Get("/", h.listAttachments)
		r.Post("/", h.uploadAttachment)
		r.Get("/{id}", h.getAttachment)
		r.Get("/{id}/content", h.downloadAttachment)
		r.Get("/{id}/link", h.attachmentLink)
		r.With(auth.Require(PermAttachmentDelete)).Delete("/{id}", h.deleteAttachment)
	})
}

// MountPublic registers routes that need no access token: signed file downloads.
func (h *HTTP) MountPublic(r chi.Router) {
	r.With(auth.Public).Get("/files/{token}", h.downloadByLink) // the signed token is the credential
}

// requireSomeView refuses a caller who can view no kind of record at all before the record kind is
// known (deny by default); the service then checks the kind's own permission.
func requireSomeView(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := tenancy.From(r.Context())
		if !ok {
			httpx.Error(w, r, tenancy.ErrNoIdentity)
			return
		}
		if id.Permissions != nil && !id.Permissions[PermAll] {
			for p, on := range id.Permissions {
				if on && strings.HasSuffix(p, ".view") {
					next.ServeHTTP(w, r)
					return
				}
			}
			httpx.Error(w, r, apperr.Forbidden("forbidden", "You do not have permission to see attachments."))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func attachmentTarget(r *http.Request) (string, uuid.UUID, error) {
	q := r.URL.Query()
	entity := q.Get("entity")
	if entity == "" {
		return "", uuid.Nil, invalid(map[string]string{"entity": "required"})
	}
	id, err := uuid.Parse(q.Get("entity_id"))
	if err != nil {
		return "", uuid.Nil, invalid(map[string]string{"entity_id": "must be a UUID"})
	}
	return entity, id, nil
}

type attachmentCursor struct {
	At time.Time `json:"at"`
	ID uuid.UUID `json:"id"`
}

func (h *HTTP) listAttachments(w http.ResponseWriter, r *http.Request) {
	entity, entityID, err := attachmentTarget(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	limit, err := httpx.Limit(r, 50, 200)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	f := AttachmentFilter{Entity: entity, EntityID: entityID, Limit: limit + 1}
	var cur attachmentCursor
	ok, err := httpx.DecodeCursor(r, &cur)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if ok {
		f.BeforeAt, f.BeforeID = cur.At, cur.ID
	}
	items, err := h.Svc.ListAttachments(r.Context(), f)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	page := httpx.Page[Attachment]{Items: items}
	if len(items) > limit {
		page.Items = items[:limit]
		last := page.Items[limit-1]
		page.NextCursor = httpx.EncodeCursor(attachmentCursor{At: last.CreatedAt, ID: last.ID})
	}
	httpx.JSON(w, http.StatusOK, page)
}

// uploadAttachment takes multipart/form-data with a "file" part and an optional "note" part. The
// record is named in the query (?entity=…&entity_id=…) so permissions are checked before the body
// is read. The file is streamed to storage, never held in memory.
func (h *HTTP) uploadAttachment(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	entity, entityID, err := attachmentTarget(r)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	idn, err := h.Svc.checkAttachTarget(ctx, entity, entityID, true)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "multipart/form-data" {
		httpx.Error(w, r, &apperr.Error{Status: http.StatusUnsupportedMediaType, Code: "multipart_required", Title: "Unsupported media type",
			Detail: "Send the file as multipart/form-data in a part named \"file\"."})
		return
	}
	// The server's read timeout is sized for JSON; a large file on a slow line needs longer.
	extendDeadlines(w, 10*time.Minute)
	r.Body = http.MaxBytesReader(w, r.Body, h.Svc.maxUpload()+1<<20)
	mr, err := r.MultipartReader()
	if err != nil {
		httpx.Error(w, r, uploadReadError(err))
		return
	}
	var blob *storedBlob
	discard := func() {
		if blob != nil {
			if store, ferr := h.Svc.files(); ferr == nil {
				_ = store.Delete(context.WithoutCancel(ctx), blob.key)
			}
		}
	}
	var note string
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			discard()
			httpx.Error(w, r, uploadReadError(err))
			return
		}
		switch part.FormName() {
		case "file":
			if blob != nil {
				_ = part.Close()
				discard()
				httpx.Error(w, r, invalid(map[string]string{"file": "send one file per request"}))
				return
			}
			b, err := h.Svc.storeAttachmentBlob(ctx, idn, part.FileName(), part)
			if err != nil {
				_ = part.Close()
				httpx.Error(w, r, err)
				return
			}
			blob = &b
		case "note":
			v, err := io.ReadAll(io.LimitReader(part, 4*maxAttachmentNote+1))
			if err != nil {
				_ = part.Close()
				discard()
				httpx.Error(w, r, uploadReadError(err))
				return
			}
			note = strings.TrimSpace(string(v))
		default:
			_, _ = io.Copy(io.Discard, io.LimitReader(part, 64<<10))
		}
		_ = part.Close()
	}
	if blob == nil {
		httpx.Error(w, r, invalid(map[string]string{"file": "required"}))
		return
	}
	a, err := h.Svc.insertAttachment(ctx, entity, entityID, note, *blob)
	respond(w, r, http.StatusCreated, a, err)
}

func (h *HTTP) getAttachment(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	a, err := h.Svc.GetAttachment(r.Context(), id)
	respond(w, r, http.StatusOK, a, err)
}

func (h *HTTP) attachmentLink(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	l, err := h.Svc.AttachmentLinkFor(r.Context(), id)
	if err == nil {
		w.Header().Set("Cache-Control", "no-store")
	}
	respond(w, r, http.StatusOK, l, err)
}

func (h *HTTP) deleteAttachment(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	respond(w, r, http.StatusNoContent, nil, h.Svc.DeleteAttachment(r.Context(), id))
}

func (h *HTTP) downloadAttachment(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	a, rc, err := h.Svc.OpenAttachment(r.Context(), id)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	defer rc.Close()
	sendAttachment(w, a, rc)
}

func (h *HTTP) downloadByLink(w http.ResponseWriter, r *http.Request) {
	a, rc, err := h.Svc.OpenAttachmentByLink(r.Context(), chi.URLParam(r, "token"))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	defer rc.Close()
	sendAttachment(w, a, rc)
}

// extendDeadlines gives a file transfer more time than the server-wide timeouts. Writers that do not
// support deadlines (some middleware wrappers) keep the server defaults.
func extendDeadlines(w http.ResponseWriter, d time.Duration) {
	rc := http.NewResponseController(w)
	until := time.Now().Add(d)
	_ = rc.SetReadDeadline(until)
	_ = rc.SetWriteDeadline(until)
}

// sendAttachment streams a file as a download. The browser must not render it in the app's origin:
// Content-Disposition: attachment, nosniff, and a sandboxing CSP.
func sendAttachment(w http.ResponseWriter, a Attachment, body io.Reader) {
	extendDeadlines(w, 10*time.Minute)
	hdr := w.Header()
	hdr.Set("Content-Type", a.ContentType)
	hdr.Set("Content-Length", strconv.FormatInt(a.SizeBytes, 10))
	disp := mime.FormatMediaType("attachment", map[string]string{"filename": a.FileName})
	if disp == "" {
		disp = "attachment"
	}
	hdr.Set("Content-Disposition", disp)
	hdr.Set("X-Content-Type-Options", "nosniff")
	hdr.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	hdr.Set("Cache-Control", "private, no-store")
	hdr.Set("ETag", `"`+a.SHA256+`"`)
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, body)
}
