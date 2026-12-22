package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func testPool(t *testing.T) (*pgxpool.Pool, *pgxpool.Pool) {
	t.Helper()
	url := os.Getenv("LANE_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set LANE_TEST_DATABASE_URL to run against a disposable PostgreSQL database")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	name := fmt.Sprintf("lane_test_%d", time.Now().UnixNano())
	ident := pgx.Identifier{name}.Sanitize()
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+ident); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(ctx, "DROP SCHEMA "+ident+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	pools := make([]*pgxpool.Pool, 2)
	for i := range pools {
		cfg, err := pgxpool.ParseConfig(url)
		if err != nil {
			t.Fatal(err)
		}
		cfg.ConnConfig.RuntimeParams["search_path"] = name + ",public"
		pools[i], err = pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pools[i].Close)
		if err = migrate(ctx, pools[i]); err != nil {
			t.Fatal(err)
		}
	}
	return pools[0], pools[1]
}

func request(h http.Handler, method, path string, body any) *httptest.ResponseRecorder {
	var data []byte
	switch v := body.(type) {
	case string:
		data = []byte(v)
	case nil:
	default:
		data, _ = json.Marshal(v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, path, bytes.NewReader(data)))
	return w
}

func requireStatus(t *testing.T, w *httptest.ResponseRecorder, want int, contains string) {
	t.Helper()
	if w.Code != want || !strings.Contains(w.Body.String(), contains) {
		t.Fatalf("expected %d containing %q, got %d %s", want, contains, w.Code, w.Body.String())
	}
}

func TestInvalidInputs(t *testing.T) {
	h := server{}.routes() // All requests must be rejected before talking to a database.
	for _, tc := range []struct {
		path, body, error string
		status            int
	}{
		{"/bookings", `{}`, "invalid_booking", 422},
		{"/bookings", `{"starts_at":"tomorrow"}`, "invalid_json", 400},
		{"/bookings", `{"extra":1}`, "invalid_json", 400},
		{"/bookings", `{} {}`, "invalid_json", 400},
		{"/bookings", `{"staff_label":"` + strings.Repeat("a", 4500) + `"}`, "invalid_json", 400},
		{"/bookings/0/release", ``, "invalid_id", 400},
		{"/bookings/1/extend", `{"minutes":0}`, "invalid_extension", 422},
	} {
		requireStatus(t, request(h, "POST", tc.path, tc.body), tc.status, tc.error)
	}
}

func TestConcurrentBookingAcrossIndependentPools(t *testing.T) {
	a, b := testPool(t)
	start := time.Now().Add(time.Hour).Truncate(time.Second)
	end := start.Add(30 * time.Minute)
	gate, ready, replies := make(chan struct{}), make(chan struct{}, 2), make(chan *httptest.ResponseRecorder, 2)
	for i, pool := range []*pgxpool.Pool{a, b} {
		go func() {
			h := server{pool}.routes()
			ready <- struct{}{}
			<-gate
			replies <- request(h, "POST", "/bookings", createRequest{
				LaneID: 1, StaffLabel: fmt.Sprintf("Staff %d", i+1), StartsAt: start, EndsAt: end,
			})
		}()
	}
	<-ready
	<-ready
	close(gate)
	outcomes := map[int]int{}
	for i := 0; i < 2; i++ {
		w := <-replies
		outcomes[w.Code]++
		if w.Code == http.StatusConflict {
			requireStatus(t, w, 409, "lane_conflict")
		} else {
			requireStatus(t, w, 201, "staff_label")
		}
	}
	if outcomes[201] != 1 || outcomes[409] != 1 {
		t.Fatalf("expected one 201 and one 409, got %v", outcomes)
	}
	var rows int
	if err := a.QueryRow(context.Background(), `SELECT count(*) FROM bookings WHERE lane_id=1`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("expected one persisted booking, got %d (%v)", rows, err)
	}
}

func TestAdjacentExtendReleaseAndRebook(t *testing.T) {
	db, _ := testPool(t)
	h := server{db}.routes()
	requireStatus(t, request(h, "GET", "/healthz", nil), 200, `"ok"`)
	requireStatus(t, request(h, "GET", "/lanes", nil), 200, `"Lane 3"`)
	requireStatus(t, request(h, "GET", "/bookings", nil), 200, `[]`)
	start := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	book := func(lane int64, at time.Time) *httptest.ResponseRecorder {
		return request(h, "POST", "/bookings", createRequest{lane, "Demo", at, at.Add(30 * time.Minute)})
	}
	first := book(1, start)
	requireStatus(t, first, 201, `"occupied_until"`)
	var booked booking
	if err := json.Unmarshal(first.Body.Bytes(), &booked); err != nil {
		t.Fatal(err)
	}
	requireStatus(t, book(1, start.Add(30*time.Minute)), 201, `"Demo"`)
	requireStatus(t, book(2, start), 201, `"Demo"`)
	requireStatus(t, book(404, start), 404, `"lane_not_found"`)
	path := fmt.Sprintf("/bookings/%d", booked.ID)
	requireStatus(t, request(h, "POST", path+"/extend", `{"minutes":5}`), 409, `"lane_conflict"`)
	requireStatus(t, request(h, "POST", path+"/release", nil), 200, start.Format(time.RFC3339))
	requireStatus(t, request(h, "POST", path+"/release", nil), 409, `"booking_not_changeable"`)
	left := book(1, start)
	requireStatus(t, left, 201, `"released_at":null`)
	requireStatus(t, request(h, "POST", "/bookings/404/release", nil), 404, `"booking_not_found"`)
	if err := json.Unmarshal(left.Body.Bytes(), &booked); err != nil {
		t.Fatal(err)
	}
	// Create a non-adjacent booking on a clean lane and extend it successfully.
	third := book(3, start)
	if err := json.Unmarshal(third.Body.Bytes(), &booked); err != nil {
		t.Fatal(err)
	}
	extended := request(h, "POST", fmt.Sprintf("/bookings/%d/extend", booked.ID), `{"minutes":15}`)
	requireStatus(t, extended, 200, start.Add(45*time.Minute).Format(time.RFC3339))
}

func TestDemoOverHTTP(t *testing.T) {
	db, _ := testPool(t)
	srv := httptest.NewServer(server{db}.routes())
	defer srv.Close()
	var output bytes.Buffer
	if err := demo(srv.URL, &output); err != nil {
		t.Fatalf("%v: %s", err, output.String())
	}
	if !strings.Contains(output.String(), "HTTP 201 Created") || !strings.Contains(output.String(), "HTTP 409 Conflict") {
		t.Fatal(output.String())
	}
	var remaining int
	if err := db.QueryRow(context.Background(), `SELECT count(*) FROM bookings WHERE released_at IS NULL`).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("expected demo cleanup, got %d outstanding (%v)", remaining, err)
	}
}

func TestReleaseFreesOnlyTheRemainingWindow(t *testing.T) {
	db, _ := testPool(t)
	var id int64
	ctx := context.Background()
	err := db.QueryRow(ctx, `INSERT INTO bookings (lane_id, staff_label, starts_at, ends_at, occupied_until)
		VALUES (1,'Already on lane',statement_timestamp() - interval '20 minutes',
		statement_timestamp() + interval '30 minutes',statement_timestamp() + interval '30 minutes')
		RETURNING id`).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	h := server{db}.routes()
	w := request(h, "POST", fmt.Sprintf("/bookings/%d/release", id), nil)
	requireStatus(t, w, 200, `"occupied_until"`)
	var b booking
	if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil {
		t.Fatal(err)
	}
	if b.ReleasedAt == nil || !b.OccupiedUntil.Equal(*b.ReleasedAt) ||
		!b.OccupiedUntil.After(b.StartsAt) || !b.OccupiedUntil.Before(b.EndsAt) {
		t.Fatalf("release did not preserve the used portion and free the rest: %+v", b)
	}
	start := time.Now().Add(time.Second)
	requireStatus(t, request(h, "POST", "/bookings", createRequest{1, "Next staff", start, start.Add(time.Minute)}), 201, `"Next staff"`)
}
