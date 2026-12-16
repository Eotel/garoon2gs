package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/eotel/garoon2gs/internal/client"
	"github.com/eotel/garoon2gs/internal/mapping"
	"github.com/joho/godotenv"
	"google.golang.org/api/option"
	"google.golang.org/api/sheets/v4"
)

// Version information (set during build)
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func main() {
	// コマンドラインオプションの設定
	showVersion := flag.Bool("version", false, "バージョン情報を表示")
	flag.Parse()

	// バージョン情報の表示
	if *showVersion {
		fmt.Printf("Garoon2GS version %s, commit %s, built at %s\n", version, commit, date)
		return
	}

	configDir, err := client.GetConfigDir()
	if err != nil {
		log.Fatal("設定ディレクトリの取得に失敗しました:", err)
	}

	if err := godotenv.Load(filepath.Join(configDir, ".env")); err != nil {
		log.Println("Warning: .env ファイルが見つかりませんでした。")
	}

	// 必須の環境変数を検証
	if err := validateRequiredEnv(); err != nil {
		log.Fatal(err)
	}

	// クライアントの設定を読み込み
	config, err := client.LoadConfig()
	if err != nil {
		log.Fatal("設定の読み込みに失敗しました:", err)
	}

	// Garoonクライアントの初期化
	garoonClient, err := client.NewClient(config)
	if err != nil {
		log.Fatal("Garoonクライアントの初期化に失敗しました:", err)
	}

	// ユーザーマッピングの読み込み
	userMappings, err := mapping.LoadUserMapping(configDir)
	if err != nil {
		log.Fatal("ユーザーマッピングの読み込みに失敗しました:", err)
	}

	// Google Sheets APIクライアントの初期化
	ctx := context.Background()
	sheetsService, err := sheets.NewService(ctx,
		option.WithCredentialsFile(filepath.Join(configDir, os.Getenv("GOOGLE_SERVICE_ACCOUNT_FILE"))),
		option.WithScopes(sheets.SpreadsheetsScope))
	if err != nil {
		log.Fatal("Google Sheetsクライアントの初期化に失敗しました:", err)
	}

	writer, err := NewScheduleWriter(sheetsService, os.Getenv("SPREADSHEET_ID"))
	if err != nil {
		log.Fatal("スケジュール書き込みの初期化に失敗しました:", err)
	}

	// 期間の設定
	startDate, endDate := calculateDateRange()
	log.Printf("取得期間: %s から %s まで", startDate.Format("2006-01-02"), endDate.Format("2006-01-02"))

	var schedules []userSchedule
	for _, userMapping := range userMappings {
		log.Printf("ユーザーID %s の予定を取得します", userMapping.UserID)

		events, err := garoonClient.FetchEvents(startDate, endDate, userMapping.UserID)
		if err != nil {
			log.Printf("警告: ユーザーID %s の予定取得に失敗しました: %v", userMapping.UserID, err)
			continue
		}

		if len(events) == 0 {
			log.Printf("ユーザーID %s の予定は0件でした", userMapping.UserID)
			continue
		}

		schedules = append(schedules, userSchedule{name: userMapping.HeaderName, events: events})
		log.Printf("ユーザーID %s の予定を取得しました（%d件）", userMapping.UserID, len(events))
	}
	if err := writer.SaveToSheet(schedules, startDate, endDate); err != nil {
		log.Printf("警告: 一部の予定を書き込めませんでした: %v", err)
	}
}

// validateRequiredEnv は必須の環境変数を検証します
func validateRequiredEnv() error {
	required := map[string]string{
		"GAROON_BASE_URL":             os.Getenv("GAROON_BASE_URL"),
		"GAROON_USERNAME":             os.Getenv("GAROON_USERNAME"),
		"GAROON_PASSWORD":             os.Getenv("GAROON_PASSWORD"),
		"SPREADSHEET_ID":              os.Getenv("SPREADSHEET_ID"),
		"GOOGLE_SERVICE_ACCOUNT_FILE": os.Getenv("GOOGLE_SERVICE_ACCOUNT_FILE"),
		"USER_MAPPING_PATH":           os.Getenv("USER_MAPPING_PATH"),
	}

	var missingVars []string
	for key, value := range required {
		if value == "" {
			missingVars = append(missingVars, key)
		}
	}

	if len(missingVars) > 0 {
		return fmt.Errorf("必須の環境変数が設定されていません: %v", missingVars)
	}
	return nil
}

// calculateDateRange は取得対象の期間を計算します
func calculateDateRange() (time.Time, time.Time) {
	now := time.Now()
	startDate := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.Local)

	endYear, endMonth := now.Year(), now.Month()+3
	if endMonth > 12 {
		endYear++
		endMonth = endMonth - 12
	}
	endDate := time.Date(endYear, endMonth+1, 1, 0, 0, 0, 0, time.Local).Add(-time.Second)

	return startDate, endDate
}
