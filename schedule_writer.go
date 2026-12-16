package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/eotel/garoon2gs/internal/client"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/sheets/v4"
)

// ScheduleWriter はスケジュールをスプレッドシートに書き込むための構造体です
type ScheduleWriter struct {
	service      *sheets.Service
	spreadsheet  string
	sheetMapper  *SheetMapper
	headerRow    int
	dateCol      string
	holidayMenus []string
	outingMenus  []string
	normalPlace  string
}

type userSchedule struct {
	name   string
	events []client.Event
}

type sheetSchedule struct {
	name        string
	eventsByDay map[int][]client.Event
}

type syncDates struct {
	first    time.Time
	last     time.Time
	location *time.Location
}

type sheetLayout struct {
	headers []interface{}
	days    []int
}

// NewScheduleWriter は新しい ScheduleWriter インスタンスを作成します
func NewScheduleWriter(service *sheets.Service, spreadsheetID string) (*ScheduleWriter, error) {
	headerRowStr := os.Getenv("HEADER_ROW")
	if headerRowStr == "" {
		return nil, fmt.Errorf("HEADER_ROW environment variable is not set")
	}

	headerRow, err := strconv.Atoi(headerRowStr)
	if err != nil {
		return nil, fmt.Errorf("invalid HEADER_ROW value: %v", err)
	}

	dateCol := os.Getenv("DATE_COL")
	if dateCol == "" {
		return nil, fmt.Errorf("DATE_COL environment variable is not set")
	}

	var holidayMenus []string
	if holidayMenusStr := os.Getenv("HOLIDAY_MENUS"); holidayMenusStr != "" {
		if err := json.Unmarshal([]byte(holidayMenusStr), &holidayMenus); err != nil {
			return nil, fmt.Errorf("failed to parse HOLIDAY_MENUS: %v", err)
		}
	}

	var outingMenus []string
	if outingMenusStr := os.Getenv("OUTING_MENUS"); outingMenusStr != "" {
		if err := json.Unmarshal([]byte(outingMenusStr), &outingMenus); err != nil {
			return nil, fmt.Errorf("failed to parse OUTING_MENUS: %v", err)
		}
	}

	normalPlace := os.Getenv("NORMAL_PLACE")
	if normalPlace == "" {
		normalPlace = "渋谷"
	}

	sheetMapper, err := NewSheetMapper()
	if err != nil {
		return nil, fmt.Errorf("failed to create sheet mapper: %w", err)
	}

	return &ScheduleWriter{
		service:      service,
		spreadsheet:  spreadsheetID,
		sheetMapper:  sheetMapper,
		headerRow:    headerRow,
		dateCol:      dateCol,
		holidayMenus: holidayMenus,
		outingMenus:  outingMenus,
		normalPlace:  normalPlace,
	}, nil
}

// SaveToSheet は予定をスプレッドシートに保存します
func (w *ScheduleWriter) SaveToSheet(schedules []userSchedule, startDate, endDate time.Time) error {
	location := startDate.Location()
	dates := syncDates{
		first: calendarDate(startDate, location), last: calendarDate(endDate, location), location: location,
	}

	schedulesBySheet := make(map[string][]sheetSchedule)
	for _, schedule := range schedules {
		for sheetName, eventsByDay := range w.groupEventsBySheet(schedule.events, dates) {
			schedulesBySheet[sheetName] = append(schedulesBySheet[sheetName], sheetSchedule{
				name: schedule.name, eventsByDay: eventsByDay,
			})
		}
	}

	var failures []error
	for sheetName, sheetSchedules := range schedulesBySheet {
		if err := w.writeSchedule(sheetName, sheetSchedules, dates); err != nil {
			failures = append(failures, fmt.Errorf("シート %s の更新に失敗しました: %w", sheetName, err))
		}
	}
	return errors.Join(failures...)
}

func (w *ScheduleWriter) groupEventsBySheet(events []client.Event, dates syncDates) map[string]map[int][]client.Event {
	eventsBySheet := make(map[string]map[int][]client.Event)
	for _, event := range events {
		start, err := time.Parse(time.RFC3339, event.Start.DateTime)
		if err != nil {
			log.Printf("イベントの開始日時解析に失敗しました: %v", err)
			continue
		}

		firstDay := calendarDate(start, dates.location)
		lastDay := firstDay
		if event.End.DateTime != "" {
			end, err := time.Parse(time.RFC3339, event.End.DateTime)
			if err != nil {
				log.Printf("イベントの終了日時解析に失敗しました: %v", err)
				continue
			}
			if end.After(start) {
				lastDay = calendarDate(end.Add(-time.Nanosecond), dates.location)
			}
		}
		if firstDay.Before(dates.first) {
			firstDay = dates.first
		}
		if lastDay.After(dates.last) {
			lastDay = dates.last
		}

		for day := firstDay; !day.After(lastDay); day = day.AddDate(0, 0, 1) {
			sheetName := w.sheetMapper.GetSheetName(day)
			if sheetName == nil {
				continue
			}
			if eventsBySheet[*sheetName] == nil {
				eventsBySheet[*sheetName] = make(map[int][]client.Event)
			}
			eventsBySheet[*sheetName][day.Day()] = append(eventsBySheet[*sheetName][day.Day()], event)
		}
	}
	return eventsBySheet
}

func calendarDate(dateTime time.Time, location *time.Location) time.Time {
	year, month, day := dateTime.In(location).Date()
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}

// findNameColumn はヘッダー行から名前の列を特定します
func findNameColumn(headerValues []interface{}, name string) (string, error) {
	for i, value := range headerValues {
		if str, ok := value.(string); ok && str == name {
			return columnIndexToName(i), nil
		}
	}
	return "", fmt.Errorf("column for name %q not found in header row", name)
}

func (w *ScheduleWriter) loadSheetLayout(sheetName string) (sheetLayout, error) {
	headerRange := fmt.Sprintf("%s!%d:%d", sheetName, w.headerRow, w.headerRow)
	dateRange := fmt.Sprintf("%s!%s%d:%s100", sheetName, w.dateCol, w.headerRow+1, w.dateCol)
	request := w.service.Spreadsheets.Values.BatchGet(w.spreadsheet).Ranges(headerRange, dateRange)
	response, err := retrySheetsRequest(request.Do)
	if err != nil {
		return sheetLayout{}, fmt.Errorf("failed to read header row and date column: %w", err)
	}
	if len(response.ValueRanges) != 2 || response.ValueRanges[0] == nil || response.ValueRanges[1] == nil {
		return sheetLayout{}, fmt.Errorf("expected header row and date column in Sheets response")
	}
	headers, dates := response.ValueRanges[0].Values, response.ValueRanges[1].Values
	if len(headers) == 0 || len(headers[0]) == 0 {
		return sheetLayout{}, fmt.Errorf("header row is empty")
	}
	if len(dates) == 0 {
		return sheetLayout{}, fmt.Errorf("no data found in date column")
	}

	days := make([]int, len(dates))
	for i, row := range dates {
		if len(row) == 0 {
			continue
		}

		switch v := row[0].(type) {
		case float64:
			days[i] = int(v)
		case string:
			if day, err := strconv.Atoi(v); err == nil {
				days[i] = day
			}
		}
	}

	return sheetLayout{headers: headers[0], days: days}, nil
}

func retrySheetsRequest[T any](send func(...googleapi.CallOption) (T, error)) (T, error) {
	const maxRetries = 6
	for attempt := 0; ; attempt++ {
		response, err := send()
		apiError, ok := err.(*googleapi.Error)
		if attempt == maxRetries || !ok || apiError.Code != http.StatusTooManyRequests {
			return response, err
		}
		delay := time.Second<<attempt + rand.N(time.Second)
		log.Printf("Google Sheets API: HTTP 429 のため %s 後に再試行します（%d/%d）", delay.Round(time.Millisecond), attempt+1, maxRetries)
		time.Sleep(delay)
	}
}

// determineEventStatus はイベントの状態を判定します
func (w *ScheduleWriter) determineEventStatus(events []client.Event) string {
	if len(events) == 0 {
		return w.normalPlace
	}

	// 1. 休み判定が一つでもあるかチェック
	for _, event := range events {
		for _, holiday := range w.holidayMenus {
			if event.EventMenu == holiday {
				return "週休" // 休み判定があれば必ず"週休"を返す
			}
		}
	}

	// 2. OUTING_MENUSに該当するものがあるかチェック
	for _, event := range events {
		for _, outingMenu := range w.outingMenus {
			if event.EventMenu == outingMenu {
				return "外出"
			}
		}
	}

	return w.normalPlace
}

// columnIndexToName は0-based indexをA1記法の列名に変換します
func columnIndexToName(index int) string {
	name := ""
	index++ // 1-basedに変換（Excel/Googleスプレッドシートの列は1から始まるため）

	for index > 0 {
		index-- // 0-basedに戻す（'A'から始まるため）
		name = string('A'+byte(index%26)) + name
		index = index / 26
	}
	return name
}

func (w *ScheduleWriter) writeSchedule(sheetName string, schedules []sheetSchedule, dates syncDates) error {
	sheetMonth := w.sheetMapper.GetMonthFromSheetName(sheetName)
	if sheetMonth == nil {
		return fmt.Errorf("failed to determine month for sheet: %s", sheetName)
	}

	var layout sheetLayout
	writeBatch := func(selected []sheetSchedule) error {
		_, err := retrySheetsRequest(func(opts ...googleapi.CallOption) (*sheets.BatchUpdateValuesResponse, error) {
			if layout.headers == nil {
				refreshed, err := w.loadSheetLayout(sheetName)
				if err != nil {
					return nil, err
				}
				layout = refreshed
			}
			updates, columnErr := w.sheetUpdates(sheetName, *sheetMonth, dates, layout, selected)
			if len(updates) == 0 {
				return nil, columnErr
			}
			request := &sheets.BatchUpdateValuesRequest{ValueInputOption: "RAW", Data: updates}
			response, err := w.service.Spreadsheets.Values.BatchUpdate(w.spreadsheet, request).Do(opts...)
			if err != nil {
				if apiError, ok := err.(*googleapi.Error); ok && apiError.Code == http.StatusTooManyRequests {
					layout = sheetLayout{}
				}
				return nil, err
			}
			log.Printf("シート %s の %d セルを更新しました", sheetName, len(updates))
			return response, columnErr
		})
		return err
	}

	err := writeBatch(schedules)
	apiError, ok := err.(*googleapi.Error)
	if len(schedules) < 2 || !ok || apiError.Code != http.StatusBadRequest {
		return err
	}

	var failures []error
	for i, schedule := range schedules {
		err := writeBatch(schedules[i : i+1])
		if err == nil {
			continue
		}
		failures = append(failures, fmt.Errorf("%s: %w", schedule.name, err))
		var apiError *googleapi.Error
		remaining := len(schedules) - i - 1
		if remaining == 0 || !errors.As(err, &apiError) {
			continue
		}
		switch apiError.Code {
		case http.StatusTooManyRequests, http.StatusUnauthorized, http.StatusForbidden:
			return errors.Join(append(failures, fmt.Errorf("残り %d 件の列の更新を中断しました", remaining))...)
		}
	}
	return errors.Join(failures...)
}

func (w *ScheduleWriter) sheetUpdates(sheetName string, sheetMonth time.Time, dates syncDates, layout sheetLayout, schedules []sheetSchedule) ([]*sheets.ValueRange, error) {
	today := calendarDate(time.Now(), dates.location)
	var updates []*sheets.ValueRange
	var failures []error
	for _, schedule := range schedules {
		nameCol, err := findNameColumn(layout.headers, schedule.name)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		for i, day := range layout.days {
			if day <= 0 {
				continue
			}
			cellDate := time.Date(sheetMonth.Year(), sheetMonth.Month(), day, 0, 0, 0, 0, time.UTC)
			if cellDate.Month() != sheetMonth.Month() || cellDate.Before(dates.first) || cellDate.Before(today) || cellDate.After(dates.last) {
				continue
			}
			row := w.headerRow + i + 1
			updates = append(updates, &sheets.ValueRange{
				Range:  fmt.Sprintf("%s!%s%d", sheetName, nameCol, row),
				Values: [][]interface{}{{w.determineEventStatus(schedule.eventsByDay[day])}},
			})
		}
	}
	return updates, errors.Join(failures...)
}
