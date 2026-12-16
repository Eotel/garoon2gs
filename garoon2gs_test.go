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

func setupScheduleSync(t *testing.T, handler http.HandlerFunc, months ...time.Time) *sheets.Service {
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
	return service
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
	future := time.Now().AddDate(0, 2, 0)
	firstMonth := time.Date(future.Year(), future.Month(), 1, 0, 0, 0, 0, time.Local)
	secondMonth := firstMonth.AddDate(0, 1, 0)
	reads := 0
	cells := make(map[string]string)
	service := setupScheduleSync(t, func(w http.ResponseWriter, r *http.Request) {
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
			receiveUpdates(t, r, cells)
			fmt.Fprint(w, "{}")
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}, firstMonth, secondMonth)
	t.Setenv("HOLIDAY_MENUS", `["Example Holiday"]`)

	events := []client.Event{
		{Start: client.EventDateTime{DateTime: firstMonth.Format("2006-01") + "-01T09:00:00+09:00"}},
		{Start: client.EventDateTime{DateTime: secondMonth.Format("2006-01") + "-01T09:00:00+09:00"}},
	}
	writer, err := NewScheduleWriter(service, "test-spreadsheet")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Example A", "Example B", "Example C"} {
		if name == "Example B" {
			events[1].EventMenu = "Example Holiday"
		} else {
			events[1].EventMenu = ""
		}
		if err := writer.SaveToSheet(events, name); err != nil {
			t.Fatalf("sync %s: %v", name, err)
		}
	}
	if reads != 2 {
		t.Errorf("read requests = %d, want 2 for two sheets across three users", reads)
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
	month := time.Now().AddDate(0, 2, 0)
	cells := make(map[string]string)
	attempts := map[string]time.Time{}
	service := setupScheduleSync(t, func(w http.ResponseWriter, r *http.Request) {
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
			fmt.Fprint(w, `{"valueRanges":[{"values":[["Date","Example A"]]},{"values":[[1]]}]}`)
		case http.MethodPost:
			receiveUpdates(t, r, cells)
			fmt.Fprint(w, "{}")
		}
	}, month)

	writer, err := NewScheduleWriter(service, "test-spreadsheet")
	if err != nil {
		t.Fatal(err)
	}
	events := []client.Event{{Start: client.EventDateTime{DateTime: month.Format("2006-01") + "-01T09:00:00+09:00"}}}
	if err := writer.SaveToSheet(events, "Example A"); err != nil {
		t.Fatal(err)
	}
	if got := cells["Month1!B8"]; got != "渋谷" {
		t.Errorf("updated cell = %q, want 渋谷", got)
	}
}

func TestScheduleSyncWritesEventsWithAndWithoutEnd(t *testing.T) {
	month := time.Now().AddDate(0, 2, 0)
	cells := make(map[string]string)
	service := setupScheduleSync(t, func(w http.ResponseWriter, r *http.Request) {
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
	if err := writer.SaveToSheet(events, "Example A"); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"Month1!B8": "週休", "Month1!B10": "週休", "Month1!B11": "週休", "Month1!B12": "渋谷"}
	if !reflect.DeepEqual(cells, want) {
		t.Errorf("updated cells = %v, want %v", cells, want)
	}
}
