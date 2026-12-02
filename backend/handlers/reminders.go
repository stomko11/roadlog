package handlers

import (
	"net/http"
	"roadlog/db"
	"roadlog/models"
	"time"

	"github.com/gin-gonic/gin"
)

func GetReminders(c *gin.Context) {
	var items []models.Reminder
	db.DB.Where("vehicle_id = ?", c.Param("id")).Order("done asc, due_date asc").Find(&items)
	c.JSON(http.StatusOK, items)
}

func CreateReminder(c *gin.Context) {
	var r models.Reminder
	if err := c.ShouldBindJSON(&r); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	r.VehicleID = parseUint(c.Param("id"))
	db.DB.Create(&r)
	AuditLog(c, "create", "reminder", r.ID, r.Title)
	c.JSON(http.StatusCreated, r)
}

func UpdateReminder(c *gin.Context) {
	var r models.Reminder
	if err := db.DB.First(&r, c.Param("id")).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	var input models.Reminder
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	db.DB.Model(&r).Updates(map[string]interface{}{
		"title": input.Title, "due_date": input.DueDate, "due_odometer": input.DueOdometer,
		"repeat_months": input.RepeatMonths, "repeat_km": input.RepeatKm, "notes": input.Notes,
		"notify_km_before": input.NotifyKmBefore, "notified_at": nil,
	})
	db.DB.First(&r, r.ID)
	AuditLog(c, "update", "reminder", r.ID, r.Title)
	c.JSON(http.StatusOK, r)
}

func DeleteReminder(c *gin.Context) {
	id := parseUint(c.Param("id"))
	db.DB.Delete(&models.Reminder{}, id)
	AuditLog(c, "delete", "reminder", id, "")
	c.Status(http.StatusNoContent)
}

func MarkReminderDone(c *gin.Context) {
	var r models.Reminder
	if err := db.DB.First(&r, c.Param("id")).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	now := time.Now()
	db.DB.Model(&r).Updates(map[string]interface{}{"done": true, "done_date": now})

	// Next occurrence, unless ?next=false (used when a new service expense already creates the next
	// reminder itself). It counts from when the job was done - today and the current odometer - not
	// from the old due date/km, so "every 12 months or 20 000 km, whichever comes first" stays true
	// when a service is done early or late.
	if c.Query("next") != "false" && (r.RepeatMonths > 0 || r.RepeatKm > 0) {
		next := models.Reminder{
			VehicleID: r.VehicleID, Title: r.Title, Notes: r.Notes,
			RepeatMonths: r.RepeatMonths, RepeatKm: r.RepeatKm, NotifyKmBefore: r.NotifyKmBefore,
			NotifyDaysBefore: r.NotifyDaysBefore,
		}
		if r.RepeatMonths > 0 {
			nd := now.AddDate(0, r.RepeatMonths, 0)
			next.DueDate = &nd
		}
		if r.RepeatKm > 0 {
			base := CurrentOdometer(r.VehicleID)
			if base == 0 && r.DueOdometer != nil {
				base = *r.DueOdometer
			}
			if base > 0 {
				no := base + r.RepeatKm
				next.DueOdometer = &no
			}
		}
		db.DB.Create(&next)
	}
	AuditLog(c, "done", "reminder", r.ID, r.Title)
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// CurrentOdometer is the highest reading known for a vehicle, from fill-ups and from expenses.
func CurrentOdometer(vehicleID uint) float64 {
	var a, b float64
	db.DB.Model(&models.Fillup{}).Where("vehicle_id = ?", vehicleID).Select("COALESCE(MAX(odometer),0)").Scan(&a)
	db.DB.Model(&models.Expense{}).Where("vehicle_id = ? AND odometer IS NOT NULL", vehicleID).Select("COALESCE(MAX(odometer),0)").Scan(&b)
	if b > a {
		return b
	}
	return a
}

// kmWindow: how close to DueOdometer a reminder counts as due (NotifyKmBefore, default 1000).
func kmWindow(r models.Reminder) float64 {
	if r.NotifyKmBefore > 0 {
		return r.NotifyKmBefore
	}
	return 1000
}

// ReminderDueByKm reports whether a km-based reminder is due soon (or overdue) and how many km are left.
func ReminderDueByKm(r models.Reminder) (bool, float64, float64) {
	if r.DueOdometer == nil {
		return false, 0, 0
	}
	cur := CurrentOdometer(r.VehicleID)
	if cur == 0 {
		return false, 0, 0
	}
	left := *r.DueOdometer - cur
	return left <= kmWindow(r), left, cur
}
