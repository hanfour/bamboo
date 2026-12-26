-- +goose Up
-- +goose StatementBegin

-- Screens: a peer reports on heartbeat whether it currently shares
-- its desktop with the mesh (bamboo up --screen, with a desktop
-- session to share). The Web UI shows an "open screen" action for
-- such peers. Admin-visibility data only: the controller is not in
-- the path of a screen session and this column grants nothing; the
-- device itself decides who may connect.
ALTER TABLE peers ADD COLUMN screen_sharing BOOLEAN NOT NULL DEFAULT false;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

ALTER TABLE peers DROP COLUMN IF EXISTS screen_sharing;

-- +goose StatementEnd
