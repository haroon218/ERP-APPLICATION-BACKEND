-- +goose Up
-- POS round 3: a return taken by a cashier without pos.return.create names the supervisor who
-- approved it and the override token that was consumed (docs/15 "POS PIN override").
ALTER TABLE pos.shift_returns
  ADD COLUMN approved_by uuid,
  ADD COLUMN override_id uuid;

SELECT core.grant_app();

-- +goose Down
ALTER TABLE pos.shift_returns DROP COLUMN IF EXISTS override_id, DROP COLUMN IF EXISTS approved_by;
