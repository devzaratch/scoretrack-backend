// Test-only local viewer for the OpenLigaDB and StatsBomb samples.
package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

type sampleRecord struct {
	Source string
	Match  RealMatch
	Detail json.RawMessage
}

func TestOpenFootballSamples(t *testing.T) {
	data, err := os.ReadFile("testdata/open-sources/sample.json")
	if err != nil {
		t.Fatal(err)
	}
	var records []sampleRecord
	if err := json.Unmarshal(data, &records); err != nil {
		t.Fatal(err)
	}
	bangkok := time.FixedZone("ICT", 7*3600)
	byDate := map[string][]RealMatch{}
	byID := map[string]sampleRecord{}
	for _, r := range records {
		start, err := time.Parse(time.RFC3339, r.Match.MatchTime)
		if err != nil {
			t.Fatal(err)
		}
		day := start.In(bangkok).Format("20060102")
		byDate[day] = append(byDate[day], r.Match)
		byID[strconv.Itoa(r.Match.MatchID)] = r
	}
	if len(records) != 10 || len(byID) != 10 {
		t.Fatal("expected 10 distinct matches")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hub := NewLiveHub()
	oldHub := GlobalLiveHub
	GlobalLiveHub = hub
	defer func() { GlobalLiveHub = oldHub }()
	go hub.RunContext(ctx)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		origin := c.GetHeader("Origin")
		if isAllowedHTTPRequestOrigin(origin) {
			c.Header("Access-Control-Allow-Origin", origin)
		}
	})
	router.GET("/ws/live", handleWebSocket)
	router.GET("/api/matches", func(c *gin.Context) {
		list := byDate[c.Query("date")]
		if list == nil {
			list = []RealMatch{}
		}
		if len(list) > 0 {
			c.Header("X-Data-Source", byID[strconv.Itoa(list[0].MatchID)].Source)
		}
		c.JSON(200, list)
	})
	router.GET("/api/match/:id", func(c *gin.Context) {
		r, ok := byID[c.Param("id")]
		if !ok {
			c.Status(404)
			return
		}
		c.Header("X-Data-Source", r.Source)
		c.Data(200, "application/json", r.Detail)
	})
	// Replay frames use the real hub, detector and scoring rules without contacting FCM or user storage.
	s := httptest.NewServer(router)
	defer s.Close()
	dial := func() *websocket.Conn {
		c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(s.URL, "http")+"/ws/live", nil)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := dial()
	defer func() { c.Close() }()
	detector := NewGoalDetector()
	r := byID["3869151"]
	var detail struct {
		Content struct {
			MatchFacts struct {
				Events struct {
					Events []struct {
						Type, Time string
						IsHome     bool
					}
				}
			}
		}
	}
	if err := json.Unmarshal(r.Detail, &detail); err != nil {
		t.Fatal(err)
	}
	home, away := 0, 0
	var replay [][]gin.H
	send := func(status, want string) {
		signals := detector.computeEvents(r.Match.MatchID, home, away, status, r.Match.HomeTeam.Name, r.Match.AwayTeam.Name)
		if len(signals) != 1 || signals[0].Kind != want {
			t.Fatalf("signals for %s: %v", status, signals)
		}
		// Wait for the upgrade's asynchronous registration before broadcasting.
		deadline := time.Now().Add(2 * time.Second)
		for hub.ClientCount() == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		frame := []gin.H{{"match_id": r.Match.MatchID, "home_score": home, "away_score": away, "status": status}}
		replay = append(replay, frame)
		hub.BroadcastJSON(frame)
		c.SetReadDeadline(time.Now().Add(2 * time.Second))
		var frames []struct {
			Home   int `json:"home_score"`
			Away   int `json:"away_score"`
			Status string
		}
		if err := c.ReadJSON(&frames); err != nil {
			t.Fatal(err)
		}
		if len(frames) != 1 || frames[0].Home != home || frames[0].Away != away || frames[0].Status != status {
			t.Fatal(frames)
		}
	}
	send("1'", "kickoff")
	for _, event := range detail.Content.MatchFacts.Events.Events {
		if event.Type != "goal" {
			continue
		}
		if event.IsHome {
			home++
		} else {
			away++
		}
		send(event.Time+"'", "goal")
		if home == 1 && away == 0 {
			c.Close()
			deadline := time.Now().Add(2 * time.Second)
			for hub.ClientCount() > 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			c = dial()
		}
	}
	send("FT", "ft")
	if home != 2 || away != 1 {
		t.Fatal(home, away)
	}
	for _, r := range records {
		result := MatchResult{r.Match.HomeTeam.Score, r.Match.AwayTeam.Score, true}
		pred := map[string]interface{}{"home": result.Home, "away": result.Away}
		if points, finished := scorePrediction(pred, &result); points != 3 || !finished {
			t.Fatal(r.Match.MatchID, points)
		}
	}
	if port := os.Getenv("SCORETRACK_SAMPLE_PORT"); port != "" {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			t.Fatal(err)
		}
		// Local test controller. Only recorded frames are accepted.
		c.Close()
		router.POST("/sample/frame/:index", func(ctx *gin.Context) {
			index, err := strconv.Atoi(ctx.Param("index"))
			if ctx.GetHeader("X-Sample-Replay") != "1" || ctx.GetHeader("Origin") != "" || err != nil || index < 0 || index >= len(replay) {
				ctx.Status(400)
				return
			}
			hub.BroadcastJSON(replay[index])
			ctx.Status(204)
		})
		t.Log("Serving historical samples on 127.0.0.1:" + port)
		t.Fatal(http.ListenAndServe("127.0.0.1:"+port, router))
	}
}
