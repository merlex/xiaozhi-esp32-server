package media

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// Station represents a RadioBrowser search hit.
type Station struct {
	Name        string `json:"name"`
	URL         string `json:"url"`
	URLResolved string `json:"url_resolved"`
	Codec       string `json:"codec"`
	Bitrate     int    `json:"bitrate"`
	Country     string `json:"country"`
}

// StreamURL returns the preferred stream URL (url_resolved over url).
func (s Station) StreamURL() string {
	if u := strings.TrimSpace(s.URLResolved); u != "" {
		return u
	}
	return strings.TrimSpace(s.URL)
}

// SearchStations queries RadioBrowser for MP3 streams matching name/tag/country.
func SearchStations(ctx context.Context, client *http.Client, baseURL, query, tag, country string, limit int) ([]Station, error) {
	if client == nil {
		client = http.DefaultClient
	}
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = "https://de1.api.radio-browser.info"
	}
	if limit <= 0 {
		limit = 5
	}
	q := url.Values{}
	q.Set("codec", "MP3")
	q.Set("hidebroken", "true")
	q.Set("order", "votes")
	q.Set("reverse", "true")
	q.Set("limit", fmt.Sprintf("%d", limit))
	if s := strings.TrimSpace(query); s != "" {
		q.Set("name", s)
	}
	if s := strings.TrimSpace(tag); s != "" {
		q.Set("tag", s)
	}
	if s := strings.TrimSpace(country); s != "" {
		q.Set("country", s)
	}
	endpoint := base + "/json/stations/search?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "xiaozhi-go/0.1")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("radiobrowser request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("radiobrowser http %d", resp.StatusCode)
	}
	var stations []Station
	if err := json.NewDecoder(resp.Body).Decode(&stations); err != nil {
		return nil, fmt.Errorf("radiobrowser decode: %w", err)
	}
	return stations, nil
}
