package inventory

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
)

// CustomFieldDef describes one custom field of an entity ("item", "party", ...).
// The values live in the entity's custom jsonb column under Key.
type CustomFieldDef struct {
	ID         uuid.UUID  `json:"id"`
	CompanyID  *uuid.UUID `json:"company_id"`
	Entity     string     `json:"entity"`
	Key        string     `json:"key"`
	Label      string     `json:"label"`
	DataType   string     `json:"data_type"` // text, number, date, dropdown, file
	Options    []string   `json:"options"`
	Required   bool       `json:"required"`
	ShowInList bool       `json:"show_in_list"`
	SortOrder  int        `json:"sort_order"`
}

// SaveCustomField creates a custom field, or changes the one with the same entity and key.
// The data type of an existing field cannot change (stored values would stop validating).
func (s *Service) SaveCustomField(ctx context.Context, d CustomFieldDef) (CustomFieldDef, error) {
	d.Entity, d.Key = strings.ToLower(strings.TrimSpace(d.Entity)), strings.ToLower(strings.TrimSpace(d.Key))
	if d.Entity == "" || d.Key == "" || strings.ContainsAny(d.Key, " .\"'") {
		return d, apperr.Validation("bad_key", "entity and key are required; the key cannot contain spaces, dots or quotes")
	}
	if d.Label == "" {
		d.Label = d.Key
	}
	switch d.DataType {
	case "text", "number", "date", "file":
	case "dropdown":
		if len(d.Options) == 0 {
			return d, apperr.Validation("options_required", "a dropdown field needs at least one option")
		}
	default:
		return d, apperr.Validation("bad_data_type", "data type must be text, number, date, dropdown or file")
	}
	if d.Options == nil {
		d.Options = []string{}
	}
	opts, _ := json.Marshal(d.Options)
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		var oldType string
		err := tx.QueryRow(ctx, `SELECT data_type FROM core.custom_field_defs WHERE entity = $1 AND key = $2`, d.Entity, d.Key).Scan(&oldType)
		if err == nil && oldType != d.DataType {
			return apperr.Conflict("type_locked", "the data type of field %s cannot change from %s to %s", d.Key, oldType, d.DataType)
		}
		if err != nil && err != pgx.ErrNoRows {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO core.custom_field_defs (id, tenant_id, company_id, entity, key, label, data_type, options, required, show_in_list, sort_order)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
			ON CONFLICT (tenant_id, entity, key) DO UPDATE SET label = EXCLUDED.label, options = EXCLUDED.options, required = EXCLUDED.required,
				show_in_list = EXCLUDED.show_in_list, sort_order = EXCLUDED.sort_order
			RETURNING id`,
			ids.New(), id.TenantID, d.CompanyID, d.Entity, d.Key, d.Label, d.DataType, opts, d.Required, d.ShowInList, d.SortOrder).Scan(&d.ID); err != nil {
			return err
		}
		return trail(ctx, tx, "core.custom_field", d.ID, audit.ActionUpdate, nil, d, "", nil)
	})
	return d, err
}

// LoadCustomFields returns the field definitions of an entity in display order.
func LoadCustomFields(ctx context.Context, tx pgx.Tx, entity string) ([]CustomFieldDef, error) {
	rows, err := tx.Query(ctx, `
		SELECT id, company_id, entity, key, label, data_type, options, required, show_in_list, sort_order
		FROM core.custom_field_defs WHERE entity = $1 ORDER BY sort_order, key`, entity)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CustomFieldDef
	for rows.Next() {
		var d CustomFieldDef
		var opts []byte
		if err := rows.Scan(&d.ID, &d.CompanyID, &d.Entity, &d.Key, &d.Label, &d.DataType, &opts, &d.Required, &d.ShowInList, &d.SortOrder); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(opts, &d.Options)
		out = append(out, d)
	}
	return out, rows.Err()
}

// ListCustomFields lists the custom fields of an entity.
func (s *Service) ListCustomFields(ctx context.Context, entity string) ([]CustomFieldDef, error) {
	var out []CustomFieldDef
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = LoadCustomFields(ctx, tx, entity)
		return err
	})
	return out, err
}

// DeleteCustomField removes a field definition. Values already stored stay in the records but are no longer shown.
func (s *Service) DeleteCustomField(ctx context.Context, fieldID uuid.UUID) error {
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM core.custom_field_defs WHERE id = $1`, fieldID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return apperr.NotFound("custom field")
		}
		return trail(ctx, tx, "core.custom_field", fieldID, audit.ActionDelete, nil, nil, "", nil)
	})
}

// ValidateCustom checks a record's custom values against the definitions of its entity:
// unknown keys are refused, required fields must be present, and each value must fit its data type.
// All problems are reported at once, per field.
func ValidateCustom(ctx context.Context, tx pgx.Tx, entity string, values map[string]any) error {
	defs, err := LoadCustomFields(ctx, tx, entity)
	if err != nil {
		return err
	}
	return CheckCustom(defs, values)
}

// CheckCustom is the pure part of ValidateCustom.
func CheckCustom(defs []CustomFieldDef, values map[string]any) error {
	fields := map[string]string{}
	known := map[string]bool{}
	for _, d := range defs {
		known[d.Key] = true
		v, present := values[d.Key]
		if !present || v == nil || v == "" {
			if d.Required {
				fields[d.Key] = d.Label + " is required"
			}
			continue
		}
		switch d.DataType {
		case "text", "file":
			if _, ok := v.(string); !ok {
				fields[d.Key] = d.Label + " must be text"
			}
		case "number":
			switch n := v.(type) {
			case float64, int, int64, json.Number:
			case string:
				if _, err := parseDec(n); err != nil {
					fields[d.Key] = d.Label + " must be a number"
				}
			default:
				fields[d.Key] = d.Label + " must be a number"
			}
		case "date":
			str, ok := v.(string)
			if _, err := time.Parse("2006-01-02", str); !ok || err != nil {
				fields[d.Key] = d.Label + " must be a date (YYYY-MM-DD)"
			}
		case "dropdown":
			str, ok := v.(string)
			found := false
			for _, o := range d.Options {
				found = found || o == str
			}
			if !ok || !found {
				fields[d.Key] = fmt.Sprintf("%s must be one of: %s", d.Label, strings.Join(d.Options, ", "))
			}
		}
	}
	for k := range values {
		if !known[k] {
			fields[k] = "unknown custom field"
		}
	}
	if len(fields) == 0 {
		return nil
	}
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	e := apperr.Validation("custom_fields_invalid", "custom fields are not valid: %s", strings.Join(keys, ", "))
	e.Fields = fields
	return e
}
