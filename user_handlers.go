package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

func getUserIdentifier(c *gin.Context) string {
	// cookie มาก่อน (ระบบใหม่) แล้วค่อย Bearer (compat กับ client รุ่นเก่า)
	if token := sessionTokenFromRequest(c); token != "" {
		return "user:" + token
	}
	deviceID := strings.TrimSpace(c.GetHeader("X-Device-ID"))
	if deviceID == "" {
		deviceID = strings.TrimSpace(c.GetHeader("X-Device-UUID"))
	}
	if deviceID != "" && deviceID != "null" && deviceID != "undefined" {
		return "device:" + deviceID
	}
	clientIP := c.ClientIP()
	if clientIP != "" {
		return "ip:" + clientIP
	}
	return "anonymous"
}

func handleGoogleAuth(c *gin.Context) {
	var body struct {
		Token string `json:"token"`
	}
	if err := c.BindJSON(&body); err != nil || strings.TrimSpace(body.Token) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "ข้อมูลไม่ถูกต้อง"})
		return
	}

	// ตรวจ Google ID token จริง (ไม่เชื่อ token ดิบจาก client)
	sub, name, err := verifyGoogleIDToken(c.Request.Context(), strings.TrimSpace(body.Token))
	if err != nil {
		logInfof("❌ Google auth verify ล้มเหลว: %v", err)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "ยืนยันตัวตน Google ไม่สำเร็จ"})
		return
	}

	// ออก session token ของเราเอง ผูกกับ google sub
	sess := make([]byte, 32)
	if _, err := rand.Read(sess); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "สร้าง session ไม่สำเร็จ"})
		return
	}
	sessionToken := hex.EncodeToString(sess)
	userKey := "user:g:" + sub
	if GlobalDB != nil {
		GlobalDB.SaveUserSession(sessionToken, sub)
	}

	var favs []int
	if GlobalDB != nil {
		favs = GlobalDB.GetUserFavorites(userKey)
	} else {
		favs = []int{}
	}

	logInfof("✅ Google login สำเร็จ [%s]: %s", userKey, name)
	// แผนข้อ 10: ออก session เป็น cookie (HttpOnly) แทนการคืน token ใน body
	// -> XSS อ่าน token ไม่ได้ และ server รู้ว่าใคร login อยู่จาก cookie เอง
	setSessionCookie(c, sessionToken)
	c.JSON(http.StatusOK, gin.H{
		"username":      name,
		"favs":          favs,
		"authenticated": true,
	})
}

// handleAuthSession — ยกระดับ session เดิม (ที่เก็บใน localStorage) เป็น cookie
// ใช้ตอน deploy ระบบ cookie: ผู้ใช้ที่ login ค้างจากรุ่นก่อนยังมี Bearer token
// -> ให้ยิง endpoint นี้ 1 ครั้ง แล้วลบ token ออกจาก localStorage ฝั่ง client
func handleAuthSession(c *gin.Context) {
	token := sessionTokenFromRequest(c)
	if token == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "ยังไม่มี session"})
		return
	}
	if GlobalDB == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "ฐานข้อมูลไม่พร้อม"})
		return
	}
	sub := GlobalDB.GetSessionSub(token)
	if sub == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "session ไม่ถูกต้องหรือหมดอายุ"})
		return
	}
	setSessionCookie(c, token)
	logInfof("🔄 ยกระดับ session เป็น cookie สำเร็จ [%s]", "user:g:"+sub)
	c.JSON(http.StatusOK, gin.H{
		"authenticated": true,
		"sub":           sub,
	})
}

// handleAuthLogout — ลบ session + ล้าง cookie (ฝั่ง client แค่ล้าง localStorage
// เดิมทำให้ token ยังใช้ได้ต่อ = ออกจากระบบไม่สมบูรณ์)
func handleAuthLogout(c *gin.Context) {
	token := sessionTokenFromRequest(c)
	if token != "" && GlobalDB != nil {
		GlobalDB.DeleteUserSession(token)
	}
	clearSessionCookie(c)
	logInfof("👋 ออกจากระบบ (ลบ session แล้ว)")
	c.JSON(http.StatusOK, gin.H{"status": "logged_out"})
}

// googleClaims — claim ที่ tokeninfo ของ Google คืนมา (subset ที่เราใช้)
type googleClaims struct {
	Sub           string `json:"sub"`
	Aud           string `json:"aud"`
	Iss           string `json:"iss"`
	Name          string `json:"name"`
	Email         string `json:"email"`
	EmailVerified string `json:"email_verified"`
}

// validateGoogleClaims — ตรวจ claim ของ Google ID token
// clientID ว่าง = ยังไม่ตั้ง GOOGLE_CLIENT_ID (dev/local) -> ข้าม aud แต่ยังบังคับ
// sub/iss/email_verified เพราะสองอย่างนั้นไม่มีเหตุผลให้ปิดใน env ไหนเลย
func validateGoogleClaims(claims googleClaims, clientID string) error {
	if strings.TrimSpace(claims.Sub) == "" {
		return fmt.Errorf("token ไม่มี sub")
	}
	switch claims.Iss {
	case "accounts.google.com", "https://accounts.google.com":
	default:
		return fmt.Errorf("issuer ไม่ใช่ของ Google: %q", claims.Iss)
	}
	if clientID != "" && claims.Aud != clientID {
		return fmt.Errorf("aud ไม่ตรง client id ของเรา")
	}
	// tokeninfo คืน email_verified เป็น string ("true"/"false") — token ที่
	// ไม่ผ่านการยืนยันอีเมลต้องไม่สร้างบัญชีให้ (อีเมลอาจไม่ใช่ของเจ้าของ token)
	if claims.EmailVerified != "" && claims.EmailVerified != "true" {
		return fmt.Errorf("email_verified=%q — อีเมลยังไม่ได้รับการยืนยัน", claims.EmailVerified)
	}
	return nil
}

// logAuthConfigWarnings — บอกตอน boot ว่า auth จะทำงานโหมดไหน
// เงียบเกินไปคือปัญหา: SMTP ว่างทำให้สมัครสมาชิกไม่ได้ (503 by design)
// และ GOOGLE_CLIENT_ID ว่างทำให้ตรวจ aud ของ Google token ไม่ได้
func logAuthConfigWarnings() {
	if strings.TrimSpace(os.Getenv("SMTP_HOST")) == "" {
		logInfoln("⚠️ auth: SMTP_HOST ว่าง -> สมัครสมาชิก/รีเซ็ตรหัสผ่านจะตอบ 503 email_unavailable (ไม่ใช่ bug)")
	}
	if strings.TrimSpace(os.Getenv("GOOGLE_CLIENT_ID")) == "" {
		logInfoln("⚠️ auth: GOOGLE_CLIENT_ID ว่าง -> ไม่ตรวจ aud ของ Google ID token (ตั้งก่อนขึ้น production)")
	}
	if !envBool("AUTH_REQUIRE_VERIFIED", true) {
		logInfoln("⚠️ auth: AUTH_REQUIRE_VERIFIED=false -> อนุญาต login ก่อนยืนยันอีเมล (ใช้เฉพาะ environment ทดสอบ)")
	}
}

// verifyGoogleIDToken ตรวจ ID token กับ Google แล้วคืน sub + ชื่อ
func verifyGoogleIDToken(ctx context.Context, idToken string) (sub, name string, err error) {
	req, err := http.NewRequestWithContext(ctx, "GET", "https://oauth2.googleapis.com/tokeninfo?id_token="+idToken, nil)
	if err != nil {
		return "", "", err
	}
	client := &http.Client{Timeout: 10 * time.Second}
	res, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("google tokeninfo status %d", res.StatusCode)
	}
	var info googleClaims
	if err := json.NewDecoder(res.Body).Decode(&info); err != nil {
		return "", "", err
	}
	// ตรวจ claim แบบเข้ม (D8): sub / iss / aud / email_verified
	// เดิมตรวจแค่ aud และตรวจเฉพาะเมื่อตั้ง env -> token จากแอปอื่นหรือ token
	// ที่ไม่ได้ผูกอีเมลที่ยืนยันแล้วสามารถใช้ได้
	if err := validateGoogleClaims(info, strings.TrimSpace(os.Getenv("GOOGLE_CLIENT_ID"))); err != nil {
		return "", "", err
	}
	display := strings.TrimSpace(info.Name)
	if display == "" {
		display = strings.TrimSpace(info.Email)
	}
	if display == "" {
		display = "FootballFan"
	}
	return info.Sub, display, nil
}

// resolveUserKey ผูก session (cookie หรือ Bearer) -> google sub ก่อน fallback แบบเดิม
func resolveUserKey(c *gin.Context) string {
	if token := sessionTokenFromRequest(c); token != "" && GlobalDB != nil {
		if sub := GlobalDB.GetSessionSub(token); sub != "" {
			return "user:g:" + sub
		}
	}
	return getUserIdentifier(c)
}

func handleGetFavorites(c *gin.Context) {
	userKey := resolveUserKey(c)
	var favs []int
	if GlobalDB != nil {
		favs = GlobalDB.GetUserFavorites(userKey)
	} else {
		favs = []int{}
	}

	c.JSON(http.StatusOK, gin.H{
		"favorites": favs,
		"user_key":  userKey,
	})
}

func handleSaveFavorites(c *gin.Context) {
	var body struct {
		Favorites []int `json:"favorites"`
	}
	if err := c.BindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "ข้อมูลไม่ถูกต้อง"})
		return
	}

	userKey := resolveUserKey(c)
	if GlobalDB != nil {
		GlobalDB.SaveUserFavorites(userKey, body.Favorites)
	}

	logInfof("⭐ บันทึกรายการโปรดสำหรับผู้ใช้ [%s]: %v", userKey, body.Favorites)
	c.JSON(http.StatusOK, gin.H{"status": "saved", "favorites": body.Favorites, "user_key": userKey})
}

func handleFCMRegister(c *gin.Context) {
	var body struct {
		FCMToken string `json:"fcm_token"`
	}
	if err := c.BindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Token ไม่ถูกต้อง"})
		return
	}
	if strings.TrimSpace(body.FCMToken) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Token ว่าง"})
		return
	}

	// บันทึก token ลงฐานจริงๆ (เดิมแค่ log ทิ้ง ทำให้ push ใช้ไม่ได้)
	if GlobalDB != nil {
		GlobalDB.SaveFCMToken(body.FCMToken)
	}

	logInfof("📲 ลงทะเบียน FCM Push Token สำเร็จ (ท้าย token: ...%s)", tailOf(body.FCMToken, 8))
	c.JSON(http.StatusOK, gin.H{"status": "registered"})
}

func handleMatchSubscribe(c *gin.Context) {
	var body struct {
		MatchID  int    `json:"match_id"`
		Action   string `json:"action"` // "subscribe" or "unsubscribe"
		FCMToken string `json:"fcm_token"`
	}
	if err := c.BindJSON(&body); err != nil || body.MatchID == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "ข้อมูลไม่ถูกต้อง"})
		return
	}

	token := body.FCMToken
	if token == "" {
		token = "session_token_" + c.ClientIP()
	}

	// เก็บลง PersistentDB ที่เดียวกับที่ DispatchFCMPush อ่าน
	// (ของเดิมเขียนลง map ใน memory อีกตัว ส่งจริงเลยไม่เคยเจอคนตาม)
	var subCount int
	if GlobalDB != nil {
		if body.Action == "unsubscribe" {
			subCount = GlobalDB.UnsubscribeMatch(body.MatchID, token)
			logInfof("🔔 ยกเลิกการติดตามการแจ้งเตือนแมตช์ #%d (Token: %s)", body.MatchID, token)
		} else {
			subCount = GlobalDB.SubscribeMatch(body.MatchID, token)
			logInfof("🔔 ลงทะเบียนการแจ้งเตือนประตูแมตช์ #%d สำเร็จ (Token: %s)", body.MatchID, token)
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"status":      "success",
		"match_id":    body.MatchID,
		"subscribed":  body.Action != "unsubscribe",
		"subscribers": subCount,
	})
}

// --- Predictions Leaderboard ---
func handlePredictionsLeaderboard(c *gin.Context) {
	cacheKey := "predictions:leaderboard"
	if cached, source, found := cacheGet(cacheKey); found {
		c.Header("X-Cache", "HIT")
		c.Header("X-Data-Source", source)
		c.Data(http.StatusOK, "application/json; charset=utf-8", cached)
		return
	}

	if GlobalDB == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "DB not ready"})
		return
	}

	leaderboard := computeLeaderboard()

	payload := gin.H{
		"leaderboard": leaderboard,
		"count":       len(leaderboard),
		"scoring":     "ถูกสกอร์เป๊ะ +3 · ถูกผล +1 · ผิด 0",
	}
	raw, _ := json.Marshal(payload)
	cacheSet(cacheKey, raw, TTLLeaderboard)

	c.Header("X-Cache", "MISS")
	c.Data(http.StatusOK, "application/json; charset=utf-8", raw)
}

// handleMyPoints คะแนนของฉัน (ใช้หน้า /predictions สรุปแต้ม)
func handleMyPoints(c *gin.Context) {
	userKey := resolveUserKey(c)
	c.JSON(http.StatusOK, gin.H{"user": userKey, "score": userPoints(userKey)})
}

func handleSavePrediction(c *gin.Context) {
	var body struct {
		MatchID    string                 `json:"match_id"`
		Prediction map[string]interface{} `json:"prediction"`
	}
	if err := c.BindJSON(&body); err != nil || body.MatchID == "" || body.Prediction == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "ข้อมูลไม่ถูกต้อง"})
		return
	}

	// แผนข้อ 5: ปิดรอบทาย — ถ้าแมตช์เริ่มแล้วทายไม่ได้ (กันคนแก้ทายหลังเขียนไม่ได้)
	if started, status := matchHasStarted(body.MatchID); started {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":        "ปิดรอบทายผลแล้ว — แมตช์เริ่มไปแล้ว",
			"match_status": status,
			"closed":       true,
		})
		return
	}

	userKey := resolveUserKey(c)
	GlobalDB.SavePrediction(userKey, body.MatchID, body.Prediction)

	c.JSON(http.StatusOK, gin.H{"status": "saved", "match_id": body.MatchID, "user": userKey})
}

func handleGetMyPredictions(c *gin.Context) {
	userKey := resolveUserKey(c)
	preds := GlobalDB.GetPredictionsByUser(userKey)
	c.JSON(http.StatusOK, gin.H{"predictions": preds, "user": userKey})
}

func handleGetNotificationPrefs(c *gin.Context) {
	userKey := resolveUserKey(c)
	prefs := GlobalDB.GetNotificationPrefs(userKey)
	c.JSON(http.StatusOK, gin.H{"preferences": prefs, "user": userKey})
}

func handleSaveNotificationPrefs(c *gin.Context) {
	var body struct {
		Preferences map[string]interface{} `json:"preferences"`
	}
	if err := c.BindJSON(&body); err != nil || body.Preferences == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "ข้อมูลไม่ถูกต้อง"})
		return
	}

	userKey := resolveUserKey(c)
	GlobalDB.SaveNotificationPrefs(userKey, body.Preferences)
	c.JSON(http.StatusOK, gin.H{"status": "saved", "user": userKey})
}

// Calendar Handlers
func handleCalendar(c *gin.Context) {
	// For now, return mock/fallback calendar events
	events := []map[string]interface{}{
		{
			"match_id":   "999999",
			"home_name":  "ททีม A",
			"away_name":  "ทีม B",
			"start_time": time.Now().Add(24 * time.Hour).Format(time.RFC3339),
			"status":     "scheduled",
		},
	}
	c.JSON(http.StatusOK, gin.H{"calendar": events})
}

func handleCalendarIcal(c *gin.Context) {
	events := []map[string]interface{}{
		{
			"match_id":   "999999",
			"home_name":  "ทีม A",
			"away_name":  "ทีม B",
			"start_time": time.Now().Add(24 * time.Hour).Format(time.RFC3339),
			"status":     "scheduled",
		},
	}

	var lines []string
	lines = append(lines, "BEGIN:VCALENDAR")
	lines = append(lines, "VERSION:2.0")
	lines = append(lines, "PRODID:-//Score-track//Football Calendar//EN")
	now := time.Now().Format("20060102T150405Z")
	lines = append(lines, "CREATED:"+now)
	lines = append(lines, "END:VCALENDAR")
	lines = append(lines, "")

	for _, e := range events {
		lines = append(lines, "BEGIN:VEVENT")
		lines = append(lines, "UID:"+fmt.Sprintf("scoretrack-%s", e["match_id"]))
		st := e["start_time"].(string)
		lines = append(lines, "DTSTART:"+st)
		lines = append(lines, "SUMMARY:"+fmt.Sprintf("%v vs %v", e["home_name"], e["away_name"]))
		lines = append(lines, "END:VEVENT")
		lines = append(lines, "")
	}

	c.Header("Content-Type", "text/calendar; charset=utf-8")
	c.Header("Content-Disposition", "attachment; filename=scoretrack-calendar.ics")
	c.Data(http.StatusOK, "text/calendar; charset=utf-8", []byte(strings.Join(lines, "\r\n")))
}
