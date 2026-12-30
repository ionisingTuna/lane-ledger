# Lane Ledger

A Go and PostgreSQL booking API inspired by [Axe Lane Command Center](https://github.com/ionisingTuna/axe-lane-command-center).
Two staff members can try for the same lane at the same time. PostgreSQL stores
one booking and the other request gets `409 Conflict`.

## Video walkthrough

See the real booking race in this 2:21 walkthrough: run the demo locally, follow two concurrent requests, and see how PostgreSQL prevents an overlap.

https://github.com/user-attachments/assets/f8113a5b-7246-4283-a0a9-1799d1552861

[Open the video directly](https://github.com/user-attachments/assets/f8113a5b-7246-4283-a0a9-1799d1552861) if the inline player does not load.

## What this proves

![Lane Ledger demo output](docs/screenshot.png)

Backend correctness under concurrency: PostgreSQL exclusion constraints stop double bookings without a check-then-insert race.

## Run the demo

With Docker and Docker Compose v2:

```sh
docker compose up --build --wait
docker compose exec api /usr/local/bin/lane-ledger demo
```

The demo sends both requests together against seeded Lane 1, reports the two
responses, then releases the winning booking. Either staff member can win:

```text
Staff A: HTTP 201 Created (booking 1)
Staff B: HTTP 409 Conflict (lane_conflict)
PASS: one booking was stored. The demo booked and released that slot.
```

The API is available at `http://127.0.0.1:8080`. Use `docker compose down` to stop
it or `docker compose down -v` to clear the local demo data. The existing Axe
Lane dashboard is unchanged; no real staff or booking data is included.

## API

| Request | Result |
| --- | --- |
| `GET /healthz` | Database readiness |
| `GET /lanes` | Seeded lanes and IDs |
| `GET /bookings` | Up to 100 current or upcoming unreleased bookings |
| `POST /bookings` | Book a lane; `201` or `409` if the window overlaps |
| `POST /bookings/{id}/extend` | Add 1–240 minutes with `{"minutes":15}`; cannot overlap the next booking |
| `POST /bookings/{id}/release` | Free the unused part of the reserved time; retain the record |

A create body has `lane_id`, `staff_label`, `starts_at` and `ends_at`. Provide
RFC 3339 timestamps with a timezone, a future start, and a window no longer than
24 hours. The API returns UTC timestamps. `staff_label` is a demo label, not a
login. This service has no authentication; run it locally only.

## Optional staging error monitoring

The local demo sends no telemetry by default. For an isolated staging test, run the API with `LANE_SENTRY_ENABLED=true`, `LANE_SENTRY_DSN` set to that Sentry project's DSN, and `LANE_SENTRY_ENVIRONMENT=staging`. This does not change the requirement to run the unauthenticated service locally.

Sentry receives only generic labels for HTTP 500 responses and unexpected handler panics. It does not receive request paths, bodies, staff labels, database details, panic values, logs, or stack traces.

## Why the database makes the decision

A `btree_gist` exclusion constraint compares `lane_id` for equality and a
`tstzrange` for overlap. The range is `[start, end)`, so one reservation may begin
as the previous one ends. Booking and extending are single writes, with no
check-then-insert race or in-process mutex. The same constraint applies even if
requests go to separate API processes. An early release shortens the occupied
range; releasing before the start makes it empty while keeping a record.
See the [PostgreSQL range types documentation](https://www.postgresql.org/docs/17/rangetypes.html#RANGETYPES-CONSTRAINT).

## Run without Docker or verify the tests

Use Go 1.24+ and a disposable PostgreSQL database with permission to create the
`btree_gist` extension. Set `DATABASE_URL` to that database URL, then run
`go run .` in one terminal and `go run . demo` in another. The API applies its
schema and demo seed on startup. Run integration tests against a separate
throwaway database:

```sh
LANE_TEST_DATABASE_URL='postgres://localhost/lane_ledger_test' go test -race -v ./...
```

Adjust the example connection string to match your own Postgres setup. Without
`LANE_TEST_DATABASE_URL` the database tests skip. The integration suite uses
independent connection pools and asserts one committed row for two competing
staff requests. It also checks adjacent bookings, extension conflicts, release,
rebooking and the demo over HTTP.

## Architecture

```mermaid
flowchart TD
    A["Demo client: two concurrent booking requests"] --> B["main.go: HTTP booking handler"]
    B --> C["PostgreSQL: check lane and reserved time range"]
    C -->|"First booking wins"| D["201 Created"]
    C -->|"Overlapping booking"| E["409 Conflict"]
```

## Local setup

```mermaid
flowchart TD
    A["Docker and Docker Compose v2"] --> B["docker compose up --build --wait"]
    B --> C["PostgreSQL and local Go API"]
    C --> D["docker compose exec api /usr/local/bin/lane-ledger demo"]
    C --> E["docker compose down to stop"]
```
