-- +goose Up
-- Requests for a unique River job, such as the key sweep or a destination's re-mint, that work
-- asked to run now. River deduplicates a job asked for while the same job is running into that
-- job, so a request that commits after its last read would otherwise wait for the next periodic
-- pass. A job takes the requests for its kind and subject as it starts, and completes in a
-- transaction that asks for itself again if any came in since. subject names what one job of a
-- kind is for, such as a destination, or is '' for a kind that runs as one. See
-- internal/execution/job_requests.go.
--
-- Additive: the previous release neither reads nor writes it. While it still runs jobs, a request
-- deduplicated into one of its finishing jobs waits for the next pass, as before.
CREATE TABLE job_requests (
 id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 kind text NOT NULL CHECK(length(kind) BETWEEN 1 AND 128),
 subject text NOT NULL CHECK(length(subject) <= 128),
 requested_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX job_requests_kind ON job_requests (kind, subject);

INSERT INTO schema_additive_migrations (version) VALUES (80);

-- +goose Down
DELETE FROM schema_additive_migrations WHERE version = 80;
DROP TABLE job_requests;
