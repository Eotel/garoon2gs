package main

import (
	"testing"

	"github.com/eotel/garoon2gs/internal/client"
)

func TestDetermineEventStatus(t *testing.T) {
	writer := &ScheduleWriter{holidayMenus: []string{"休暇", "週休"}, normalPlace: "Example Office"}

	tests := []struct {
		name          string
		events        []client.Event
		expectedValue string
	}{
		{
			name: "休暇がある場合は週休",
			events: []client.Event{
				{EventMenu: "イベント"},
				{EventMenu: "休暇"},
				{EventMenu: "ミーティング"},
			},
			expectedValue: "週休",
		},
		{
			name: "週休がある場合は週休",
			events: []client.Event{
				{EventMenu: "イベント"},
				{EventMenu: "週休"},
				{EventMenu: "ミーティング"},
			},
			expectedValue: "週休",
		},
		{
			name: "休暇も週休もない場合は設定した通常勤務地",
			events: []client.Event{
				{EventMenu: "イベント"},
				{EventMenu: "ミーティング"},
			},
			expectedValue: "Example Office",
		},
		{
			name:          "イベントがない場合は設定した通常勤務地",
			events:        []client.Event{},
			expectedValue: "Example Office",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := writer.determineEventStatus(tt.events)
			if result != tt.expectedValue {
				t.Errorf("expected %s but got %s", tt.expectedValue, result)
			}
		})
	}
}

func TestFindNameColumn(t *testing.T) {
	tests := []struct {
		name         string
		headerValues []interface{}
		expectedCol  string
		expectError  bool
	}{
		{
			name:         "名前が見つかる場合",
			headerValues: []interface{}{"DATE", "DoW", "予定", "Example A"},
			expectedCol:  "D",
			expectError:  false,
		},
		{
			name:         "名前が見つからない場合",
			headerValues: []interface{}{"DATE", "DoW", "予定", "Example B"},
			expectedCol:  "",
			expectError:  true,
		},
		{
			name:         "空のヘッダー",
			headerValues: []interface{}{},
			expectedCol:  "",
			expectError:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			col, err := findNameColumn(tt.headerValues, "Example A")

			if tt.expectError {
				if err == nil {
					t.Error("expected error but got none")
				}
				return
			}

			if err != nil {
				t.Errorf("unexpected error: %v", err)
				return
			}

			if col != tt.expectedCol {
				t.Errorf("expected column %s but got %s", tt.expectedCol, col)
			}
		})
	}
}
