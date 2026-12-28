-- +goose Up

CREATE TABLE note(
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  body text NOT NULL
);

GRANT SELECT, INSERT ON note TO app_server;
