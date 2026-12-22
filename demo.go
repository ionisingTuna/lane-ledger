package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

func demo(base string, out io.Writer) error {
	client := &http.Client{Timeout: 8 * time.Second}
	base = strings.TrimRight(base, "/")
	start := time.Now().UTC().Add(time.Minute).Truncate(time.Microsecond)
	end := start.Add(15 * time.Minute)
	type result struct {
		staff    string
		status   int
		booking  booking
		conflict string
		err      error
	}
	gate, replies, ready := make(chan struct{}), make(chan result, 2), make(chan struct{}, 2)
	for _, staff := range []string{"Staff A", "Staff B"} {
		go func() {
			r := result{staff: staff}
			body, _ := json.Marshal(createRequest{LaneID: 1, StaffLabel: staff, StartsAt: start, EndsAt: end})
			ready <- struct{}{}
			<-gate
			resp, err := client.Post(base+"/bookings", "application/json", bytes.NewReader(body))
			if err == nil {
				defer resp.Body.Close()
				r.status = resp.StatusCode
				decoder := json.NewDecoder(io.LimitReader(resp.Body, 8192))
				if r.status == http.StatusCreated {
					err = decoder.Decode(&r.booking)
				} else {
					var problem map[string]string
					err = decoder.Decode(&problem)
					r.conflict = problem["error"]
				}
			}
			r.err = err
			replies <- r
		}()
	}
	<-ready
	<-ready
	fmt.Fprintf(out, "Lane 1, same time window: %s to %s\n", start.Format(time.RFC3339), end.Format(time.RFC3339))
	close(gate)
	var winners []int64
	conflicts := 0
	for i := 0; i < 2; i++ {
		r := <-replies
		if r.err != nil {
			fmt.Fprintf(out, "%s: request failed: %v\n", r.staff, r.err)
			continue
		}
		fmt.Fprintf(out, "%s: HTTP %d %s", r.staff, r.status, http.StatusText(r.status))
		switch {
		case r.status == http.StatusCreated && r.booking.ID > 0:
			winners = append(winners, r.booking.ID)
			fmt.Fprintf(out, " (booking %d)", r.booking.ID)
		case r.status == http.StatusConflict && r.conflict == "lane_conflict":
			conflicts++
			fmt.Fprintf(out, " (%s)", r.conflict)
		}
		fmt.Fprintln(out)
	}
	for _, id := range winners {
		resp, err := client.Post(fmt.Sprintf("%s/bookings/%d/release", base, id), "application/json", nil)
		if err != nil {
			return fmt.Errorf("release demo booking %d: %w", id, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("release demo booking %d returned HTTP %d", id, resp.StatusCode)
		}
	}
	if len(winners) != 1 || conflicts != 1 {
		return fmt.Errorf("expected exactly one booking and one lane conflict; got %d and %d", len(winners), conflicts)
	}
	fmt.Fprintln(out, "PASS: one booking was stored. The demo booked and released that slot.")
	return nil
}
