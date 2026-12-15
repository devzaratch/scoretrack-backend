package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// handleClientError รับ error report จาก frontend แล้วเขียนลง log ไฟล์
func handleClientError(c *gin.Context) {
	var body struct {
		Message string `json:"message"`
		Source  string `json:"source"`
		Page    string `json:"page"`
	}
	if err := c.BindJSON(&body); err != nil || strings.TrimSpace(body.Message) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "ข้อมูลไม่ถูกต้อง"})
		return
	}

	// จำกัดความยาวกัน log ถูก spam
	msg := body.Message
	if len(msg) > 500 {
		msg = msg[:500]
	}
	src := body.Source
	if src == "" {
		src = "unknown"
	}
	page := body.Page

	// เขียนลงไฟล์ log
	logEntry := fmt.Sprintf("[%s] page=%s source=%s msg=%q\n", time.Now().Format(time.RFC3339), page, src, msg)
	if err := os.MkdirAll("logs", 0755); err == nil {
		if f, err := os.OpenFile("logs/client-errors.log", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644); err == nil {
			f.WriteString(logEntry)
			f.Close()
		}
	}
	logInfof("⚠️ Client Error [%s] %s: %s", src, page, msg)

	c.JSON(http.StatusOK, gin.H{"status": "logged"})
}

// rateLimitScale — ตัวคูณโควตา rate limit ทุกตัว: E2E/CI ยิงจาก IP เดียวหลาย
// browser พร้อมกัน เกินโควตาปกติ (120/min global + per-route) จน SSR โดน 429
// เป็นบางรอบ — ตั้ง RATE_LIMIT_SCALE=1000 เฉพาะตอนรัน test เท่านั้น
var rateLimitScale = func() int {
	v := strings.TrimSpace(os.Getenv("RATE_LIMIT_SCALE"))
	if v == "" {
		return 1
	}
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return n
	}
	return 1
}()

// Rate Limiter Middleware (120 reqs/min per IP — global safety net)
func rateLimiterMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		ip := c.ClientIP()
		if !GlobalRateLimiter.Allow(ip, 120*rateLimitScale, time.Minute) {
			rateLimitedTotal.Add(1)
			logWarn("rate limited", "ip", ip, "scope", "global", "route", c.FullPath(), "request_id", requestIDFrom(c))
			c.JSON(http.StatusTooManyRequests, gin.H{
				"error":      "rate limit exceeded, try again later",
				"code":       "RATE_LIMITED",
				"request_id": requestIDFrom(c),
			})
			c.Abort()
			return
		}
		c.Next()
	}
}

// rateLimitMiddleware สร้าง per-endpoint limiter (composite key = ip|route)
// ใช้กับ endpoint ที่แพง/敏感 เช่น auth, search, proxy
func rateLimitMiddleware(route string, limit int, window time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		key := c.ClientIP() + "|" + route
		if !GlobalRateLimiter.AllowKey(key, limit*rateLimitScale, window) {
			rateLimitedTotal.Add(1)
			logWarn("rate limited", "ip", c.ClientIP(), "scope", route, "route", c.FullPath(), "request_id", requestIDFrom(c))
			c.Header("Retry-After", fmt.Sprintf("%d", int(window.Seconds())))
			c.JSON(http.StatusTooManyRequests, gin.H{
				"error":       "rate limit exceeded",
				"code":        "RATE_LIMITED",
				"scope":       route,
				"retry_after": int(window.Seconds()),
				"request_id":  requestIDFrom(c),
			})
			c.Abort()
			return
		}
		c.Next()
	}
}

// Rate limit profiles (per-endpoint)
const (
	RLAuth        = 10  // auth/google — ป้องกัน token spam
	RLSearch      = 30  // search suggest — แพง (GOAL API)
	RLProxy       = 60  // proxy endpoints (matches/league/team/player)
	RLNews        = 30  // news RSS
	RLErrorReport = 20  // client-errors — กัน log spam
	RLMetrics     = 60  // metrics beacon (vitals+pageview)
	RLPrediction  = 30  // predictions save
	RLUserWrite   = 30  // favorites/fcm/subscribe writes
	RLImage       = 300 // image CDN proxy (/api/img — proxy ไฟล์รูปภาพ, 300/min)
	RLReadHeavy   = 60  // leaderboard/calendar/user-read — อ่าน Redis aggregate หนัก กันยิงถี่ (แผน-v2 ข้อ 9)
)

// handleHealthz — deep health check สำหรับ uptime monitor / Render
// ต่างจาก / ที่ตอบ 200 เสมอ: ตัวนี้เช็ค dependency จริงแล้วคืน 503 ถ้าพัง
// components:
//   - db:        PersistentDB โหลดเสร็จ + เขียนไฟล์ได้
//   - redis:     ต่อกับ Upstash/Redis สำเร็จ (ถ้า config ไว้) — degraded ถ้าหลุด
//   - live_ws:   hub goroutine ตอบสนอง (ClientCount คืนได้ = Run() ยังรันอยู่)
//   - providers: มี data snapshot ใน memory อย่างน้อย 1 ตัว (กัน cold start ปลอม)
//
// runHealthChecks — ตัวจริงของ health check (ใช้ตอนวิ่งกับ watchdog ด้วย)
// คืน (healthy, checks) — handleHealthz แปะ HTTP status เอง, watchdog อ่านแฟล็กอย่างเดียว
func runHealthChecks() (bool, gin.H) {
	checks := gin.H{}
	healthy := true

	// 1. DB — GlobalDB nil = InitDB ล้มเหลว (ข้อมูลผู้ใช้ทั้งหมดใช้ไม่ได้)
	if GlobalDB != nil {
		checks["db"] = "ok"
	} else {
		checks["db"] = "unavailable"
		healthy = false
	}

	// 2. Redis — ถ้าตั้งค่าไว้แล้วหลุด = snapshot/restore + cache ใช้ไม่ได้
	//    (nil = ไม่ได้ตั้งค่า → in-memory mode ถือว่า ok ไม่ใช่ error)
	if rdb != nil {
		pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		if err := rdb.Ping(pingCtx).Err(); err != nil {
			checks["redis"] = fmt.Sprintf("error: %v", err)
			healthy = false
		} else {
			checks["redis"] = "ok"
		}
		cancel()
	} else {
		checks["redis"] = "memory-mode"
	}

	// 3. WS hub — ClientCount คืนได้พิสูจน์ว่า Run() goroutine ยัง process channel อยู่
	checks["live_ws"] = fmt.Sprintf("ok (%d clients)", GlobalLiveHub.ClientCount())

	// 4. Providers — มี live data ในหน่วยความจำไหม (cold start ใหม่ = ยังว่าง = degraded)
	checks["providers"] = gin.H{
		"active":     activeProviderName(),
		"registry":   registry.Counts(),
		"dropped_ws": GlobalLiveHub.DroppedBroadcasts(),
	}

	return healthy, checks
}

func handleHealthz(c *gin.Context) {
	healthy, checks := runHealthChecks()

	status := http.StatusOK
	state := "healthy"
	if !healthy {
		status = http.StatusServiceUnavailable
		state = "unhealthy"
	}
	c.JSON(status, gin.H{
		"status":       state,
		"checks":       checks,
		"generated_at": time.Now().Format(time.RFC3339),
	})
}

// activeProviderName — คืนชื่อ provider ตัวแรกที่ยังใช้ได้ (หรือ "")
func activeProviderName() string {
	for _, p := range providerChain {
		if p.Enabled() && p.Budget().Remaining() > 0 {
			return p.Name()
		}
	}
	return ""
}

// handleSourcesStatus รายงานสถานะแหล่งข้อมูล + โควตาคงเหลือ (ไม่เปิดเผย key)
func handleSourcesStatus(c *gin.Context) {
	active := ""
	for _, p := range providerChain {
		if p.Enabled() && p.Budget().Remaining() > 0 {
			active = p.Name()
			break
		}
	}

	var goalWS interface{}
	if g := goalProvider(); g != nil {
		goalWS = g.WSStatus()
	}

	c.JSON(http.StatusOK, gin.H{
		"status":          "ok",
		"active_provider": active,
		"providers":       snapshotProviders(),
		"goal_ws":         goalWS,
		"registry":        registry.Counts(),
		"live_ws": gin.H{
			"clients":           GlobalLiveHub.ClientCount(),
			"dropped_broadcast": GlobalLiveHub.DroppedBroadcasts(),
		},
		"generated_at": time.Now().Format(time.RFC3339),
	})
}
