package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// In-Memory Cache with TTL for fallback when Redis is absent
type CacheItem struct {
	Data      []byte
	ExpiresAt time.Time
}

const memoryCacheMaxItems = 2000

type MemoryCache struct {
	mu    sync.RWMutex
	items map[string]CacheItem
}

var memoryCache = &MemoryCache{
	items: make(map[string]CacheItem),
}

func (c *MemoryCache) Get(key string) ([]byte, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	item, found := c.items[key]
	if !found {
		return nil, false
	}
	if time.Now().After(item.ExpiresAt) {
		return nil, false
	}
	return item.Data, true
}

func (c *MemoryCache) Set(key string, data []byte, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := time.Now()
	if _, exists := c.items[key]; !exists && len(c.items) >= memoryCacheMaxItems {
		c.evictLocked(now)
	}

	c.items[key] = CacheItem{
		Data:      data,
		ExpiresAt: now.Add(ttl),
	}
}

// evictLocked removes expired items and, if still over cap, evicts arbitrary entries.
// Caller must hold c.mu write lock.
func (c *MemoryCache) evictLocked(now time.Time) {
	for k, item := range c.items {
		if now.After(item.ExpiresAt) {
			delete(c.items, k)
		}
	}
	for len(c.items) >= memoryCacheMaxItems {
		for k := range c.items {
			delete(c.items, k)
			if len(c.items) < memoryCacheMaxItems {
				break
			}
		}
	}
}

// leagueKindFromPattern แปลง cache key pattern ของลีกเป็น kind ที่ LeagueProvider รู้จัก
//
//	"league:%s"          -> ""        (รายละเอียดลีก)
//	"league:table:%s"    -> "table"
//	"league:fixtures:%s" -> "fixtures"
//	"league:stats:%s"    -> "stats"   (GOAL ไม่มี -> provider คืน false เอง)
func leagueKindFromPattern(pattern string) string {
	switch {
	case strings.HasPrefix(pattern, "league:table:"):
		return "table"
	case strings.HasPrefix(pattern, "league:fixtures:"):
		return "fixtures"
	case strings.HasPrefix(pattern, "league:stats:"):
		return "stats"
	default:
		return ""
	}
}

func handleProxy(cacheKeyPattern string, ttl time.Duration, targetURLBuilder func(c *gin.Context) string) gin.HandlerFunc {
	return func(c *gin.Context) {
		paramOrQuery := c.Param("id")
		if paramOrQuery == "" {
			paramOrQuery = c.Query("matchId")
		}
		if paramOrQuery == "" {
			paramOrQuery = c.Query("id")
		}
		if paramOrQuery == "" {
			paramOrQuery = c.Query("date")
		}
		if paramOrQuery == "" {
			paramOrQuery = time.Now().Format("20060102")
		}

		cacheKey := fmt.Sprintf(cacheKeyPattern, paramOrQuery)
		targetURL := targetURLBuilder(c)

		// 1. Check Redis Cache or In-Memory Cache Fallback
		if cachedData, cacheSource, found := cacheGet(cacheKey); found {
			c.Header("X-Cache", "HIT")
			// เดิมส่งชื่อ cache backend ใส่ X-Data-Source (ทำให้เข้าใจผิดว่าเป็นแหล่งข้อมูล)
			// -> แยกเป็น X-Cache-Backend + X-Data-Source (แหล่งข้อมูลจริง) + อายุข้อมูล
			c.Header("X-Cache-Backend", cacheSource)
			setProvenanceHeadersForKey(c, cacheKey, "cache")
			c.Data(http.StatusOK, "application/json; charset=utf-8", cachedData)
			return
		}

		// 2. Fetch from Upstream API (Data Provider ก่อน แล้วค่อย FotMob/Engine)
		dataType := ResolveDataType(cacheKeyPattern)

		var data []byte
		var err error
		sourceTag := "fotmob"

		// singleflight: cache-miss พร้อมกัน 20 คำขอคีย์เดียวกัน -> ยิง upstream ครั้งเดียว
		// ที่เหลือรอแล้วใช้ผลเดียวกัน (กัน stampede ตอน cache หมดอายุพร้อมกัน
		// -> minute-limit 60/min โดนทันที -> 429 -> circuit เปิดทั้งระบบ)
		// หมายเหตุ: closure ไม่แตะตัวแปร c ที่เปลี่ยน state เพราะตัวรอจะใช้ผลของคำขอแรก
		flightKey := cacheKey + "|" + c.Request.URL.RawQuery
		data, sourceTag, err = proxyFlights.Do(flightKey, func() ([]byte, string, error) {
			// เช็ค cache ซ้ำหลังเข้าคิว — คำขอแรกอาจเติม cache ไปแล้วระหว่างรอ
			if cachedData, _, found := cacheGet(cacheKey); found {
				return cachedData, "cache-recheck", nil
			}

			var d []byte
			var e error
			tag := "fotmob"

			if dataType == "matches" {
				if raw, src, ok := fetchMatchesFromProviders(paramOrQuery); ok {
					d, tag = raw, src
				} else {
					d, e = fetchFromFotmob(targetURL)
				}
			} else if dataType == "match" {
				if raw, src, ok := fetchMatchDetailsFromProviders(paramOrQuery); ok {
					d, tag = raw, src
				} else {
					d, e = fetchCompleteMatchDetails(paramOrQuery)
				}
			} else if dataType == "team" || dataType == "team-squad" || dataType == "team-fixtures" {
				_, kind, _ := strings.Cut(dataType, "-")
				if raw, src, ok := fetchTeamFromProviders(kind, paramOrQuery); ok {
					d, tag = raw, src
				} else if kind == "" {
					d, e = fetchCompleteTeamDetails(paramOrQuery)
				} else {
					d, e = fetchTeamSection(paramOrQuery, kind)
				}
			} else if dataType == "league" {
				kind := leagueKindFromPattern(cacheKeyPattern)
				if raw, src, ok := fetchLeagueFromProviders(kind, paramOrQuery); ok {
					d, tag = raw, src
				} else {
					d, e = fetchCompleteLeagueDetails(paramOrQuery)
				}
			} else if dataType == "player" {
				// Phase 1c: หน้าโปรไฟล์นักเตะ -> GOAL ก่อน ถ้า resolve ไม่ได้/ล้ม ถอยไป FotMob เหมือนเดิม
				if raw, src, ok := fetchPlayerFromProviders(paramOrQuery); ok {
					d, tag = raw, src
				} else {
					d, e = fetchFromFotmob(targetURL)
				}
			} else {
				d, e = fetchFromFotmob(targetURL)
			}
			return d, tag, e
		})

		// ผลจากคำขอแรกที่วิ่งอยู่ระหว่างที่เราเข้าคิว — cache มีของใหม่แล้ว
		// ตอบ HIT ตรง ๆ ไม่ต้อง validate/transform ซ้ำ (ข้อมูลผ่านขั้นตอนพวกนี้ตอนถูก cache แล้ว)
		if sourceTag == "cache-recheck" {
			c.Header("X-Cache", "HIT")
			c.Header("X-Data-Source", "singleflight")
			setProvenanceHeadersForKey(c, cacheKey, "singleflight")
			c.Data(http.StatusOK, "application/json; charset=utf-8", data)
			return
		}

		if err == nil && len(data) > 0 {
			if dataType == "matches" && sourceTag == "fotmob" {
				if transformed, transformErr := TransformRapidAPIMatchesToRealMatches(data); transformErr == nil && len(transformed) > 0 {
					data, _ = json.Marshal(transformed)
				}
			}

			// Validate if league data is incomplete (e.g. RapidAPI metadata-only JSON)
			// ข้ามเมื่อได้ข้อมูลจาก Data Provider (GOAL) เพราะ shape ต่างกัน
			var rawMap map[string]interface{}
			if errJson := json.Unmarshal(data, &rawMap); errJson == nil {
				_, hasTable := rawMap["table"]
				_, hasDetails := rawMap["details"]
				if dataType == "league" && sourceTag == "fotmob" && (!hasTable || !hasDetails) {
					realData := GetRealData(dataType, paramOrQuery)
					if len(realData) > 0 {
						var realMap map[string]interface{}
						if errReal := json.Unmarshal(realData, &realMap); errReal == nil {
							leagueName := rawMap["name"]
							if leagueName == nil || leagueName == "" {
								leagueName = rawMap["shortName"]
							}
							country := rawMap["country"]
							reqSeason := c.Query("season")
							seasonVal := reqSeason
							if seasonVal == "" {
								seasonVal = fmt.Sprintf("%v", rawMap["selectedSeason"])
							}
							if seasonVal == "" || seasonVal == "<nil>" {
								seasonVal = "2024/2025"
							}

							detailsMap := map[string]interface{}{
								"id":             paramOrQuery,
								"name":           leagueName,
								"country":        country,
								"selectedSeason": seasonVal,
							}
							realMap["details"] = detailsMap
							seasonsList := []string{"2026/2027", "2025/2026", "2024/2025", "2023/2024", "2022/2023"}
							realMap["allAvailableSeasons"] = seasonsList
							realMap["seasonsWithLinks"] = seasonsList
							data, _ = json.Marshal(realMap)
						} else {
							data = realData
						}
					}
				}
			}

			// 3. Save to Cache on Success
			//    หน้า detail จาก Data Provider: แมตช์จบแล้วผลไม่เปลี่ยน -> เก็บ 6 ชม.
			//    ถ้ายังแข่งอยู่ -> เก็บสั้น 90 วิ (ไม่กินโควตาเมื่อมีคนดูซ้ำ)
			cacheTTL := ttl
			if dataType == "match" && sourceTag != "fotmob" {
				if matchDetailsFinished(data) {
					cacheTTL = 6 * time.Hour
				} else {
					cacheTTL = 90 * time.Second
				}
			}
			// ข้อมูลลีกที่เป็นตาราง hardcode ฤดูกาลเก่า (tableSource=hardcoded-stale)
			// หรือตาราง TSDB ที่ล็อกฤดูกาล 2024-2025 (tableSource=thesportsdb)
			// -> cache สั้น 3 นาทีเท่านั้น: ข้อมูลปีก่อนถูกเสิร์ฟเป็นปีนี้อยู่แล้ว
			// ยิ่งค้างนานยิ่งผิดนาน — สั้นเพื่อให้ retry เจอของจริงทันทีที่ provider ฟื้น
			// ("computed-live"/"rapidapi" = ข้อมูลจริง -> cache เต็ม TTL ปกติ)
			if dataType == "league" && (bytes.Contains(data, []byte(`"hardcoded-stale"`)) || bytes.Contains(data, []byte(`"thesportsdb"`))) {
				cacheTTL = 3 * time.Minute
				logInfof("⚠️ league %s: ตารางคะแนนเป็นข้อมูลเก่า (hardcode/TSDB ปีก่อน) -> cache สั้น 3 นาที ( provider จริงล่ม )", paramOrQuery)
			}
			cacheSet(cacheKey, data, cacheTTL)

			// แผนข้อ 3: จำที่มาของข้อมูล (แหล่ง + เวลาที่ดึง) แล้วส่งเป็น header
			// ให้ผู้ใช้/ฝั่ง web รู้ว่าข้อมูลสดแค่ไหน มาจาก provider ไหน
			noteProvenance(cacheKey, sourceTag)
			c.Header("X-Cache", "MISS")
			setProvenanceHeaders(c, sourceTag, time.Now())
			c.Data(http.StatusOK, "application/json; charset=utf-8", data)
			return
		}

		dataType = ResolveDataType(cacheKeyPattern)
		realData := GetRealData(dataType, paramOrQuery)
		// ทุกแหล่งล้ม + ไม่มีข้อมูลสำรองจริง -> ตอบ 404 จริงสำหรับหน้า detail
		// ให้หน้าเว็บเรียก notFound() ได้ (HTTP 404 จริง + noindex + not-found.tsx)
		// เดิมตอบ 200 ร่างเปล่า (JSON.parse หน้าเว็บพัง) หรือ 200 + ข้อมูลปลอม
		if shouldNotFound(dataType, realData) {
			logInfof("ℹ️ 404 %s %s: ทุกแหล่งข้อมูลล้มและไม่มีข้อมูลสำรองจริง", dataType, paramOrQuery)
			c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
			return
		}
		if len(realData) > 0 {
			// ข้อมูล hardcode ฤดูกาลเก่า / TSDB ปีก่อน -> cache สั้น 3 นาที (เหตุผลเดียวกับบล็อกด้านบน)
			realTTL := ttl
			if dataType == "league" && (bytes.Contains(realData, []byte(`"hardcoded-stale"`)) || bytes.Contains(realData, []byte(`"thesportsdb"`))) {
				realTTL = 3 * time.Minute
				logInfof("⚠️ league %s: Real-Data-Engine คืนตารางข้อมูลเก่า (hardcode/TSDB ปีก่อน) -> cache สั้น 3 นาที", paramOrQuery)
			}
			cacheSet(cacheKey, realData, realTTL)
		}

		c.Header("X-Cache", "MISS")
		c.Header("X-Data-Source", "Real-Data-Engine")
		c.Data(http.StatusOK, "application/json; charset=utf-8", realData)
	}
}
