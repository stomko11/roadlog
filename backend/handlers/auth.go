package handlers

import (
	"crypto/rand"
	"encoding/hex"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"roadlog/db"
	"roadlog/models"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"
)

var jwtSecret []byte

// DataDir is where the database (and the generated JWT secret) live.
func DataDir() string {
	if p := os.Getenv("DATA_DIR"); p != "" && p != "/" {
		return p
	}
	return "/data"
}

// InitAuth loads the JWT signing key. JWT_SECRET wins when set; otherwise a random key is generated
// on first start and kept in DATA_DIR/jwt_secret. There used to be a hard-coded fallback, which is
// public in the repository, so anyone could sign their own valid token for an instance that never set
// JWT_SECRET. Switching to the generated key logs everybody out once.
func InitAuth() {
	if s := os.Getenv("JWT_SECRET"); s != "" {
		jwtSecret = []byte(s)
		return
	}
	path := filepath.Join(DataDir(), "jwt_secret")
	if b, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(b))) >= 32 {
		jwtSecret = []byte(strings.TrimSpace(string(b)))
		return
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		panic("cannot generate JWT secret: " + err.Error())
	}
	s := hex.EncodeToString(buf)
	if err := os.WriteFile(path, []byte(s+"\n"), 0o600); err != nil {
		log.Printf("warning: could not save JWT secret to %s (%v) - sessions will not survive a restart", path, err)
	}
	jwtSecret = []byte(s)
}

// RegistrationOpen: self-registration is only allowed while there is no user at all (a fresh install
// seeds an admin, so in practice it is closed) unless ALLOW_REGISTRATION=true. Everybody else is added
// by an existing user under Settings -> Users. Vehicles are shared, so an open sign-up page on a
// publicly reachable instance would hand all data to anyone who registers.
func RegistrationOpen() bool {
	switch strings.ToLower(os.Getenv("ALLOW_REGISTRATION")) {
	case "1", "true", "yes":
		return true
	}
	var count int64
	db.DB.Model(&models.User{}).Count(&count)
	return count == 0
}

// AuthConfig tells the login page what to offer.
func AuthConfig(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"registration": RegistrationOpen(), "passkeys": true})
}

func Register(c *gin.Context) {
	if !RegistrationOpen() {
		c.JSON(http.StatusForbidden, gin.H{"error": "registration is disabled - ask an existing user to add you"})
		return
	}
	var input struct {
		Name     string `json:"name" binding:"required"`
		Email    string `json:"email" binding:"required"`
		Password string `json:"password" binding:"required"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	hash, _ := bcrypt.GenerateFromPassword([]byte(input.Password), bcrypt.DefaultCost)
	user := models.User{Name: input.Name, Email: input.Email, Password: string(hash)}
	if err := db.DB.Create(&user).Error; err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": "email already registered"})
		return
	}
	c.JSON(http.StatusCreated, gin.H{"token": generateToken(user.ID), "user": user})
}

func Login(c *gin.Context) {
	var input struct {
		Email    string `json:"email" binding:"required"`
		Password string `json:"password" binding:"required"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var user models.User
	if err := db.DB.Where("email = ?", input.Email).First(&user).Error; err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid credentials"})
		return
	}
	if err := bcrypt.CompareHashAndPassword([]byte(user.Password), []byte(input.Password)); err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid credentials"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"token": generateToken(user.ID), "user": user})
}

func AuthMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		h := c.GetHeader("Authorization")
		if !strings.HasPrefix(h, "Bearer ") {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}
		token, err := jwt.Parse(h[7:], func(t *jwt.Token) (interface{}, error) { return jwtSecret, nil }, jwt.WithValidMethods([]string{"HS256"}))
		if err != nil || !token.Valid {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid token"})
			return
		}
		claims, _ := token.Claims.(jwt.MapClaims)
		uid, ok := claims["uid"].(float64)
		if !ok {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid token"})
			return
		}
		c.Set("userID", uint(uid))
		c.Next()
	}
}

func generateToken(userID uint) string {
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"uid": userID,
		"exp": time.Now().Add(30 * 24 * time.Hour).Unix(),
	})
	s, _ := token.SignedString(jwtSecret)
	return s
}
