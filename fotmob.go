package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	DefaultRapidAPIHost = "fotmob4.p.rapidapi.com"
)

func getRapidAPIKey() string {
	key := os.Getenv("RAPIDAPI_KEY")
	if key == "" {
		key = getEnv("RAPIDAPI_KEY", "")
	}
	if key == "" {
		logInfoln("⚠️ RAPIDAPI_KEY is not set in environment or .env.local")
	}
	return key
}

func fetchFromFotmob(targetURL string) ([]byte, error) {
	client := &http.Client{Timeout: 6 * time.Second}

	// 1. Try Direct FotMob URL first (Free, 0 RapidAPI quota used)
	directURL := targetURL
	if !strings.HasPrefix(directURL, "http") {
		directURL = "https://www.fotmob.com/api" + directURL
	}

	reqDirect, errDirect := http.NewRequest("GET", directURL, nil)
	if errDirect == nil {
		reqDirect.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36")
		reqDirect.Header.Set("Accept", "application/json, text/plain, */*")
		reqDirect.Header.Set("Accept-Language", "th-TH,th;q=0.9,en-US;q=0.8,en;q=0.7")
		reqDirect.Header.Set("Referer", "https://www.fotmob.com/")

		respDirect, errResp := client.Do(reqDirect)
		if errResp == nil && respDirect.StatusCode == http.StatusOK {
			defer respDirect.Body.Close()
			bodyDirect, errRead := io.ReadAll(respDirect.Body)
			if errRead == nil && len(bodyDirect) > 0 {
				return bodyDirect, nil
			}
		} else if respDirect != nil {
			respDirect.Body.Close()
		}
	}

	// 2. Fallback to RapidAPI if Direct FotMob fails or is rate-limited
	//    (โควตาฟรีแค่ 500 req/เดือน -> ต้องผ่าน budget governor เสมอ)
	if ok, reason := rapidBudgetInstance().Allow(); !ok {
		return nil, fmt.Errorf("rapidapi budget: %s", reason)
	}

	rapidKey := getRapidAPIKey()
	rapidHost := getEnv("RAPIDAPI_HOST", DefaultRapidAPIHost)
	if rapidKey == "" {
		return nil, fmt.Errorf("direct fotmob failed and no rapidapi key configured")
	}

	urlToFetch := targetURL
	if strings.Contains(targetURL, "www.fotmob.com/api") {
		transformed := targetURL
		if strings.Contains(transformed, "/api/matches?date=") {
			parts := strings.Split(transformed, "date=")
			if len(parts) == 2 {
				rawDate := parts[1]
				formattedDate := rawDate
				if len(rawDate) == 8 {
					formattedDate = fmt.Sprintf("%s-%s-%s", rawDate[0:4], rawDate[4:6], rawDate[6:8])
				}
				transformed = fmt.Sprintf("https://%s/api/fotmob/v1/match/list?date=%s&timezone=Asia/Bangkok", rapidHost, formattedDate)
			}
		}

		transformed = strings.Replace(transformed, "https://www.fotmob.com/api/leagues?id=", "https://"+rapidHost+"/api/fotmob/v1/league/details?league_id=", 1)
		transformed = strings.Replace(transformed, "https://www.fotmob.com/api/matchDetails?matchId=", "https://"+rapidHost+"/api/fotmob/v1/match/details?match_id=", 1)
		transformed = strings.Replace(transformed, "https://www.fotmob.com/api/teams?id=", "https://"+rapidHost+"/api/fotmob/v1/team/details?team_id=", 1)
		transformed = strings.Replace(transformed, "https://www.fotmob.com/api/playerData?id=", "https://"+rapidHost+"/api/fotmob/v1/player/details?player_id=", 1)

		if transformed == targetURL {
			transformed = strings.Replace(targetURL, "https://www.fotmob.com/api", "https://"+rapidHost+"/api/fotmob/v1", 1)
		}
		urlToFetch = transformed
	}

	req, err := http.NewRequest("GET", urlToFetch, nil)
	if err != nil {
		return nil, err
	}

	req.Header.Set("x-rapidapi-key", rapidKey)
	req.Header.Set("x-rapidapi-host", rapidHost)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")

	resp, err := client.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			resp.Body.Close()
		}
		if err != nil {
			rapidBudgetInstance().Failure(err)
			return nil, err
		}
		failErr := fmt.Errorf("fotmob returned status: %d", resp.StatusCode)
		rapidBudgetInstance().Failure(failErr)
		return nil, failErr
	}
	defer resp.Body.Close()

	body, errRead := io.ReadAll(resp.Body)
	if errRead != nil {
		rapidBudgetInstance().Failure(errRead)
		return nil, errRead
	}
	rapidBudgetInstance().Success(1, nil)
	return body, nil
}

// looksLikeMatchDetails — ยืนยันว่า payload เป็น matchDetails จริง (มี header/general/content)
// RapidAPI/Proxy บางตัวตอบ JSON error ด้วย HTTP 200 สำหรับแมตช์ที่ไม่มีอยู่จริง
// ถ้าผ่านเฉย ๆ จะได้ 200 + payload เปล่า -> หน้าเว็บโชว์ Home/Away ปลอม แทน 404 จริง
func looksLikeMatchDetails(m map[string]interface{}) bool {
	if m == nil {
		return false
	}
	if _, hasHeader := m["header"]; hasHeader {
		return true
	}
	return m["general"] != nil || m["content"] != nil
}

// shouldNotFound — เมื่อทุกแหล่งข้อมูลล้มและไม่มีข้อมูลสำรองจริง:
// หน้า detail (match/team/player) ตอบ 404 จริงให้หน้าเว็บเรียก notFound() ได้
// ส่วนรายการ/ลีก (matches ตามวันที่, league, ...) คง 200 เสมอ —
// วันไม่มีบอล = ว่างเปล่า ไม่ใช่ 404
func shouldNotFound(dataType string, realData []byte) bool {
	if len(realData) > 0 {
		return false
	}
	return dataType == "match" || dataType == "team" || dataType == "player"
}

func fetchRapidSection(host, key, kind, id, path string) ([]byte, error) {
	url := fmt.Sprintf("https://%s/api/fotmob/v1/%s/%s?%s_id=%s", host, kind, path, kind, id)
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if key != "" {
		req.Header.Set("x-rapidapi-key", key)
		req.Header.Set("x-rapidapi-host", host)
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")

	client := &http.Client{Timeout: 6 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to fetch %s", strings.TrimPrefix(path, "details/"))
	}
	return io.ReadAll(resp.Body)
}

// Each section owns a separate destination. A failed section leaves the others available.
func fetchRapidDetails(kind, id string, sections map[string]*[]byte) {
	key := getRapidAPIKey()
	host := getEnv("RAPIDAPI_HOST", DefaultRapidAPIHost)
	var wg sync.WaitGroup
	for path, dest := range sections {
		wg.Go(func() {
			if raw, err := fetchRapidSection(host, key, kind, id, path); err == nil {
				*dest = raw
			}
		})
	}
	wg.Wait()
}

func fetchCompleteMatchDetails(matchID string) ([]byte, error) {
	// 1. Try Direct Single Request first (0 RapidAPI quota used)
	directURL := fmt.Sprintf("https://www.fotmob.com/api/matchDetails?matchId=%s", matchID)
	if data, err := fetchFromFotmob(directURL); err == nil && len(data) > 0 {
		var testMap map[string]interface{}
		if errJson := json.Unmarshal(data, &testMap); errJson == nil {
			if looksLikeMatchDetails(testMap) {
				return data, nil
			}
		}
	}

	// 2. Fallback to RapidAPI sub-requests if direct call fails
	var detailsRaw, lineupRaw, factsRaw, tableRaw, statsRaw []byte
	fetchRapidDetails("match", matchID, map[string]*[]byte{
		"details":        &detailsRaw,
		"details/lineup": &lineupRaw,
		"details/facts":  &factsRaw,
		"details/table":  &tableRaw,
		"details/stats":  &statsRaw,
	})

	if len(detailsRaw) == 0 {
		return nil, fmt.Errorf("failed to fetch base match details")
	}

	var baseMap map[string]interface{}
	if err := json.Unmarshal(detailsRaw, &baseMap); err != nil {
		return nil, err
	}

	// ยืนยันว่าเป็น matchDetails จริง (มี header/general/content)
	// — RapidAPI/Proxy บางตัวตอบ JSON error ด้วย HTTP 200 สำหรับแมตช์ที่ไม่มีจริง
	// ถ้าผ่านเฉย ๆ จะได้ 200 + payload เปล่า -> หน้าเว็บโชว์ Home/Away ปลอมแทน 404
	if !looksLikeMatchDetails(baseMap) {
		return nil, fmt.Errorf("match details จาก sub-request ไม่มี header/general/content (matchId=%s ไม่มีอยู่จริงหรือ upstream ตอบ error)", matchID)
	}

	contentMap := make(map[string]interface{})

	// 1. Lineup
	if len(lineupRaw) > 0 {
		var lineupObj interface{}
		if err := json.Unmarshal(lineupRaw, &lineupObj); err == nil {
			contentMap["lineup"] = lineupObj
		}
	}

	// 2. Facts & H2H Extraction
	if len(factsRaw) > 0 {
		var factsObj map[string]interface{}
		if err := json.Unmarshal(factsRaw, &factsObj); err == nil {
			contentMap["matchFacts"] = factsObj

			// Extract H2H from teamForm if available
			if tf, ok := factsObj["teamForm"].([]interface{}); ok {
				var h2hMatches []map[string]interface{}
				for _, teamGroup := range tf {
					if groupList, ok := teamGroup.([]interface{}); ok {
						for _, item := range groupList {
							if matchItem, ok := item.(map[string]interface{}); ok {
								if tt, ok := matchItem["tooltipText"].(map[string]interface{}); ok {
									hScore, _ := strconv.Atoi(fmt.Sprintf("%v", tt["homeScore"]))
									aScore, _ := strconv.Atoi(fmt.Sprintf("%v", tt["awayScore"]))
									dateStr := fmt.Sprintf("%v", tt["utcTime"])
									if len(dateStr) >= 10 {
										dateStr = dateStr[:10]
									}
									h2hMatches = append(h2hMatches, map[string]interface{}{
										"date": dateStr,
										"time": dateStr,
										"home": map[string]interface{}{
											"name":  tt["homeTeam"],
											"score": hScore,
										},
										"away": map[string]interface{}{
											"name":  tt["awayTeam"],
											"score": aScore,
										},
									})
								}
							}
						}
					}
				}
				if len(h2hMatches) > 0 {
					contentMap["h2h"] = map[string]interface{}{
						"matches": h2hMatches,
					}
				}
			}
		}
	}

	// 3. Table
	if len(tableRaw) > 0 {
		var tableObj interface{}
		if err := json.Unmarshal(tableRaw, &tableObj); err == nil {
			contentMap["table"] = tableObj
		}
	}

	// 4. Stats
	if len(statsRaw) > 0 {
		var statsObj interface{}
		if err := json.Unmarshal(statsRaw, &statsObj); err == nil {
			contentMap["stats"] = statsObj
		}
	}

	baseMap["content"] = contentMap

	return json.Marshal(baseMap)
}

func fetchTeamSection(teamID, section string) ([]byte, error) {
	rapidHost := getEnv("RAPIDAPI_HOST", DefaultRapidAPIHost)
	raw, err := fetchRapidSection(rapidHost, getRapidAPIKey(), "team", teamID, "details/"+section)
	if err != nil {
		return nil, err
	}
	var data any
	if json.Unmarshal(raw, &data) != nil {
		return raw, nil
	}
	result := map[string]any{section: data}
	if section == "fixtures" {
		result["allFixtures"] = data
	}
	return json.Marshal(result)
}

func fetchCompleteTeamDetails(teamID string) ([]byte, error) {
	// 1. Try Direct Single Request first (0 RapidAPI quota used)
	directURL := fmt.Sprintf("https://www.fotmob.com/api/teams?id=%s", teamID)
	if data, err := fetchFromFotmob(directURL); err == nil && len(data) > 0 {
		var testMap map[string]interface{}
		if errJson := json.Unmarshal(data, &testMap); errJson == nil {
			if _, hasDetails := testMap["details"]; hasDetails || testMap["overview"] != nil || testMap["name"] != nil {
				return data, nil
			}
		}
	}

	// 2. Fallback to RapidAPI sub-requests if direct call fails
	var detailsRaw, overviewRaw, squadRaw, fixRaw []byte
	fetchRapidDetails("team", teamID, map[string]*[]byte{
		"details":          &detailsRaw,
		"details/overview": &overviewRaw,
		"details/squad":    &squadRaw,
		"details/fixtures": &fixRaw,
	})

	if len(detailsRaw) == 0 && len(overviewRaw) == 0 {
		return nil, fmt.Errorf("failed to fetch team info")
	}

	resultMap := make(map[string]interface{})

	// 1. Details
	var detMap map[string]interface{}
	if len(detailsRaw) > 0 {
		if err := json.Unmarshal(detailsRaw, &detMap); err == nil {
			resultMap["details"] = detMap
			resultMap["name"] = detMap["name"]
			resultMap["country"] = detMap["country"]
		}
	}

	// 2. Overview
	if len(overviewRaw) > 0 {
		var overMap map[string]interface{}
		if err := json.Unmarshal(overviewRaw, &overMap); err == nil {
			resultMap["overview"] = overMap
			if tf, ok := overMap["teamForm"].([]interface{}); ok {
				var formList []string
				for _, item := range tf {
					if m, ok := item.(map[string]interface{}); ok {
						if rs, ok := m["resultString"].(string); ok && rs != "" {
							formList = append(formList, rs)
						}
					}
				}
				if len(formList) > 0 {
					overMap["form"] = formList
					resultMap["teamForm"] = formList
				}
			}
			if nm, ok := overMap["nextMatch"]; ok {
				resultMap["nextMatch"] = nm
			}
			if tp, ok := overMap["topPlayers"]; ok {
				resultMap["topPlayers"] = tp
			}
			if ven, ok := overMap["venue"]; ok {
				resultMap["venue"] = ven
			}
			if tab, ok := overMap["table"]; ok {
				resultMap["table"] = tab
			}
			if tr, ok := overMap["transfers"]; ok {
				resultMap["transfers"] = tr
			}
		}
	}

	// 3. Squad
	if len(squadRaw) > 0 {
		var squadList interface{}
		if err := json.Unmarshal(squadRaw, &squadList); err == nil {
			resultMap["squad"] = squadList
		}
	}

	// 4. Fixtures
	if len(fixRaw) > 0 {
		var fixList interface{}
		if err := json.Unmarshal(fixRaw, &fixList); err == nil {
			resultMap["fixtures"] = map[string]interface{}{
				"fixtures":    fixList,
				"allFixtures": fixList,
			}
		}
	}

	return json.Marshal(resultMap)
}

func fetchCompleteLeagueDetails(leagueID string) ([]byte, error) {
	// 1. Try Direct Single Request first (0 RapidAPI quota used)
	directURL := fmt.Sprintf("https://www.fotmob.com/api/leagues?id=%s", leagueID)
	if data, err := fetchFromFotmob(directURL); err == nil && len(data) > 0 {
		var testMap map[string]interface{}
		if errJson := json.Unmarshal(data, &testMap); errJson == nil {
			if _, hasTable := testMap["table"]; hasTable || testMap["details"] != nil {
				return data, nil
			}
		}
	}

	// 2. Fallback to RapidAPI sub-requests if direct call fails
	var detailsRaw, tableRaw, fixRaw, playerStatsRaw, teamStatsRaw, transfersRaw []byte
	fetchRapidDetails("league", leagueID, map[string]*[]byte{
		"details":              &detailsRaw,
		"details/table":        &tableRaw,
		"details/fixtures":     &fixRaw,
		"details/player-stats": &playerStatsRaw,
		"details/team-stats":   &teamStatsRaw,
		"details/transfers":    &transfersRaw,
	})

	if len(detailsRaw) == 0 && len(tableRaw) == 0 {
		return nil, fmt.Errorf("failed to fetch league info")
	}

	resultMap := make(map[string]interface{})

	// 1. Details
	var detMap map[string]interface{}
	if len(detailsRaw) > 0 {
		if err := json.Unmarshal(detailsRaw, &detMap); err == nil {
			resultMap["details"] = detMap
			if name, ok := detMap["name"]; ok {
				resultMap["name"] = name
			}
			if country, ok := detMap["country"]; ok {
				resultMap["country"] = country
			}
			if season, ok := detMap["selectedSeason"]; ok {
				resultMap["selectedSeason"] = season
			}
		}
	}
	if detMap == nil {
		detMap = map[string]interface{}{
			"id":             leagueID,
			"name":           "League",
			"country":        "INT",
			"selectedSeason": "2024/2025",
		}
		resultMap["details"] = detMap
	}

	// 2. Table
	if len(tableRaw) > 0 {
		var tableObj interface{}
		if err := json.Unmarshal(tableRaw, &tableObj); err == nil {
			resultMap["table"] = tableObj
		}
	}

	// 3. Fixtures
	if len(fixRaw) > 0 {
		var fixList interface{}
		if err := json.Unmarshal(fixRaw, &fixList); err == nil {
			resultMap["fixtures"] = fixList
			resultMap["matches"] = map[string]interface{}{
				"allMatches": fixList,
			}
		}
	}

	// 4. Stats (Players & Teams)
	statsMap := make(map[string]interface{})
	if len(playerStatsRaw) > 0 {
		var pStats interface{}
		if err := json.Unmarshal(playerStatsRaw, &pStats); err == nil {
			statsMap["players"] = pStats
			if pList, ok := pStats.([]interface{}); ok && len(pList) > 0 {
				if firstCat, ok := pList[0].(map[string]interface{}); ok {
					if topThree, ok := firstCat["topThree"]; ok {
						statsMap["topScorers"] = topThree
					}
				}
			}
		}
	}
	if len(teamStatsRaw) > 0 {
		var tStats interface{}
		if err := json.Unmarshal(teamStatsRaw, &tStats); err == nil {
			statsMap["teams"] = tStats
		}
	}
	resultMap["stats"] = statsMap

	// 5. Transfers
	if len(transfersRaw) > 0 {
		var transList interface{}
		if err := json.Unmarshal(transfersRaw, &transList); err == nil {
			resultMap["transfers"] = transList
		}
	}

	seasonsList := []string{"2026/2027", "2025/2026", "2024/2025", "2023/2024", "2022/2023"}
	resultMap["allAvailableSeasons"] = seasonsList
	resultMap["seasonsWithLinks"] = seasonsList

	return json.Marshal(resultMap)
}
