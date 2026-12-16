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
	layouts      map[string]sheetLayout
	headerRow    int
	dateCol      string
	holidayMenus []string
	outingMenus  []string
	normalPlace  string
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
		layouts:      make(map[string]sheetLayout),
		headerRow:    headerRow,
		dateCol:      dateCol,
		holidayMenus: holidayMenus,
		outingMenus:  outingMenus,
		normalPlace:  normalPlace,
	}, nil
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
	if layout, ok := w.layouts[sheetName]; ok {
		return layout, nil
	}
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

	layout := sheetLayout{headers: headers[0], days: days}
	w.layouts[sheetName] = layout
	return layout, nil
}

func retrySheetsRequest[T any](send func(...googleapi.CallOption) (T, error)) (T, error) {
	const maxRetries = 6
	for attempt := 0; ; attempt++ {
		response, err := send()
		var apiError *googleapi.Error
		if attempt == maxRetries || !errors.As(err, &apiError) || apiError.Code != http.StatusTooManyRequests {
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
		// 予定がない場合は通常の勤務地を返す
		return "渋谷"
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

	// 3. それ以外の場合は "渋谷" を返す
	return "渋谷"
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

func (w *ScheduleWriter) writeSchedule(sheetName, userName string, monthlyEvents map[int][]client.Event) error {
	layout, err := w.loadSheetLayout(sheetName)
	if err != nil {
		return err
	}

	nameCol, err := findNameColumn(layout.headers, userName)
	if err != nil {
		return err
	}

	// 現在の日付を取得
	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)

	sheetMonth := w.sheetMapper.GetMonthFromSheetName(sheetName)
	if sheetMonth == nil {
		return fmt.Errorf("failed to determine month for sheet: %s", sheetName)
	}

	log.Printf("Sheet %s corresponds to month: %s", sheetName, sheetMonth.Format("2006-01"))

	// 更新内容を準備
	var updates []*sheets.ValueRange

	// 各日付に対して処理
	for i, day := range layout.days {
		if day <= 0 {
			continue
		}

		// このシートのこの日の日付を計算
		cellDate := time.Date(sheetMonth.Year(), sheetMonth.Month(), day, 0, 0, 0, 0, time.Local)

		// 過去の日付はスキップ
		if cellDate.Before(today) {
			log.Printf("Skipping past date: %s (before today: %s)", cellDate.Format("2006-01-02"), today.Format("2006-01-02"))
			continue
		}

		// 該当行の行番号を計算
		rowNum := w.headerRow + i + 1

		// イベントの状態を判定
		var status string
		if events, exists := monthlyEvents[day]; exists {
			status = w.determineEventStatus(events)
		} else {
			// イベントがない日は通常勤務（渋谷）
			status = w.normalPlace
		}

		// 更新を追加
		updateRange := fmt.Sprintf("%s!%s%d", sheetName, nameCol, rowNum)
		updates = append(updates, &sheets.ValueRange{
			Range:  updateRange,
			Values: [][]interface{}{{status}},
		})
	}

	if len(updates) > 0 {
		log.Printf("Attempting to write %d updates to sheet %s", len(updates), sheetName)

		// バッチ更新を実行（OVERWRITE指定で既存の値を上書き）
		req := &sheets.BatchUpdateValuesRequest{
			ValueInputOption: "RAW",
			Data:             updates,
		}
		request := w.service.Spreadsheets.Values.BatchUpdate(w.spreadsheet, req)
		_, err = retrySheetsRequest(request.Do)
		if err != nil {
			return fmt.Errorf("failed to update values: %w", err)
		}
		log.Printf("Successfully wrote updates to sheet %s", sheetName)
	} else {
		log.Printf("No updates to write for sheet %s (all dates are in the past)", sheetName)
	}

	return nil
}
