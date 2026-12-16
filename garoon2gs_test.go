package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/eotel/garoon2gs/internal/client"
	"google.golang.org/api/option"
	"google.golang.org/api/sheets/v4"
)

func setupScheduleSync(t *testing.T, handler http.HandlerFunc, months ...time.Time) (*sheets.Service, func()) {
	t.Helper()
	t.Chdir(t.TempDir())
	t.Setenv("HEADER_ROW", "7")
	t.Setenv("DATE_COL", "A")
	t.Setenv("HOLIDAY_MENUS", "")
	t.Setenv("OUTING_MENUS", "")
	t.Setenv("NORMAL_PLACE", "")
	t.Setenv("SHEET_MAPPING_PATH", "test-sheets.csv")
	var csv strings.Builder
	csv.WriteString("month,sheet_name\n")
	for i, month := range months {
		fmt.Fprintf(&csv, "%s,Month%d\n", month.Format("2006-01"), i+1)
	}
	if err := os.WriteFile("test-sheets.csv", []byte(csv.String()), 0600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	service, err := sheets.NewService(context.Background(), option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	return service, server.Close
}

func testScheduleMonth() time.Time {
	location := time.FixedZone("JST", 9*60*60)
	future := time.Now().In(location).AddDate(0, 2, 0)
	return time.Date(future.Year(), future.Month(), 1, 0, 0, 0, 0, location)
}

func receiveUpdates(t *testing.T, r *http.Request, cells map[string]string) {
	t.Helper()
	var request sheets.BatchUpdateValuesRequest
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		t.Error(err)
		return
	}
	for _, update := range request.Data {
		cells[update.Range] = fmt.Sprint(update.Values[0][0])
	}
}

func TestScheduleSyncReadsEachSheetOnceAcrossUsers(t *testing.T) {
	firstMonth := testScheduleMonth()
	secondMonth := firstMonth.AddDate(0, 1, 0)
	reads := 0
	writes := 0
	cells := make(map[string]string)
	service, closeServer := setupScheduleSync(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			reads++
			if reads > 6 {
				http.Error(w, `{"error":{"code":429,"message":"Read requests per minute per user"}}`, http.StatusTooManyRequests)
				return
			}
			if !strings.HasSuffix(r.URL.Path, "/values:batchGet") {
				t.Errorf("unexpected read: %s", r.URL.Path)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			switch ranges := r.URL.Query()["ranges"]; {
			case reflect.DeepEqual(ranges, []string{"Month1!7:7", "Month1!A8:A100"}):
				fmt.Fprint(w, `{"valueRanges":[{"values":[["Date","Example A","Example B","Example C"]]},{"values":[["1"]]}]}`)
			case reflect.DeepEqual(ranges, []string{"Month2!7:7", "Month2!A8:A100"}):
				fmt.Fprint(w, `{"valueRanges":[{"values":[["Date","Example C","Example A","Example B"]]},{"values":[[],[1]]}]}`)
			default:
				t.Errorf("unexpected ranges: %v", ranges)
				w.WriteHeader(http.StatusBadRequest)
			}
		case http.MethodPost:
			writes++
			receiveUpdates(t, r, cells)
			fmt.Fprint(w, "{}")
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}, firstMonth, secondMonth)
	t.Setenv("HOLIDAY_MENUS", `["Example Holiday"]`)

	firstDay := client.Event{Start: client.EventDateTime{DateTime: firstMonth.Format(time.RFC3339)}}
	secondDay := client.Event{Start: client.EventDateTime{DateTime: secondMonth.Format(time.RFC3339)}}
	holiday := secondDay
	holiday.EventMenu = "Example Holiday"
	schedules := []userSchedule{
		{name: "Example A", events: []client.Event{firstDay, secondDay}},
		{name: "Example B", events: []client.Event{firstDay, holiday}},
		{name: "Example C", events: []client.Event{firstDay, secondDay}},
	}
	writer, err := NewScheduleWriter(service, "test-spreadsheet")
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.SaveToSheet(schedules, firstMonth, secondMonth.AddDate(0, 1, 0).Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	closeServer()
	if reads != 2 {
		t.Errorf("read requests = %d, want 2 for two sheets across three users", reads)
	}
	if writes != 2 {
		t.Errorf("write requests = %d, want 2 for two sheets across three users", writes)
	}
	want := map[string]string{
		"Month1!B8": "渋谷", "Month1!C8": "渋谷", "Month1!D8": "渋谷",
		"Month2!B9": "渋谷", "Month2!C9": "渋谷", "Month2!D9": "週休",
	}
	if !reflect.DeepEqual(cells, want) {
		t.Errorf("updated cells = %v, want %v", cells, want)
	}
}

func TestScheduleSyncRetriesReadAndWriteQuotaErrors(t *testing.T) {
	month := testScheduleMonth()
	cells := make(map[string]string)
	attempts := map[string]time.Time{}
	readSuccesses := 0
	service, closeServer := setupScheduleSync(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if first, seen := attempts[r.Method]; !seen {
			attempts[r.Method] = time.Now()
			http.Error(w, `{"error":{"code":429,"message":"Quota exceeded"}}`, http.StatusTooManyRequests)
			return
		} else if time.Since(first) < time.Second {
			t.Errorf("%s retried without waiting a second", r.Method)
		}
		switch r.Method {
		case http.MethodGet:
			readSuccesses++
			if readSuccesses == 1 {
				fmt.Fprint(w, `{"valueRanges":[{"values":[["Date","Example A"]]},{"values":[[1]]}]}`)
			} else {
				fmt.Fprint(w, `{"valueRanges":[{"values":[["Date","Example B","Example A"]]},{"values":[[1]]}]}`)
			}
		case http.MethodPost:
			receiveUpdates(t, r, cells)
			fmt.Fprint(w, "{}")
		}
	}, month)

	writer, err := NewScheduleWriter(service, "test-spreadsheet")
	if err != nil {
		t.Fatal(err)
	}
	events := []client.Event{{Start: client.EventDateTime{DateTime: month.Format(time.RFC3339)}}}
	schedules := []userSchedule{{name: "Example A", events: events}}
	if err := writer.SaveToSheet(schedules, month, month.AddDate(0, 1, 0).Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	closeServer()
	if want := map[string]string{"Month1!C8": "渋谷"}; !reflect.DeepEqual(cells, want) {
		t.Errorf("updated cells = %v, want %v", cells, want)
	}
}

func TestScheduleSyncWritesEventsWithAndWithoutEnd(t *testing.T) {
	month := testScheduleMonth()
	cells := make(map[string]string)
	service, closeServer := setupScheduleSync(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost:
			receiveUpdates(t, r, cells)
			fmt.Fprint(w, "{}")
		case strings.HasSuffix(r.URL.Path, "/values:batchGet"):
			fmt.Fprint(w, `{"valueRanges":[{"values":[["Date","Example A"]]},{"values":[[1],[],["3"],[4],[5]]}]}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}, month)
	t.Setenv("HOLIDAY_MENUS", `["Example Holiday"]`)
	t.Setenv("NORMAL_PLACE", "Example Office")
	writer, err := NewScheduleWriter(service, "test-spreadsheet")
	if err != nil {
		t.Fatal(err)
	}

	prefix := month.Format("2006-01")
	events := []client.Event{
		{EventMenu: "Example Holiday", Start: client.EventDateTime{DateTime: prefix + "-01T09:00:00+09:00"}},
		{
			EventMenu: "Example Holiday",
			Start:     client.EventDateTime{DateTime: prefix + "-03T09:00:00+09:00"},
			End:       client.EventDateTime{DateTime: prefix + "-05T00:00:00+09:00"},
		},
		{
			EventMenu: "Example Holiday",
			Start:     client.EventDateTime{DateTime: prefix + "-05T09:00:00+09:00"},
			End:       client.EventDateTime{DateTime: "invalid"},
		},
	}
	schedules := []userSchedule{{name: "Example A", events: events}}
	if err := writer.SaveToSheet(schedules, month, month.AddDate(0, 1, 0).Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	closeServer()
	want := map[string]string{"Month1!B8": "週休", "Month1!B10": "週休", "Month1!B11": "週休", "Month1!B12": "Example Office"}
	if !reflect.DeepEqual(cells, want) {
		t.Errorf("updated cells = %v, want %v", cells, want)
	}
}

func TestScheduleSyncStaysWithinFetchDatesInLocalTimezone(t *testing.T) {
	firstMonth := testScheduleMonth()
	secondMonth := firstMonth.AddDate(0, 1, 0)
	cells := make(map[string]string)
	service, closeServer := setupScheduleSync(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			if got := r.URL.Query()["ranges"]; !reflect.DeepEqual(got, []string{"Month1!7:7", "Month1!A8:A100"}) {
				t.Errorf("read outside the fetch dates: %v", got)
			}
			fmt.Fprint(w, `{"valueRanges":[{"values":[["Date","Example A"]]},{"values":[[1],[2],[3],[4]]}]}`)
		case http.MethodPost:
			receiveUpdates(t, r, cells)
			fmt.Fprint(w, "{}")
		}
	}, firstMonth, secondMonth)
	t.Setenv("HOLIDAY_MENUS", `["Example Holiday"]`)
	writer, err := NewScheduleWriter(service, "test-spreadsheet")
	if err != nil {
		t.Fatal(err)
	}

	startDate := firstMonth.AddDate(0, 0, 1)
	endDate := firstMonth.AddDate(0, 0, 3).Add(-time.Second)
	events := []client.Event{
		{
			EventMenu: "Example Holiday",
			Start:     client.EventDateTime{DateTime: startDate.Add(22 * time.Hour).UTC().Format(time.RFC3339)},
			End:       client.EventDateTime{DateTime: startDate.Add(25 * time.Hour).UTC().Format(time.RFC3339)},
		},
		{
			Start: client.EventDateTime{DateTime: endDate.Add(-time.Hour).Format(time.RFC3339)},
			End:   client.EventDateTime{DateTime: secondMonth.Add(time.Hour).Format(time.RFC3339)},
		},
	}
	schedules := []userSchedule{{name: "Example A", events: events}}
	if err := writer.SaveToSheet(schedules, startDate, endDate); err != nil {
		t.Fatal(err)
	}
	closeServer()
	want := map[string]string{"Month1!B9": "週休", "Month1!B10": "週休"}
	if !reflect.DeepEqual(cells, want) {
		t.Errorf("updated cells = %v, want %v", cells, want)
	}
}

func TestScheduleSyncWritesOtherColumnsWhenOneColumnIsProtected(t *testing.T) {
	month := testScheduleMonth()
	cells := make(map[string]string)
	reads := 0
	service, closeServer := setupScheduleSync(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			reads++
			fmt.Fprint(w, `{"valueRanges":[{"values":[["Date","Example A","Example B","Example C"]]},{"values":[[1]]}]}`)
		case http.MethodPost:
			proposed := make(map[string]string)
			receiveUpdates(t, r, proposed)
			if _, protected := proposed["Month1!B8"]; protected {
				http.Error(w, `{"error":{"code":400,"message":"You are trying to edit a protected cell or object."}}`, http.StatusBadRequest)
				return
			}
			if _, unavailable := proposed["Month1!C8"]; unavailable {
				http.Error(w, `{"error":{"code":503,"message":"Service unavailable"}}`, http.StatusServiceUnavailable)
				return
			}
			for cell, value := range proposed {
				cells[cell] = value
			}
			fmt.Fprint(w, "{}")
		}
	}, month)
	writer, err := NewScheduleWriter(service, "test-spreadsheet")
	if err != nil {
		t.Fatal(err)
	}
	tStart := client.EventDateTime{DateTime: month.Format(time.RFC3339)}
	schedules := []userSchedule{
		{name: "Example A", events: []client.Event{{Start: tStart}}},
		{name: "Example B", events: []client.Event{{Start: tStart}}},
		{name: "Example C", events: []client.Event{{Start: tStart}}},
	}
	err = writer.SaveToSheet(schedules, month, month.AddDate(0, 1, 0).Add(-time.Second))
	closeServer()
	if err == nil || !strings.Contains(err.Error(), "protected cell") {
		t.Errorf("sync error = %v, want protected cell error", err)
	}
	if reads != 1 {
		t.Errorf("read requests = %d, want 1", reads)
	}
	if want := map[string]string{"Month1!D8": "渋谷"}; !reflect.DeepEqual(cells, want) {
		t.Errorf("updated cells = %v, want %v", cells, want)
	}
}

func TestScheduleSyncDoesNotRetryWritingToReadOnlySpreadsheet(t *testing.T) {
	month := testScheduleMonth()
	writes := 0
	service, closeServer := setupScheduleSync(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			fmt.Fprint(w, `{"valueRanges":[{"values":[["Date","Example A","Example B"]]},{"values":[[1]]}]}`)
		case http.MethodPost:
			writes++
			http.Error(w, `{"error":{"code":403,"message":"The caller does not have permission"}}`, http.StatusForbidden)
		}
	}, month)
	writer, err := NewScheduleWriter(service, "test-spreadsheet")
	if err != nil {
		t.Fatal(err)
	}
	event := client.Event{Start: client.EventDateTime{DateTime: month.Format(time.RFC3339)}}
	schedules := []userSchedule{
		{name: "Example A", events: []client.Event{event}},
		{name: "Example B", events: []client.Event{event}},
	}
	err = writer.SaveToSheet(schedules, month, month.AddDate(0, 1, 0).Add(-time.Second))
	closeServer()
	if err == nil || !strings.Contains(err.Error(), "does not have permission") {
		t.Errorf("sync error = %v, want permission error", err)
	}
	if writes != 1 {
		t.Errorf("write requests = %d, want 1", writes)
	}
}
