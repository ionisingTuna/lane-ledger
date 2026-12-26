package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var schema string

func migrate(ctx context.Context, db *pgxpool.Pool) error {
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// Serialize concurrent startup before creating the schema and demo lanes.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(51244, 70318)`); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, schema); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

type server struct{ db *pgxpool.Pool }

type booking struct {
	ID            int64      `json:"id"`
	LaneID        int64      `json:"lane_id"`
	StaffLabel    string     `json:"staff_label"`
	StartsAt      time.Time  `json:"starts_at"`
	EndsAt        time.Time  `json:"ends_at"`
	ReleasedAt    *time.Time `json:"released_at"`
	OccupiedUntil time.Time  `json:"occupied_until"`
}

type createRequest struct {
	LaneID     int64     `json:"lane_id"`
	StaffLabel string    `json:"staff_label"`
	StartsAt   time.Time `json:"starts_at"`
	EndsAt     time.Time `json:"ends_at"`
}

const bookingFields = `id, lane_id, staff_label, starts_at, ends_at, released_at, occupied_until`

func scanBooking(row pgx.Row) (booking, error) {
	var b booking
	if err := row.Scan(&b.ID, &b.LaneID, &b.StaffLabel, &b.StartsAt, &b.EndsAt, &b.ReleasedAt, &b.OccupiedUntil); err != nil {
		return booking{}, err
	}
	b.StartsAt, b.EndsAt, b.OccupiedUntil = b.StartsAt.UTC(), b.EndsAt.UTC(), b.OccupiedUntil.UTC()
	if b.ReleasedAt != nil {
		utc := b.ReleasedAt.UTC()
		b.ReleasedAt = &utc
	}
	return b, nil
}

func (s server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.health)
	mux.HandleFunc("GET /lanes", s.lanes)
	mux.HandleFunc("GET /bookings", s.bookings)
	mux.HandleFunc("POST /bookings", s.create)
	mux.HandleFunc("POST /bookings/{id}/extend", s.extend)
	mux.HandleFunc("POST /bookings/{id}/release", s.release)
	return mux
}

func respond(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func problem(w http.ResponseWriter, status int, code, message string) {
	respond(w, status, map[string]string{"error": code, "message": message})
}

func decode(w http.ResponseWriter, r *http.Request, dest any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dest); err != nil {
		problem(w, 400, "invalid_json", "Expected one JSON object with the documented fields.")
		return false
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		problem(w, 400, "invalid_json", "Expected exactly one JSON object.")
		return false
	}
	return true
}

func (s server) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	if s.db.Ping(ctx) != nil {
		problem(w, 503, "db_unavailable", "Database is not ready.")
		return
	}
	respond(w, 200, map[string]string{"status": "ok"})
}

func (s server) lanes(w http.ResponseWriter, r *http.Request) {
	type lane struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}
	rows, err := s.db.Query(r.Context(), `SELECT id, name FROM lanes ORDER BY id`)
	if err == nil {
		var list []lane
		list, err = pgx.CollectRows(rows, pgx.RowToStructByName[lane])
		if err == nil {
			if list == nil {
				list = []lane{}
			}
			respond(w, 200, list)
			return
		}
	}
	databaseProblem(w, err)
}

func (s server) bookings(w http.ResponseWriter, r *http.Request) {
	rows, err := s.db.Query(r.Context(), `SELECT `+bookingFields+` FROM bookings
		WHERE released_at IS NULL AND ends_at > statement_timestamp() ORDER BY starts_at, id LIMIT 100`)
	if err != nil {
		databaseProblem(w, err)
		return
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (booking, error) { return scanBooking(row) })
	if err != nil {
		databaseProblem(w, err)
		return
	}
	if list == nil {
		list = []booking{}
	}
	respond(w, 200, list)
}

func (s server) create(w http.ResponseWriter, r *http.Request) {
	var req createRequest
	if !decode(w, r, &req) {
		return
	}
	req.StaffLabel = strings.TrimSpace(req.StaffLabel)
	req.StartsAt, req.EndsAt = req.StartsAt.Truncate(time.Microsecond), req.EndsAt.Truncate(time.Microsecond)
	if req.LaneID <= 0 || req.StaffLabel == "" || utf8.RuneCountInString(req.StaffLabel) > 80 || strings.ContainsRune(req.StaffLabel, 0) ||
		!req.StartsAt.After(time.Now()) || !req.StartsAt.Before(req.EndsAt) || req.EndsAt.Sub(req.StartsAt) > 24*time.Hour {
		problem(w, 422, "invalid_booking", "Use a lane ID, a staff label of 1–80 characters and a future window of up to 24 hours.")
		return
	}
	b, err := s.writeBooking(r.Context(), `INSERT INTO bookings
		(lane_id, staff_label, starts_at, ends_at, occupied_until) VALUES ($1,$2,$3,$4,$4) RETURNING `+bookingFields,
		req.LaneID, req.StaffLabel, req.StartsAt, req.EndsAt)
	if err != nil {
		databaseProblem(w, err)
		return
	}
	respond(w, 201, b)
}

func bookingID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		problem(w, 400, "invalid_id", "Use a positive integer booking ID.")
		return 0, false
	}
	return id, true
}

func (s server) extend(w http.ResponseWriter, r *http.Request) {
	id, ok := bookingID(w, r)
	if !ok {
		return
	}
	var req struct {
		Minutes int `json:"minutes"`
	}
	if !decode(w, r, &req) {
		return
	}
	if req.Minutes < 1 || req.Minutes > 240 {
		problem(w, 422, "invalid_extension", "Extension must be 1–240 minutes.")
		return
	}
	query := `UPDATE bookings SET ends_at = ends_at + make_interval(mins => $2),
		occupied_until = ends_at + make_interval(mins => $2)
		WHERE id = $1 AND released_at IS NULL AND ends_at > statement_timestamp()
		AND ends_at + make_interval(mins => $2) - starts_at <= interval '24 hours'
		RETURNING ` + bookingFields
	s.finishChange(w, r, id, query, "The booking is no longer open or would exceed 24 hours.", req.Minutes)
}

func (s server) release(w http.ResponseWriter, r *http.Request) {
	id, ok := bookingID(w, r)
	if !ok {
		return
	}
	query := `UPDATE bookings SET released_at = statement_timestamp(),
		occupied_until = greatest(starts_at, least(ends_at, statement_timestamp()))
		WHERE id = $1 AND released_at IS NULL AND ends_at > statement_timestamp()
		RETURNING ` + bookingFields
	s.finishChange(w, r, id, query, "The booking is no longer open.")
}

func (s server) finishChange(w http.ResponseWriter, r *http.Request, id int64, query, message string, rest ...any) {
	b, err := s.writeBooking(r.Context(), query, append([]any{id}, rest...)...)
	if errors.Is(err, pgx.ErrNoRows) {
		var found bool
		if err = s.db.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM bookings WHERE id = $1)`, id).Scan(&found); err == nil {
			if found {
				problem(w, 409, "booking_not_changeable", message)
			} else {
				problem(w, 404, "booking_not_found", "Booking does not exist.")
			}
			return
		}
	}
	if err != nil {
		databaseProblem(w, err)
		return
	}
	respond(w, 200, b)
}

// Exclusion checks may deadlock if two transactions try to insert at the same
// time. Retry only errors that prove this statement was rolled back.
func (s server) writeBooking(ctx context.Context, sql string, args ...any) (booking, error) {
	for attempt := 0; ; attempt++ {
		b, err := scanBooking(s.db.QueryRow(ctx, sql, args...))
		var pg *pgconn.PgError
		if attempt == 2 || !errors.As(err, &pg) || (pg.Code != "40P01" && pg.Code != "40001") {
			return b, err
		}
	}
}

func databaseProblem(w http.ResponseWriter, err error) {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch {
		case pg.Code == "23P01" && pg.ConstraintName == "no_lane_overlap":
			problem(w, 409, "lane_conflict", "This lane is already booked for part of that window.")
			return
		case pg.Code == "40P01" || pg.Code == "40001":
			problem(w, 503, "retry_later", "The database is busy. Try again.")
			return
		case pg.Code == "23503" && pg.ConstraintName == "bookings_lane_id_fkey":
			problem(w, 404, "lane_not_found", "Lane does not exist.")
			return
		}
	}
	// Do not log request data or DB connection strings in the demo server.
	log.Printf("database operation failed (%T)", err)
	problem(w, 500, "database_error", "Database operation failed.")
}

func run() error {
	if len(os.Args) > 1 {
		if os.Args[1] != "demo" || len(os.Args) > 3 {
			return errors.New("usage: lane-ledger [demo [http://localhost:8080]]")
		}
		base := "http://127.0.0.1:8080"
		if len(os.Args) == 3 {
			base = os.Args[2]
		}
		return demo(base, os.Stdout)
	}
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		return errors.New("DATABASE_URL is required; use docker compose up --build --wait for the local demo")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	setup, done := context.WithTimeout(ctx, 15*time.Second)
	defer done()
	db, err := pgxpool.New(setup, url)
	if err != nil {
		return errors.New("invalid database configuration")
	}
	defer db.Close()
	if err := migrate(setup, db); err != nil {
		var pg *pgconn.PgError
		if errors.As(err, &pg) {
			return fmt.Errorf("database schema setup failed (PostgreSQL code %s)", pg.Code)
		}
		return errors.New("database schema setup failed; check database connectivity")
	}
	addr := os.Getenv("LISTEN_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8080"
	}
	handler, flushMonitoring := monitorLaneServer(server{db}.routes())
	defer flushMonitoring()
	srv := &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout: 6 * time.Second, WriteTimeout: 12 * time.Second, IdleTimeout: 30 * time.Second}
	go func() {
		<-ctx.Done()
		stop, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		_ = srv.Shutdown(stop)
	}()
	log.Printf("Lane Ledger listening at %s", addr)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
