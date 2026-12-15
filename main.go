package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

var (
	ctx = context.Background()
	rdb *redis.Client
)

func isAllowedHTTPRequestOrigin(origin string) bool {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		// non-browser/internal clients may omit Origin; browser WS requests include it
		return true
	}

	for _, allowed := range strings.Split(getEnv("ALLOWED_ORIGINS", ""), ",") {
		allowed = strings.TrimSpace(allowed)
		if allowed != "" && strings.EqualFold(allowed, origin) {
			return true
		}
	}

	if strings.HasPrefix(origin, "http://localhost:") ||
		strings.HasPrefix(origin, "http://127.0.0.1:") ||
		origin == "http://localhost" ||
		origin == "http://127.0.0.1" {
		return true
	}

	if getEnv("ALLOW_VERCEL_PREVIEW", "false") == "true" && strings.HasSuffix(origin, ".vercel.app") {
		return true
	}

	return false
}

// Main entry point for Go Backend API server
func main() {
	loadEnvFile(".env.local")
	loadEnvFile("../.env.local")

	// 0. เตรียม Data Provider layer (GOAL API เป็นหลัก + คุมโควตา + ID registry)
	initProviders()

	// 1. ตรวจสอบบริการ Redis (รองรับ Upstash: REDIS_PASSWORD + REDIS_TLS)
	redisAddr := getEnv("REDIS_ADDR", "127.0.0.1:6379")
	redisPassword := getEnv("REDIS_PASSWORD", "")
	useRedisTLS := strings.EqualFold(getEnv("REDIS_TLS", "false"), "true")
	conn, err := net.DialTimeout("tcp", redisAddr, 500*time.Millisecond)
	if err != nil {
		logInfoln("ℹ️ Info: ไม่พบ Redis Server -> สลับไปใช้ Direct Proxy & Mock Fallback (ปกติ หากไม่ได้เปิด Redis)")
		rdb = nil
	} else {
		conn.Close()
		opts := &redis.Options{
			Addr:     redisAddr,
			Password: redisPassword,
			DB:       0,
		}
		if useRedisTLS {
			opts.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		client := redis.NewClient(opts)
		// PING ยืนยันก่อนใช้จริง — Upstash ต้องผ่าน TLS + AUTH ก่อน (TCP connect อย่างเดียวไม่พอ)
		pingCtx, cancelPing := context.WithTimeout(ctx, 3*time.Second)
		pingErr := client.Ping(pingCtx).Err()
		cancelPing()
		if pingErr != nil {
			logInfof("ℹ️ Info: Redis PING ไม่สำเร็จ (%v) -> ใช้ in-memory cache แทน", pingErr)
			client.Close()
			rdb = nil
		} else {
			rdb = client
			logInfoln("✅ เชื่อมต่อ Redis สำเร็จ!")
		}
	}

	// lifecycle context สำหรับหยุด workers/tickers และปิด WS hubs ตอน graceful shutdown
	appCtx, appCancel := context.WithCancel(context.Background())
	defer appCancel()

	// เริ่ม Janitor สำหรับ in-memory cache (ถ้าไม่มี Redis)
	startJanitor(appCtx)

	// เริ่มต้นหมุน Background Routine สำหรับยิง WebSocket Live Tick ทุก 5 วินาที
	// 0. Initialize Persistent Database
	InitDB()
	logAuthConfigWarnings()

	// 1. Start Non-blocking WebSocket Hubs
	go GlobalLiveHub.RunContext(appCtx)
	go GlobalChatHub.RunContext(appCtx)

	// 2. Start Live Ticker Engine
	go startLiveTicker(appCtx)

	// 3. SLO + alerting + synthetic monitoring (แผนข้อ 9)
	//    - ประเมิน availability/latency/freshness/provider/โควตา ทุก 60 วิ
	//    - แจ้งเตือน Telegram เมื่อสถานะเปลี่ยน (ยังไม่ได้ตั้ง env = log อย่างเดียว)
	//    - ยิงตรวจ endpoint ของตัวเองเป็นระยะ (healthz + sources)
	go startSLOLoop(appCtx)
	go startSyntheticMonitor(appCtx)

	// 4. Cache warmer (แผนข้อ 2) — เติม cache เป็นระยะ + กัน Render cold start
	go startCacheWarmer(appCtx)

	// 5. Pre-match reminder (แผนใหม่ข้อ 3) — เตือนก่อนบอลเตะให้คนที่กด 🔔 ไว้
	go startPreMatchReminder(appCtx)

	// 6. Backup restore drill (แผนใหม่ข้อ 10) — พิสูจน์ว่า snapshot กู้ได้จริง
	go startBackupDrillLoop(appCtx)

	// 7. Season archive (แผนใหม่ข้อ 4) — เก็บผลแมตช์จบลง Redis/memory
	go startArchiveSweeper(appCtx)

	// 7b. Metrics digest รายวัน (แผน-v2 ข้อ 4) — snapshot metrics ต่อวันให้ admin
	go startMetricsDigest(appCtx)

	// 8. Admin watchdog (roadmap รอบ 3 ข้อ 8) — พัง/กลับมาปกติ = แจ้งทันที (webhook หรือ LINE)
	startAdminAlertWatchdog(appCtx, time.Duration(getEnvInt("ADMIN_WATCHDOG_INTERVAL_SECONDS", 60))*time.Second)

	// gin.New + middleware ของเราเอง (แผนข้อ 9): gin.Default() = [GIN] free text
	// logger + Recovery ไม่มี field — ตอนนี้ request log เป็น JSON ทุกบรรทัด
	// (observability.go) + panic เก็บ stack ลง structured log
	r := gin.New()
	// requestIDMiddleware ต้องมาก่อนสุด — recovery/log/rate-limit ทุกตัวใช้ ID เดียวกัน
	r.Use(requestIDMiddleware(), recoveryMiddleware(), requestLogMiddleware())
	r.NoRoute(func(c *gin.Context) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found", "code": "NOT_FOUND", "request_id": requestIDFrom(c)})
	})
	r.NoMethod(func(c *gin.Context) {
		c.JSON(http.StatusMethodNotAllowed, gin.H{"error": "method not allowed", "code": "METHOD_NOT_ALLOWED", "request_id": requestIDFrom(c)})
	})

	// หน้าแรก Root / สำหรับตรวจสอบสถานะ Server
	r.GET("/", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{
			"status":  "online",
			"message": "🚀 Score-track Go Backend is running!",
			"endpoints": gin.H{
				"matches":   "/api/matches",
				"sources":   "/api/_sources",
				"match":     "/api/match/:id",
				"league":    "/api/league/:id",
				"team":      "/api/team/:id",
				"player":    "/api/player/:id",
				"websocket": "/ws/live",
			},
		})
	})

	// /healthz — ตรวจ dependency จริง (Redis/DB/WS) ไม่ใช่แค่ "process ยังอยู่"
	// ใช้กับ uptime monitor + Render health check:
	// - 200 = ทุก component พร้อมใช้งาน
	// - 503 = มี component สำคัญล่ม (ใช้ alert ได้ ต่างจาก / ที่ตอบ 200 เสมอ)
	r.GET("/healthz", handleHealthz)

	// 2. ตั้งค่า CORS รองรับทั้ง Localhost และ Production บน Vercel
	r.Use(cors.New(cors.Config{
		AllowOriginFunc: func(origin string) bool {
			return isAllowedHTTPRequestOrigin(origin)
		},
		AllowMethods:     []string{"GET", "POST", "OPTIONS", "PUT", "DELETE"},
		AllowHeaders:     []string{"Origin", "Content-Type", "Accept", "Authorization", "X-Requested-With", "X-Admin-Token"},
		ExposeHeaders:    []string{"Content-Length", "X-Cache", "X-Cache-Backend", "X-Data-Source", "X-Data-Fetched-At", "X-Data-Age-Seconds", "X-Data-Stale"},
		AllowCredentials: true,
		MaxAge:           12 * time.Hour,
	}))

	// Rate Limiter Middleware
	r.Use(rateLimiterMiddleware())

	// WebSocket Endpoints สำหรับ Live Score & Live Chat real-time updates
	r.GET("/ws/live", handleWebSocket)
	r.GET("/ws/chat/:id", handleChatWebSocket)

	// Handlers with optimized cache TTLs to conserve API Quota
	matchesHandler := handleProxy("matches:%s", 60*time.Second, func(c *gin.Context) string {
		date := c.DefaultQuery("date", time.Now().Format("20060102"))
		return fmt.Sprintf("https://www.fotmob.com/api/matches?date=%s", date)
	})

	matchDetailsHandler := handleProxy("match:%s", 2*time.Minute, func(c *gin.Context) string {
		matchID := c.Param("id")
		if matchID == "" {
			matchID = c.Query("matchId")
		}
		if matchID == "" {
			matchID = c.Query("id")
		}
		return fmt.Sprintf("https://www.fotmob.com/api/matchDetails?matchId=%s", matchID)
	})

	leagueURLBuilder := func(c *gin.Context) string {
		leagueID := c.Param("id")
		if leagueID == "" {
			leagueID = c.Query("id")
		}
		season := c.Query("season")
		if season != "" {
			return fmt.Sprintf("https://www.fotmob.com/api/leagues?id=%s&season=%s", leagueID, season)
		}
		return fmt.Sprintf("https://www.fotmob.com/api/leagues?id=%s", leagueID)
	}
	// แยก cache key ต่อ sub-route (ก่อนหน้านี้ /league/:id/table ชนกับ /league/:id)
	leagueHandler := handleProxy("league:%s", 30*time.Minute, leagueURLBuilder)
	leagueTableHandler := handleProxy("league:table:%s", 10*time.Minute, leagueURLBuilder)
	leagueFixturesHandler := handleProxy("league:fixtures:%s", 10*time.Minute, leagueURLBuilder)
	leagueStatsHandler := handleProxy("league:stats:%s", 30*time.Minute, leagueURLBuilder)

	teamHandler := handleProxy("team:%s", 30*time.Minute, func(c *gin.Context) string {
		teamID := c.Param("id")
		if teamID == "" {
			teamID = c.Query("id")
		}
		return fmt.Sprintf("https://www.fotmob.com/api/teams?id=%s", teamID)
	})

	teamSquadHandler := handleProxy("team:squad:%s", 2*time.Hour, func(c *gin.Context) string {
		teamID := c.Param("id")
		if teamID == "" {
			teamID = c.Query("id")
		}
		return fmt.Sprintf("https://www.fotmob.com/api/teams?id=%s&squad=true", teamID)
	})

	teamFixturesHandler := handleProxy("team:fixtures:%s", 1*time.Hour, func(c *gin.Context) string {
		teamID := c.Param("id")
		if teamID == "" {
			teamID = c.Query("id")
		}
		return fmt.Sprintf("https://www.fotmob.com/api/teams?id=%s&fixtures=true", teamID)
	})

	playerHandler := handleProxy("player:%s", 2*time.Hour, func(c *gin.Context) string {
		playerID := c.Param("id")
		if playerID == "" {
			playerID = c.Query("id")
		}
		return fmt.Sprintf("https://www.fotmob.com/api/playerData?id=%s", playerID)
	})

	// กล่องค้นหา: GOAL 3 endpoint (FotMob suggest ตายแล้ว 404) — ดู phase1b_search.go
	searchHandler := searchSuggestHandler

	// Register Routes under /api and /api/api (Safety Alias)
	setupRoutes := func(rg *gin.RouterGroup) {
		// Sources & Quota status (Phase 1: Data Layer)
		rg.GET("/_sources", rateLimitMiddleware("read", RLReadHeavy, time.Minute), handleSourcesStatus)

		// Search (limit 30/min — แพง GOAL API)
		rg.GET("/search", rateLimitMiddleware("search", RLSearch, time.Minute), searchHandler)
		rg.GET("/search/suggest", rateLimitMiddleware("search", RLSearch, time.Minute), searchHandler)

		// News (limit 30/min — RSS)
		rg.GET("/news", rateLimitMiddleware("news", RLNews, time.Minute), newsHandler)

		// Matches (limit 60/min — proxy)
		rg.GET("/matches", rateLimitMiddleware("proxy", RLProxy, time.Minute), matchesHandler)
		rg.GET("/matchesDay", rateLimitMiddleware("proxy", RLProxy, time.Minute), matchesHandler)
		rg.GET("/live", rateLimitMiddleware("proxy", RLProxy, time.Minute), matchesHandler)
		rg.GET("/allMatches", rateLimitMiddleware("proxy", RLProxy, time.Minute), matchesHandler)
		rg.GET("/match/live", rateLimitMiddleware("proxy", RLProxy, time.Minute), matchesHandler)

		// Match Details (limit 60/min)
		rg.GET("/match/:id", rateLimitMiddleware("proxy", RLProxy, time.Minute), matchDetailsHandler)
		rg.GET("/match/:id/commentary", rateLimitMiddleware("proxy", RLProxy, time.Minute), matchDetailsHandler)
		rg.GET("/match", rateLimitMiddleware("proxy", RLProxy, time.Minute), matchDetailsHandler)
		rg.GET("/matchDetails", rateLimitMiddleware("proxy", RLProxy, time.Minute), matchDetailsHandler)

		// League (limit 60/min)
		rg.GET("/league/:id", rateLimitMiddleware("proxy", RLProxy, time.Minute), leagueHandler)
		rg.GET("/league/:id/table", rateLimitMiddleware("proxy", RLProxy, time.Minute), leagueTableHandler)
		rg.GET("/league/:id/fixtures", rateLimitMiddleware("proxy", RLProxy, time.Minute), leagueFixturesHandler)
		rg.GET("/league/:id/stats", rateLimitMiddleware("proxy", RLProxy, time.Minute), leagueStatsHandler)
		rg.GET("/league", rateLimitMiddleware("proxy", RLProxy, time.Minute), leagueHandler)
		rg.GET("/leagues", rateLimitMiddleware("proxy", RLProxy, time.Minute), leagueHandler)

		// Team (limit 60/min)
		rg.GET("/team/:id/squad", rateLimitMiddleware("proxy", RLProxy, time.Minute), teamSquadHandler)
		rg.GET("/team/:id/fixtures", rateLimitMiddleware("proxy", RLProxy, time.Minute), teamFixturesHandler)
		rg.GET("/team/:id", rateLimitMiddleware("proxy", RLProxy, time.Minute), teamHandler)
		rg.GET("/team", rateLimitMiddleware("proxy", RLProxy, time.Minute), teamHandler)
		rg.GET("/teams", rateLimitMiddleware("proxy", RLProxy, time.Minute), teamHandler)

		// Player (limit 60/min)
		rg.GET("/player/:id", rateLimitMiddleware("proxy", RLProxy, time.Minute), playerHandler)
		rg.GET("/player", rateLimitMiddleware("proxy", RLProxy, time.Minute), playerHandler)
		rg.GET("/playerData", rateLimitMiddleware("proxy", RLProxy, time.Minute), playerHandler)

		// Auth & User Endpoints (auth 10/min, user writes 30/min)
		rg.POST("/auth/google", rateLimitMiddleware("auth", RLAuth, time.Minute), handleGoogleAuth)
		// แผนข้อ 10 — session cookie: ยกระดับ session เดิมเป็น cookie + ออกจากระบบ
		rg.POST("/auth/session", rateLimitMiddleware("auth", RLAuth, time.Minute), handleAuthSession)
		rg.POST("/auth/logout", rateLimitMiddleware("auth", RLAuth, time.Minute), handleAuthLogout)
		rg.GET("/user/favorites", handleGetFavorites)
		rg.POST("/user/favorites", rateLimitMiddleware("user-write", RLUserWrite, time.Minute), handleSaveFavorites)
		rg.POST("/user/fcm", rateLimitMiddleware("user-write", RLUserWrite, time.Minute), handleFCMRegister)
		rg.POST("/user/match-subscribe", rateLimitMiddleware("user-write", RLUserWrite, time.Minute), handleMatchSubscribe)

		// ความสนใจ (ติดตามทีม/ลีก) — ใช้จัดลำดับหน้าแรกให้เป็นของผู้ใช้ (แผนข้อ 4)
		rg.GET("/user/interests", handleUserInterests)
		rg.POST("/user/interests", rateLimitMiddleware("user-write", RLUserWrite, time.Minute), handleUserInterestToggle)

		// PDPA (แผนข้อ 10): สิทธิเข้าถึง/ลบข้อมูลส่วนบุคคลของตัวเอง (แผน-v2 ข้อ 9: ใส่ read limit)
		rg.GET("/user/data", rateLimitMiddleware("read", RLReadHeavy, time.Minute), handleUserDataExport)
		rg.DELETE("/user/account", rateLimitMiddleware("read", RLReadHeavy, time.Minute), handleDeleteAccount)

		// Predictions (leaderboard cached 2min, save 30/min)
		rg.GET("/predictions/leaderboard", rateLimitMiddleware("read", RLReadHeavy, time.Minute), handlePredictionsLeaderboard)
		// อันดับตามช่วงเวลา (ข้อ 4) — นับเฉพาะทาย "ในช่วง" (สัปดาห์จันทร์ 00:00 / เดือน 1)
		rg.GET("/predictions/leaderboard/week", rateLimitMiddleware("read", RLReadHeavy, time.Minute), handlePeriodLeaderboard("week"))
		rg.GET("/predictions/leaderboard/month", rateLimitMiddleware("read", RLReadHeavy, time.Minute), handlePeriodLeaderboard("month"))
		rg.POST("/predictions/save", rateLimitMiddleware("prediction", RLPrediction, time.Minute), handleSavePrediction)
		rg.GET("/predictions/my", rateLimitMiddleware("read", RLReadHeavy, time.Minute), handleGetMyPredictions)
		rg.GET("/predictions/my/points", rateLimitMiddleware("read", RLReadHeavy, time.Minute), handleMyPoints)

		// Notification Preferences
		rg.GET("/user/notifications", handleGetNotificationPrefs)
		rg.POST("/user/notifications", rateLimitMiddleware("user-write", RLUserWrite, time.Minute), handleSaveNotificationPrefs)
		rg.GET("/calendar", rateLimitMiddleware("read", RLReadHeavy, time.Minute), handleCalendar)
		rg.GET("/calendar/ical", rateLimitMiddleware("read", RLReadHeavy, time.Minute), handleCalendarIcal)

		// Auth V2 (แผนใหม่ข้อ 1) — register / login / verify / forgot / reset / refresh / me
		rg.POST("/auth/register", rateLimitMiddleware("auth", RLAuth, time.Minute), handleRegister)
		rg.POST("/auth/login", rateLimitMiddleware("auth", RLAuth, time.Minute), handleLogin)
		rg.POST("/auth/verify-email", rateLimitMiddleware("auth", RLAuth, time.Minute), handleVerifyEmail)
		rg.POST("/auth/resend-verify", rateLimitMiddleware("auth", RLAuth, time.Minute), handleResendVerify)
		rg.POST("/auth/forgot-password", rateLimitMiddleware("auth", RLAuth, time.Minute), handleForgotPassword)
		rg.POST("/auth/reset-password", rateLimitMiddleware("auth", RLAuth, time.Minute), handleResetPassword)
		rg.POST("/auth/refresh", rateLimitMiddleware("auth", RLAuth, time.Minute), handleRefresh)
		rg.GET("/auth/me", rateLimitMiddleware("read", RLReadHeavy, time.Minute), handleMe)
		rg.GET("/auth/sessions", rateLimitMiddleware("auth", RLAuth, time.Minute), handleAuthSessions)
		rg.POST("/auth/logout-all", rateLimitMiddleware("auth", RLAuth, time.Minute), handleLogoutAll)
		// Phase B ข้อ 5: API key self-service
		rg.GET("/auth/api-keys", handleUserAPIKeyList)
		rg.POST("/auth/api-keys", rateLimitMiddleware("user-write", RLUserWrite, time.Minute), handleUserAPIKeyCreate)
		rg.DELETE("/auth/api-keys/:key", rateLimitMiddleware("user-write", RLUserWrite, time.Minute), handleUserAPIKeyRevoke)
		// Phase B ข้อ 10: รายงานข้อความแชท
		rg.POST("/chat/report", rateLimitMiddleware("user-write", RLUserWrite, time.Minute), handleChatReport)
		// แผนใหม่ข้อ 9: อ่านประวัติแชทย้อนหลัง (จาก PersistentDB ChatMessages)
		rg.GET("/chat/history/:matchId", rateLimitMiddleware("proxy", RLProxy, time.Minute), handleChatHistory)

		// Season Archive (แผนใหม่ข้อ 4) — ผลแมตช์ที่จบแล้วจาก Redis/memory ของเราเอง
		rg.GET("/archive", rateLimitMiddleware("proxy", RLProxy, time.Minute), handleArchiveList)
		rg.GET("/archive/:id", rateLimitMiddleware("proxy", RLProxy, time.Minute), handleArchiveMatch)

		// Image CDN proxy (แผนใหม่ข้อ 6) — /api/img?u=<encoded url> (memory+Redis cache 7 วัน)
		rg.GET("/img", rateLimitMiddleware("proxy", RLImage, time.Minute), handleImageProxy)

		// Error reporting (frontend monitoring)
		rg.POST("/client-errors", rateLimitMiddleware("error-report", RLErrorReport, time.Minute), handleClientError)

		// Health alert webhook (แผนข้อ 9) — ส่ง alert เมื่อ /healthz ตอบ 503
		rg.POST("/monitor/alert", rateLimitMiddleware("proxy", RLProxy, time.Minute), handleHealthAlert)

		// Monitor / Uptime (แผนใหม่ข้อ 8) — health check + provider quota + error rate
		rg.GET("/monitor/status", rateLimitMiddleware("proxy", RLProxy, time.Minute), handleMonitorStatus)
		rg.POST("/metrics", rateLimitMiddleware("metrics", RLMetrics, time.Minute), handleMetrics)

		// Admin Panel
		setupAdminRoutes(rg)
	}

	apiGroup := r.Group("/api")
	setupRoutes(apiGroup)

	nestedApiGroup := r.Group("/api/api")
	setupRoutes(nestedApiGroup)

	// Public API v1 (แผนข้อ 7) — ใช้ API key + โควตาแยกต่อ key
	// endpoint เดียวกับของเว็บ (แต่คนละ path + ต้องยืนยันด้วย key)
	v1 := r.Group("/api/v1")
	{
		v1.GET("/status", handleAPIStatus) // ไม่ต้อง key (เช็คว่า service ใครไหน) — แต่จะไม่บอกอะไรมาก
	}
	v1Auth := v1.Group("", apiKeyAuth())
	{
		v1Auth.GET("/matches", matchesHandler)
		v1Auth.GET("/match/:id", matchDetailsHandler)
		v1Auth.GET("/league/:id", leagueHandler)
		v1Auth.GET("/league/:id/table", leagueTableHandler)
		v1Auth.GET("/team/:id", teamHandler)
		v1Auth.GET("/team/:id/squad", teamSquadHandler)
		v1Auth.GET("/player/:id", playerHandler)
		v1Auth.GET("/news", newsHandler)
		v1Auth.GET("/calendar", handleCalendar)
	}

	port := getEnv("PORT", "8080")
	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           r,
		ReadHeaderTimeout: 10 * time.Second, // กัน slowloris — header ที่ค้างไม่ถูกอ่านทันเวลา
	}
	logInfof("🚀 Go Backend (พร้อม WebSocket Live Server & Dynamic Engine) เริ่มทำงานที่ http://localhost:%s", port)

	// Serve ใน goroutine เพื่อให้ main รอสัญญาณจบได้
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- srv.ListenAndServe()
	}()

	// Graceful shutdown: Render ส่ง SIGTERM ก่อน kill →
	// รับสัญญาณ → หยุดรับ connection ใหม่ → flush ข้อมูลลงดิสก์ + Redis snapshot
	// (เดิม r.Run() ตรง ๆ = ถูก kill ปุ๊บ ข้อมูล 3 วิท้ายหาย + snapshot สุดท้ายไม่ถูก push)
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	select {
	case err := <-serveErr:
		if err != nil && err != http.ErrServerClosed {
			logFatalf("❌ Server ล่ม: %v", err)
		}
	case sig := <-quit:
		logInfof("🛑 ได้รับสัญญาณ %v — กำลังปิดเซิร์ฟเวอร์อย่างปลอดภัย (หยุด workers และ drain WS/HTTP)...", sig)

		// หยุด background workers/tickers และสั่งปิด WS hubs/clients ก่อน drain HTTP
		appCancel()
		GlobalLiveHub.Shutdown()
		GlobalChatHub.Shutdown()

		// ตัด timeout กันค้าง: connection ที่ยัง open (เช่น WS) ถูก force-close เมื่อหมดเวลา
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			logInfof("⚠️ Shutdown ไม่สมบูรณ์: %v (บังคับปิด)", err)
			srv.Close()
		}

		// FlushNow เขียนไฟล์ล่าสุด (รวมข้อมูล 3 วิท้าย) + ดัน snapshot ขึ้น Redis
		if GlobalDB != nil {
			if err := GlobalDB.FlushNow(); err != nil {
				logInfof("⚠️ Flush ก่อนปิดล้มเหลว: %v", err)
			}
		}
		logInfof("✅ ปิดเซิร์ฟเวอร์เรียบร้อย")
	}
}

func getEnv(key, fallback string) string {
	if val, ok := os.LookupEnv(key); ok {
		return val
	}
	return fallback
}

func loadEnvFile(path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	lines := strings.Split(string(data), "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) == 2 {
			k := strings.TrimSpace(parts[0])
			v := strings.TrimSpace(parts[1])
			if _, exists := os.LookupEnv(k); !exists {
				os.Setenv(k, v)
			}
		}
	}
}
