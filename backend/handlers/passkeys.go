package handlers

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"roadlog/db"
	"roadlog/models"

	"github.com/gin-gonic/gin"
	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
)

// Passkeys (WebAuthn). Browsers only allow them on HTTPS (or http://localhost) and bind every passkey to
// the domain it was created on. The relying party is taken from ROADLOG_URL when set
// (e.g. https://roadlog.example.com), otherwise from the request itself - Host / X-Forwarded-Host and
// X-Forwarded-Proto, which is what a reverse proxy such as Cloudflare sends.

type passkeyUser struct {
	u     models.User
	creds []webauthn.Credential
}

func (p *passkeyUser) WebAuthnID() []byte                         { return []byte(p.u.PasskeyHandle) }
func (p *passkeyUser) WebAuthnName() string                       { return p.u.Email }
func (p *passkeyUser) WebAuthnDisplayName() string                { return p.u.Name }
func (p *passkeyUser) WebAuthnCredentials() []webauthn.Credential { return p.creds }

func loadPasskeyUser(u models.User) *passkeyUser {
	pu := &passkeyUser{u: u}
	var rows []models.Passkey
	db.DB.Where("user_id = ?", u.ID).Find(&rows)
	for _, r := range rows {
		var cr webauthn.Credential
		if json.Unmarshal([]byte(r.Data), &cr) == nil {
			pu.creds = append(pu.creds, cr)
		}
	}
	return pu
}

// The user handle stored in each passkey. Random rather than the numeric user id, so a deleted and
// re-created account can never inherit somebody else's passkeys.
func ensurePasskeyHandle(u *models.User) error {
	if u.PasskeyHandle != "" {
		return nil
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	u.PasskeyHandle = hex.EncodeToString(b)
	return db.DB.Model(&models.User{}).Where("id = ?", u.ID).Update("passkey_handle", u.PasskeyHandle).Error
}

func relyingParty(c *gin.Context) (*webauthn.WebAuthn, error) {
	var origin string
	if v := strings.TrimSpace(os.Getenv("ROADLOG_URL")); v != "" {
		origin = strings.TrimRight(v, "/")
	} else {
		proto := c.GetHeader("X-Forwarded-Proto")
		if proto == "" {
			proto = "http"
			if c.Request.TLS != nil {
				proto = "https"
			}
		}
		host := c.GetHeader("X-Forwarded-Host")
		if host == "" {
			host = c.Request.Host
		}
		origin = strings.Split(proto, ",")[0] + "://" + strings.Split(host, ",")[0]
	}
	u, err := url.Parse(origin)
	if err != nil || u.Hostname() == "" {
		return nil, errors.New("cannot work out this server's address - set ROADLOG_URL")
	}
	return webauthn.New(&webauthn.Config{
		RPID:          u.Hostname(),
		RPDisplayName: "Roadlog",
		RPOrigins:     []string{u.Scheme + "://" + u.Host},
	})
}

// Ceremony state between begin and finish, kept server-side for 5 minutes under a random id.
type pkSession struct {
	data    webauthn.SessionData
	userID  uint
	expires time.Time
}

var (
	pkMu       sync.Mutex
	pkSessions = map[string]pkSession{}
)

func putPkSession(s pkSession) (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	id := base64.RawURLEncoding.EncodeToString(b)
	pkMu.Lock()
	defer pkMu.Unlock()
	now := time.Now()
	for k, v := range pkSessions {
		if now.After(v.expires) {
			delete(pkSessions, k)
		}
	}
	if len(pkSessions) > 1000 {
		return "", errors.New("too many pending passkey requests, try again in a few minutes")
	}
	s.expires = now.Add(5 * time.Minute)
	pkSessions[id] = s
	return id, nil
}

func takePkSession(id string) (pkSession, bool) {
	pkMu.Lock()
	defer pkMu.Unlock()
	s, ok := pkSessions[id]
	delete(pkSessions, id)
	if !ok || time.Now().After(s.expires) {
		return pkSession{}, false
	}
	return s, true
}

func currentUser(c *gin.Context) (models.User, bool) {
	var u models.User
	id, _ := c.Get("userID")
	if err := db.DB.First(&u, id).Error; err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unknown user"})
		return u, false
	}
	return u, true
}

// --- managing your own passkeys (logged in) ---

func ListPasskeys(c *gin.Context) {
	uid, _ := c.Get("userID")
	var rows []models.Passkey
	db.DB.Where("user_id = ?", uid).Order("created_at asc").Find(&rows)
	c.JSON(http.StatusOK, rows)
}

func PasskeyRegisterBegin(c *gin.Context) {
	u, ok := currentUser(c)
	if !ok {
		return
	}
	if err := ensurePasskeyHandle(&u); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	w, err := relyingParty(c)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	pu := loadPasskeyUser(u)
	creation, sess, err := w.BeginRegistration(pu,
		webauthn.WithResidentKeyRequirement(protocol.ResidentKeyRequirementRequired),
		webauthn.WithAuthenticatorSelection(protocol.AuthenticatorSelection{
			ResidentKey:      protocol.ResidentKeyRequirementRequired,
			UserVerification: protocol.VerificationPreferred,
		}),
		webauthn.WithExclusions(webauthn.Credentials(pu.creds).CredentialDescriptors()),
	)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	id, err := putPkSession(pkSession{data: *sess, userID: u.ID})
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"session": id, "options": creation})
}

func PasskeyRegisterFinish(c *gin.Context) {
	u, ok := currentUser(c)
	if !ok {
		return
	}
	s, ok := takePkSession(c.Query("session"))
	if !ok || s.userID != u.ID {
		c.JSON(http.StatusBadRequest, gin.H{"error": "passkey request expired, try again"})
		return
	}
	w, err := relyingParty(c)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	cred, err := w.FinishRegistration(loadPasskeyUser(u), s.data, c.Request)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "passkey was not accepted: " + protocolErr(err)})
		return
	}
	data, _ := json.Marshal(cred)
	name := strings.TrimSpace(c.Query("name"))
	if name == "" {
		name = "Passkey"
	}
	if len(name) > 60 {
		name = name[:60]
	}
	row := models.Passkey{UserID: u.ID, Name: name, CredentialID: base64.RawURLEncoding.EncodeToString(cred.ID), Data: string(data)}
	if err := db.DB.Create(&row).Error; err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": "this passkey is already registered"})
		return
	}
	AuditLog(c, "create", "passkey", row.ID, "Passkey "+name)
	c.JSON(http.StatusCreated, row)
}

func RenamePasskey(c *gin.Context) {
	uid, _ := c.Get("userID")
	var in struct {
		Name string `json:"name" binding:"required"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || strings.TrimSpace(in.Name) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name is required"})
		return
	}
	name := strings.TrimSpace(in.Name)
	if len(name) > 60 {
		name = name[:60]
	}
	res := db.DB.Model(&models.Passkey{}).Where("id = ? AND user_id = ?", c.Param("id"), uid).Update("name", name)
	if res.RowsAffected == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "passkey not found"})
		return
	}
	AuditLog(c, "update", "passkey", 0, "Passkey renamed to "+name)
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func DeletePasskey(c *gin.Context) {
	uid, _ := c.Get("userID")
	res := db.DB.Where("id = ? AND user_id = ?", c.Param("id"), uid).Delete(&models.Passkey{})
	if res.RowsAffected == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "passkey not found"})
		return
	}
	AuditLog(c, "delete", "passkey", 0, "Passkey removed")
	c.Status(http.StatusNoContent)
}

// --- signing in with a passkey (public) ---

func PasskeyLoginBegin(c *gin.Context) {
	w, err := relyingParty(c)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	assertion, sess, err := w.BeginDiscoverableLogin(webauthn.WithUserVerification(protocol.VerificationPreferred))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	id, err := putPkSession(pkSession{data: *sess})
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"session": id, "options": assertion})
}

func PasskeyLoginFinish(c *gin.Context) {
	s, ok := takePkSession(c.Query("session"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "passkey request expired, try again"})
		return
	}
	w, err := relyingParty(c)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var found models.User
	handler := func(rawID, userHandle []byte) (webauthn.User, error) {
		var u models.User
		if len(userHandle) == 0 || db.DB.Where("passkey_handle = ?", string(userHandle)).First(&u).Error != nil {
			return nil, errors.New("unknown passkey")
		}
		found = u
		return loadPasskeyUser(u), nil
	}
	cred, err := w.FinishDiscoverableLogin(handler, s.data, c.Request)
	if err != nil || found.ID == 0 {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "passkey not recognised - it may have been removed in Settings"})
		return
	}
	// Keep the sign counter and flags current, and note when the passkey was last used.
	var row models.Passkey
	if db.DB.Where("user_id = ? AND credential_id = ?", found.ID, base64.RawURLEncoding.EncodeToString(cred.ID)).First(&row).Error == nil {
		var old webauthn.Credential
		_ = json.Unmarshal([]byte(row.Data), &old)
		if bytes.Equal(old.ID, cred.ID) {
			data, _ := json.Marshal(cred)
			now := time.Now()
			db.DB.Model(&row).Updates(map[string]interface{}{"data": string(data), "last_used_at": &now})
		}
	}
	c.JSON(http.StatusOK, gin.H{"token": generateToken(found.ID), "user": found})
}

func protocolErr(err error) string {
	var pe *protocol.Error
	if errors.As(err, &pe) && pe.DevInfo != "" {
		return pe.Details + " (" + pe.DevInfo + ")"
	}
	return err.Error()
}
