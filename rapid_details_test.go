package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

type rapidTestTransport struct{}

func (rapidTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	status := http.StatusNotFound
	if req.URL.String() == "https://example.test/api/fotmob/v1/team/details/fixtures?team_id=42" &&
		req.Header.Get("x-rapidapi-key") == "test" && req.Header.Get("x-rapidapi-host") == "example.test" {
		status = http.StatusOK
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("[1]"))}, nil
}

func TestRapidDetailsPartialFailure(t *testing.T) {
	t.Setenv("RAPIDAPI_HOST", "example.test")
	t.Setenv("RAPIDAPI_KEY", "test")
	original := http.DefaultTransport
	http.DefaultTransport = rapidTestTransport{}
	t.Cleanup(func() { http.DefaultTransport = original })

	var fixtures, squad []byte
	fetchRapidDetails("team", "42", map[string]*[]byte{"details/fixtures": &fixtures, "details/squad": &squad})
	if string(fixtures) != "[1]" || squad != nil {
		t.Fatalf("fixtures=%s squad=%s", fixtures, squad)
	}
	data, err := fetchTeamSection("42", "fixtures")
	if err != nil || string(data) != `{"allFixtures":[1],"fixtures":[1]}` {
		t.Fatalf("fixtures response=%s err=%v", data, err)
	}
}
