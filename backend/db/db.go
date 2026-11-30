package db

import (
	"os"
	"path/filepath"
	"roadlog/models"

	"github.com/glebarez/sqlite"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
)

var DB *gorm.DB

func Init() {
	path := "/data/roadlog.db"
	if p := os.Getenv("DATA_DIR"); p != "" && p != "/" {
		path = p + "/roadlog.db"
	}
	os.MkdirAll(filepath.Dir(path), 0o755)
	var err error
	// Pure-Go SQLite (no cgo): one static binary for amd64, arm64 and arm32.
	// _time_format=sqlite writes dates as "2006-01-02 15:04:05.999999999-07:00", the same text
	// the previous cgo driver wrote, so date filters keep matching existing databases.
	DB, err = gorm.Open(sqlite.Open(path+"?_time_format=sqlite"), &gorm.Config{})
	if err != nil {
		panic("failed to connect database")
	}
	DB.AutoMigrate(&models.User{}, &models.Vehicle{}, &models.Fillup{}, &models.Expense{}, &models.UserPreference{}, &models.Station{}, &models.VehicleEVCC{}, &models.Reminder{}, &models.NotificationConfig{}, &models.AuditEntry{}, &models.BackupConfig{}, &models.Passkey{}, &models.Attachment{})
	seedAdmin()
}

func seedAdmin() {
	var count int64
	DB.Model(&models.User{}).Count(&count)
	if count == 0 {
		hash, _ := bcrypt.GenerateFromPassword([]byte("roadlog"), bcrypt.DefaultCost)
		DB.Create(&models.User{Name: "Admin", Email: "admin@roadlog.local", Password: string(hash)})
	}
}
