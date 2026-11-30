package handlers

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"roadlog/db"
	"roadlog/models"

	"github.com/gin-gonic/gin"
)

// Receipt photos (or PDFs) attached to a fill-up or an expense. Files live in DATA_DIR/attachments
// under their numeric id; the database only keeps the metadata. They are not part of the JSON backup.

const maxAttachmentBytes = 10 << 20

var allowedAttachmentTypes = map[string]bool{
	"image/jpeg": true, "image/png": true, "image/webp": true, "image/heic": true, "image/heif": true,
	"application/pdf": true,
}

func attachmentDir() string { return filepath.Join(DataDir(), "attachments") }

func attachmentPath(id uint) string {
	return filepath.Join(attachmentDir(), strconv.FormatUint(uint64(id), 10))
}

func validOwner(ownerType string, ownerID uint) bool {
	switch ownerType {
	case "fillup":
		var n int64
		db.DB.Model(&models.Fillup{}).Where("id = ?", ownerID).Count(&n)
		return n > 0
	case "expense":
		var n int64
		db.DB.Model(&models.Expense{}).Where("id = ?", ownerID).Count(&n)
		return n > 0
	}
	return false
}

// GET /attachments?type=fillup&id=12
func ListAttachments(c *gin.Context) {
	var rows []models.Attachment
	db.DB.Where("owner_type = ? AND owner_id = ?", c.Query("type"), parseUint(c.Query("id"))).Order("created_at asc").Find(&rows)
	c.JSON(http.StatusOK, rows)
}

// GET /attachments/counts -> {"fillup":{"12":1},"expense":{"3":2}} so lists can show a paperclip.
func AttachmentCounts(c *gin.Context) {
	type row struct {
		OwnerType string
		OwnerID   uint
		N         int
	}
	var rows []row
	db.DB.Model(&models.Attachment{}).Select("owner_type, owner_id, count(*) as n").Group("owner_type, owner_id").Scan(&rows)
	out := map[string]map[string]int{"fillup": {}, "expense": {}}
	for _, r := range rows {
		if out[r.OwnerType] == nil {
			out[r.OwnerType] = map[string]int{}
		}
		out[r.OwnerType][strconv.FormatUint(uint64(r.OwnerID), 10)] = r.N
	}
	c.JSON(http.StatusOK, out)
}

// POST /attachments?type=fillup&id=12  (multipart field "file")
func UploadAttachment(c *gin.Context) {
	ownerType, ownerID := c.Query("type"), parseUint(c.Query("id"))
	if !validOwner(ownerType, ownerID) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "unknown fill-up or expense"})
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxAttachmentBytes+(1<<20))
	file, hdr, err := c.Request.FormFile("file")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no file (max 10 MB)"})
		return
	}
	defer file.Close()
	head := make([]byte, 512)
	n, _ := io.ReadFull(file, head)
	mime := http.DetectContentType(head[:n])
	if mime == "application/octet-stream" {
		// HEIC is not sniffed by Go; trust the declared type only for HEIC/HEIF.
		if ct := hdr.Header.Get("Content-Type"); ct == "image/heic" || ct == "image/heif" {
			mime = ct
		}
	}
	if !allowedAttachmentTypes[mime] {
		c.JSON(http.StatusBadRequest, gin.H{"error": "only photos (JPEG, PNG, WebP, HEIC) and PDF are accepted"})
		return
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if err := os.MkdirAll(attachmentDir(), 0o755); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	name := filepath.Base(hdr.Filename)
	if len(name) > 120 {
		name = name[len(name)-120:]
	}
	row := models.Attachment{OwnerType: ownerType, OwnerID: ownerID, Filename: name, Mime: mime}
	if err := db.DB.Create(&row).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	out, err := os.OpenFile(attachmentPath(row.ID), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		db.DB.Delete(&row)
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	size, err := io.Copy(out, io.LimitReader(file, maxAttachmentBytes+1))
	out.Close()
	if err != nil || size > maxAttachmentBytes {
		os.Remove(attachmentPath(row.ID))
		db.DB.Delete(&row)
		c.JSON(http.StatusBadRequest, gin.H{"error": "file too large (max 10 MB)"})
		return
	}
	db.DB.Model(&row).Update("size", size)
	row.Size = size
	AuditLog(c, "create", "attachment", row.ID, ownerType+" "+strconv.FormatUint(uint64(ownerID), 10)+": "+name)
	c.JSON(http.StatusCreated, row)
}

// GET /attachments/:id/file
func GetAttachmentFile(c *gin.Context) {
	var row models.Attachment
	if err := db.DB.First(&row, parseUint(c.Param("id"))).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	c.Header("Content-Type", row.Mime)
	c.Header("Content-Disposition", "inline; filename=\""+strings.ReplaceAll(row.Filename, "\"", "")+"\"")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Cache-Control", "private, max-age=86400")
	c.File(attachmentPath(row.ID))
}

// DELETE /attachments/:id
func DeleteAttachment(c *gin.Context) {
	var row models.Attachment
	if err := db.DB.First(&row, parseUint(c.Param("id"))).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	os.Remove(attachmentPath(row.ID))
	db.DB.Delete(&row)
	AuditLog(c, "delete", "attachment", row.ID, row.Filename)
	c.Status(http.StatusNoContent)
}

// deleteAttachmentsFor removes the files of fill-ups / expenses that are being deleted.
func deleteAttachmentsFor(ownerType string, ids []uint) {
	if len(ids) == 0 {
		return
	}
	var rows []models.Attachment
	db.DB.Where("owner_type = ? AND owner_id IN ?", ownerType, ids).Find(&rows)
	for _, r := range rows {
		os.Remove(attachmentPath(r.ID))
	}
	db.DB.Where("owner_type = ? AND owner_id IN ?", ownerType, ids).Delete(&models.Attachment{})
}
