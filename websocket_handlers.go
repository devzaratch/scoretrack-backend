package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool {
		return isAllowedHTTPRequestOrigin(r.Header.Get("Origin"))
	},
}

func wsMaxConnections() int {
	raw := strings.TrimSpace(getEnv("WS_MAX_CONNECTIONS", "500"))
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 500
	}
	return n
}

func wsAtConnectionLimit(live, chat int) bool {
	max := wsMaxConnections()
	return max >= 0 && live+chat >= max
}

func wsConnectionLimitReached() bool {
	live := 0
	if GlobalLiveHub != nil {
		live = GlobalLiveHub.ClientCount()
	}
	chat := 0
	if GlobalChatHub != nil {
		chat = GlobalChatHub.ClientCount()
	}
	return wsAtConnectionLimit(live, chat)
}

func handleWebSocket(c *gin.Context) {
	if wsConnectionLimitReached() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "websocket connection limit reached"})
		return
	}
	conn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		logInfof("WebSocket Upgrade Error: %v", err)
		return
	}

	client := &LiveClient{
		hub:  GlobalLiveHub,
		conn: conn,
		send: make(chan []byte, sendChannelCap),
	}
	if !client.hub.registerClient(client) {
		return
	}

	go client.writePump()
	go client.readPump()
}

func startLiveTicker(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	var lastREST time.Time
	var lastInvalidate time.Time

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		// นับ client จริงจาก Hub (ตัวแปร wsClients เดิมไม่เคยถูกเติมค่า
		// ทำให้ ticker ข้ามทุกครั้ง -> หน้าแรกไม่เคยได้คะแนนสดอัตโนมัติ)
		clientCount := GlobalLiveHub.ClientCount()

		// active = มีคนดูอยู่ หรือมีคนกด 🔔 subscribe แมตช์ใดไว้
		hasSubs := GlobalDB != nil && GlobalDB.HasAnyMatchSubscriptions()
		active := clientCount > 0 || hasSubs

		// prune สถานะแมตช์เก่า (จบ/หายไปเกิน 2 ชม.) — ทำทุกรอบ ไม่ขึ้นกับคนดู
		// regression เดิม: อยู่หลัง gate "ไม่มีคนดู -> continue" -> state เก่าค้าง
		// memory leak ถาวรตอนไม่มีใครเปิดเว็บ prune ฟรี = ไม่ยิง upstream
		if removed := GlobalGoalDetector.pruneOlderThan(2 * time.Hour); removed > 0 {
			logInfof("🧹 goal detector: prune %d match states เก่าแล้ว", removed)
		}

		// เลือกแหล่ง live ตัวแรกที่ยังใช้ได้ (GOAL ก่อน ตัวสำรอง API-Football ทีหลัง)
		src := activeLiveSource()
		if src == nil {
			continue
		}

		// 1. REST sweep ตามรอบของ provider แต่ละตัว
		//    (GOAL = 180 วิ เพราะมี WebSocket push ช่วย realtime / API-Football = 60 วิ
		//     เพราะไม่มี push ต้องพึ่ง sweep อย่างเดียว — ทุกการ sweep = 1 call เท่านั้น)
		//
		// regression "deadlock เชิงพฤติกรรม" เดิม: ไม่มีคนดู -> continue ข้าม sweep เลย
		// -> liveState ว่าง -> goal WS subscribe 0 คู่ -> subscriptions=0 ถาวร
		// -> ระบบ live ไม่ตื่นเองจนกว่าจะมีคนเปิดหน้าแรก (health log เคยโชว์ rest_swept=false)
		// ตอนนี้: ไม่มีคนดู -> ช้าลงเป็น IDLE_SWEEP_SEC (default 15 นาที) ยังคงวนอยู่
		// ระบบรู้ตัวเองว่ามีบอล live -> WS subscribe เอง -> พร้อมทันทีที่คนเปิดเว็บ/กด 🔔
		// (96 calls/วัน ตอน idle vs 480 ถ้า sweep เร็วตลอด — ยังกันโควตาได้)
		sweepInterval := liveSweepInterval(src.SweepInterval(), active)
		if time.Since(lastREST) >= sweepInterval {
			if err := src.LiveSweep(); err == nil {
				lastREST = time.Now()
			}

			// ถ้ามีคู่แข่งใหม่ที่ยังไม่อยู่ในรายการวันนี้ -> สั่งโหลดรายการใหม่ (จำกัด 1 ครั้ง/2 นาที)
			if time.Since(lastInvalidate) > 2*time.Minute && src.HasUnknownLiveMatches() {
				src.InvalidateTodayCache()
				lastInvalidate = time.Now()
				logInfof("🔄 live ticker: พบคู่แข่งใหม่ -> โหลดรายการวันนี้ใหม่")
			}
		}

		// 2. อ่านสถานะรวมจาก memory (ไม่ยิง upstream / ไม่มี mock fallback แล้ว)
		liveUpdates := src.LiveUpdatesSnapshot()
		if len(liveUpdates) == 0 {
			continue
		}

		// หมายเหตุ: ถอด fallback ข้อมูลปลอม (match_id 4200001) ออกแล้ว
		// ถ้าไม่มีคู่แข่งจริงในระบบ ก็ไม่ส่งอะไรเลย ห้ามส่งข้อมูลจำลองเข้า WS

		// 2. Process Goal Events & FCM Alerts
		for _, update := range liveUpdates {
			if mID, ok := update["match_id"].(int); ok {
				hScore, _ := update["home_score"].(int)
				aScore, _ := update["away_score"].(int)
				stat, _ := update["status"].(string)
				hName, _ := update["home_name"].(string)
				aName, _ := update["away_name"].(string)
				GlobalGoalDetector.ProcessMatchUpdate(mID, hScore, aScore, stat, hName, aName)
			}
		}

		// 4. Non-blocking Broadcast Live Updates via LiveHub
		GlobalLiveHub.BroadcastJSON(liveUpdates)
	}
}

// liveSweepInterval เลือกความถี่ sweep: มีคนดู/มี sub -> รอบปกติ (เร็ว)
// ไม่มีใครเลย -> ช้าลง (IDLE_SWEEP_SEC) เพื่อให้ระบบยัง "ตื่น" อยู่เอง
// (liveState มีข้อมูล -> goal WS subscribe เองได้ ไม่ต้องรอคนเปิดหน้าแรก)
// โดยไม่กินโควตาเต็มอัตราตอนไม่มีใครใช้งาน
func liveSweepInterval(base time.Duration, active bool) time.Duration {
	if active {
		return base
	}
	idle := time.Duration(envInt("IDLE_SWEEP_SEC", 900)) * time.Second
	if idle < base {
		return base
	}
	return idle
}

func handleChatWebSocket(c *gin.Context) {
	matchID := c.Param("id")
	if wsConnectionLimitReached() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "websocket connection limit reached"})
		return
	}
	conn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return
	}

	client := &ChatClient{
		hub:     GlobalChatHub,
		conn:    conn,
		send:    make(chan []byte, sendChannelCap),
		matchID: matchID,
		ip:      c.ClientIP(), // rate limit ต่อ user ใน readPump
	}
	if !client.hub.registerClient(client) {
		return
	}

	// 1. Send recent chat history
	history := GlobalChatHub.GetRoomHistory(matchID)
	if historyBytes, err := json.Marshal(history); err == nil {
		select {
		case client.send <- historyBytes:
		default:
		}
	}

	go client.writePump()
	go client.readPump()
}
