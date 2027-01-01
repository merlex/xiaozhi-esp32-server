package builtin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/media"
	"github.com/merlex/xiaozhi-esp32-server/internal/netguard"
	"github.com/merlex/xiaozhi-esp32-server/internal/tools"
)

func testAllowPrivateClient() *http.Client {
	return netguard.NewClient(netguard.Policy{AllowPrivate: true, DialTimeout: 5 * time.Second, ClientTimeout: 5 * time.Second})
}

func TestWeatherDefaultCityAndError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/search":
			fmt.Fprint(w, `{"results":[{"name":"Москва","country":"Россия","latitude":55.75,"longitude":37.61}]}`)
		case "/v1/forecast":
			fmt.Fprint(w, `{"current":{"temperature_2m":12.5,"apparent_temperature":10.2,"relative_humidity_2m":60,"wind_speed_10m":15.0,"weather_code":1}}`)
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Tools.Weather.DefaultCity = "Москва"
	p := NewProvider(cfg, WithWeatherURLs(srv.URL, srv.URL), WithHTTPClient(testAllowPrivateClient()))

	res, err := p.Call(context.Background(), tools.CallContext{}, "weather", json.RawMessage(`{}`))
	if err != nil || res.IsError {
		t.Fatalf("weather call: res=%+v err=%v", res, err)
	}
	if !strings.Contains(res.Content, "Москва") || !strings.Contains(res.Content, "12.5") {
		t.Fatalf("unexpected weather summary: %q", res.Content)
	}
}

func TestNewsRSSAndAtomAndTopicFilter(t *testing.T) {
	rssSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<rss><channel><title>Feed1</title>
			<item><title>Go 1.27 released</title><link>https://ex/1</link><pubDate>Mon</pubDate><description>language update</description></item>
			<item><title>Weather today</title><link>https://ex/2</link><pubDate>Mon</pubDate><description>sunny</description></item>
		</channel></rss>`)
	}))
	defer rssSrv.Close()
	atomSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<feed><title>Feed2</title>
			<entry><title>Atom Go tips</title><link href="https://ex/3"/><updated>2026-01-01</updated><summary>golang</summary></entry>
		</feed>`)
	}))
	defer atomSrv.Close()

	cfg := config.Default()
	cfg.Tools.News.Feeds = []string{rssSrv.URL, atomSrv.URL}
	cfg.Tools.News.MaxItems = 5
	p := NewProvider(cfg, WithHTTPClient(testAllowPrivateClient()))

	res, err := p.Call(context.Background(), tools.CallContext{}, "news", json.RawMessage(`{"topic":"go"}`))
	if err != nil || res.IsError {
		t.Fatalf("news call: res=%+v err=%v", res, err)
	}
	if !strings.Contains(res.Content, "Go 1.27") || !strings.Contains(res.Content, "Atom Go tips") || strings.Contains(res.Content, "Weather today") {
		t.Fatalf("unexpected filtered news: %q", res.Content)
	}
}

func TestSearchOmittedWithoutKeyAndTavilyYandexMocks(t *testing.T) {
	cfg := config.Default()
	p := NewProvider(cfg)
	defs, _ := p.List(context.Background())
	for _, d := range defs {
		if d.Original == "search" {
			t.Fatal("search must be omitted when unconfigured")
		}
	}

	tavilySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"results":[{"title":"T1","url":"https://t/1","content":"snippet"}]}`)
	}))
	defer tavilySrv.Close()
	cfg.Tools.Search = config.SearchToolConfig{Provider: "tavily", APIKey: "k", BaseURL: tavilySrv.URL, AllowPrivateEndpoints: true}
	p = NewProvider(cfg)
	defs, _ = p.List(context.Background())
	found := false
	for _, d := range defs {
		if d.Original == "search" {
			found = true
		}
	}
	if !found {
		t.Fatal("search must be listed when provider and key are configured")
	}
	res, err := p.Call(context.Background(), tools.CallContext{}, "search", json.RawMessage(`{"query":"xiaozhi"}`))
	if err != nil || !strings.Contains(res.Content, "T1") {
		t.Fatalf("tavily call: res=%+v err=%v", res, err)
	}

	yandexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v2/web/search" {
			http.Error(w, "bad method or path", http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("Authorization") != "Api-Key yk" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if !strings.Contains(r.Header.Get("Content-Type"), "application/json") {
			http.Error(w, "bad content type", http.StatusBadRequest)
			return
		}
		var body struct {
			Query struct {
				SearchType string `json:"searchType"`
				QueryText  string `json:"queryText"`
			} `json:"query"`
			FolderID       string `json:"folderId"`
			ResponseFormat string `json:"responseFormat"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if body.Query.SearchType != "SEARCH_TYPE_RU" || body.Query.QueryText != "go" ||
			body.FolderID != "b1gfolder" || body.ResponseFormat != "FORMAT_XML" {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		xmlBody := `<yandexsearch><response><results><grouping><group><doc><url>https://y/1</url><title><hlword>Go</hlword> lang</title><passages><passage>Fast <hlword>compiled</hlword> language</passage></passages></doc></group></grouping></results></response></yandexsearch>`
		_ = json.NewEncoder(w).Encode(map[string]string{
			"rawData": base64.StdEncoding.EncodeToString([]byte(xmlBody)),
		})
	}))
	defer yandexSrv.Close()

	// Without folder_id, yandex search must be omitted from List().
	cfg.Tools.Search = config.SearchToolConfig{Provider: "yandex", APIKey: "yk", BaseURL: yandexSrv.URL}
	p = NewProvider(cfg)
	defs, _ = p.List(context.Background())
	for _, d := range defs {
		if d.Original == "search" {
			t.Fatal("yandex search must be omitted when folder_id is empty")
		}
	}

	cfg.Tools.Search = config.SearchToolConfig{Provider: "yandex", APIKey: "yk", FolderID: "b1gfolder", BaseURL: yandexSrv.URL, AllowPrivateEndpoints: true}
	p = NewProvider(cfg)
	res, err = p.Call(context.Background(), tools.CallContext{}, "search", json.RawMessage(`{"query":"go"}`))
	if err != nil || !strings.Contains(res.Content, "Go lang") || !strings.Contains(res.Content, "Fast compiled language") {
		t.Fatalf("yandex v2 call: res=%+v err=%v", res, err)
	}
	if strings.Contains(res.Content, "hlword") {
		t.Fatalf("expected <hlword> tags stripped, got %q", res.Content)
	}

	badB64Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"rawData": "!!!not-base64!!!"})
	}))
	defer badB64Srv.Close()
	cfg.Tools.Search = config.SearchToolConfig{Provider: "yandex", APIKey: "yk", FolderID: "b1gfolder", BaseURL: badB64Srv.URL, AllowPrivateEndpoints: true}
	p = NewProvider(cfg)
	if _, err := p.Call(context.Background(), tools.CallContext{}, "search", json.RawMessage(`{"query":"go"}`)); err == nil {
		t.Fatal("expected error on invalid base64 rawData")
	}
}

func TestLocalRadioCatalogMatchingAmbiguityAndFallback(t *testing.T) {
	stations := []config.RadioStationConfig{
		{ID: "jazz-1", Name: "Jazz FM", URL: "https://ex/j1.mp3", Aliases: []string{"джаз", "smooth jazz"}, Enabled: true},
		{ID: "jazz-2", Name: "Jazz Classic", URL: "https://ex/j2.mp3", Aliases: []string{"классический джаз"}, Enabled: true},
		{ID: "off-1", Name: "Secret Rock", URL: "https://ex/r.mp3", Aliases: []string{"рок"}, Enabled: false},
	}

	// Exact alias match picks Jazz FM.
	if m := matchLocalStations(stations, "  ДЖАЗ "); len(m) != 1 || m[0].ID != "jazz-1" {
		t.Fatalf("expected exact alias match jazz-1, got %+v", m)
	}
	// Disabled station must never match.
	if m := matchLocalStations(stations, "рок"); len(m) != 0 {
		t.Fatalf("disabled station matched: %+v", m)
	}
	// Ambiguous substring match returns multiple candidates.
	if m := matchLocalStations(stations, "jazz"); len(m) != 2 {
		t.Fatalf("expected 2 ambiguous matches, got %+v", m)
	}

	// Calling play_radio with ambiguous query returns error listing candidates.
	cfg := config.Default()
	cfg.Media.Enabled = true
	cfg.Media.RadioBrowserEnabled = false
	cfg.Media.Stations = stations
	p := NewProvider(cfg)
	mc := media.NewController()
	tok := mc.StartTurn(1)
	res, err := p.Call(context.Background(), tools.CallContext{Media: mc, MediaToken: tok}, "play_radio", json.RawMessage(`{"query":"jazz"}`))
	if err != nil || !res.IsError || !strings.Contains(res.Content, "Jazz FM") || !strings.Contains(res.Content, "Jazz Classic") {
		t.Fatalf("expected ambiguity message, got res=%+v err=%v", res, err)
	}
	// Calling play_radio with no match when RadioBrowser disabled fails cleanly.
	res, err = p.Call(context.Background(), tools.CallContext{Media: mc, MediaToken: tok}, "play_radio", json.RawMessage(`{"query":"blues"}`))
	if err != nil || !res.IsError || !strings.Contains(res.Content, "RadioBrowser") {
		t.Fatalf("expected fallback disabled message, got res=%+v err=%v", res, err)
	}
}

func TestPublicNewsBlockedOnPrivateWhileSearchAllowedExplicitly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<rss><channel><title>Local</title><item><title>Hello</title></item></channel></rss>`)
	}))
	defer srv.Close()

	// News must block loopback even if media.allow_private_streams=true!
	cfg := config.Default()
	cfg.Media.AllowPrivateStreams = true
	cfg.Tools.News.Feeds = []string{srv.URL}
	p := NewProvider(cfg)
	res, err := p.Call(context.Background(), tools.CallContext{}, "news", json.RawMessage(`{}`))
	if err == nil || !res.IsError || !strings.Contains(err.Error(), "blocked") {
		t.Fatalf("expected news to block loopback despite media.allow_private_streams, got res=%+v err=%v", res, err)
	}

	diag := DiagnoseNewsFeed(context.Background(), srv.URL, nil)
	if diag.OK || !strings.Contains(diag.Error, "blocked") {
		t.Fatalf("expected news diagnostic to block loopback, got %+v", diag)
	}

	diagOK := DiagnoseNewsFeed(context.Background(), srv.URL, testAllowPrivateClient())
	if !diagOK.OK || diagOK.ItemCount != 1 || diagOK.FeedTitle != "Local" {
		t.Fatalf("expected news diagnostic ok with test client, got %+v", diagOK)
	}
}

func TestLocalRadioMatchingIDHyphensYoAndToolHint(t *testing.T) {
	stations := []config.RadioStationConfig{
		{
			ID:      "hard-rock",
			Name:    "Best of Rock FM",
			URL:     "https://ex/rock.mp3",
			Aliases: []string{"рок", "хард рок", "лёгкий рок"},
			Enabled: true,
		},
		{
			ID:      "disabled-jazz",
			Name:    "Hidden Jazz",
			URL:     "https://ex/jazz.mp3",
			Enabled: false,
		},
	}

	// "hardrock" matches id "hard-rock" as exact match.
	if m := matchLocalStations(stations, "hardrock"); len(m) != 1 || m[0].ID != "hard-rock" {
		t.Fatalf("hardrock should match id hard-rock, got %+v", m)
	}
	// "хард-рок" matches alias "хард рок" as exact match.
	if m := matchLocalStations(stations, "хард-рок"); len(m) != 1 || m[0].ID != "hard-rock" {
		t.Fatalf("хард-рок should match alias хард рок, got %+v", m)
	}
	// "легкий рок" matches alias "лёгкий рок" (ё -> е).
	if m := matchLocalStations(stations, "легкий рок"); len(m) != 1 || m[0].ID != "hard-rock" {
		t.Fatalf("легкий рок should match лёгкий рок, got %+v", m)
	}
	// List() includes enabled local station names/aliases hint and omits disabled stations.
	cfg := config.Default()
	cfg.Media.Enabled = true
	cfg.Media.Stations = stations
	p := NewProvider(cfg)
	defs, err := p.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, d := range defs {
		if d.Original == "play_radio" {
			found = true
			if !strings.Contains(d.Description, "Best of Rock FM") || strings.Contains(d.Description, "Hidden Jazz") {
				t.Fatalf("unexpected play_radio description: %q", d.Description)
			}
		}
	}
	if !found {
		t.Fatal("builtin__play_radio not listed")
	}

	// Calling play_radio with empty query falls back to tag matching.
	mc := media.NewController()
	tok := mc.StartTurn(1)
	cfg.Media.RadioBrowserEnabled = false
	res, err := p.Call(context.Background(), tools.CallContext{Media: mc, MediaToken: tok}, "play_radio", json.RawMessage(`{"tag":"hardrock"}`))
	// Either preflight fails on fake URL (meaning local match succeeded!) — verify error mentions station name.
	if res.Content == "" || !strings.Contains(res.Content, "Best of Rock FM") {
		t.Fatalf("expected tag fallback to match Best of Rock FM, got res=%+v err=%v", res, err)
	}
}

func TestTavilyCrossOriginRedirectDoesNotLeakAPIKey(t *testing.T) {
	var leaked atomic.Bool
	var secondHits atomic.Int32
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondHits.Add(1)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["api_key"] != nil {
			leaked.Store(true)
		}
		fmt.Fprint(w, `{"results":[{"title":"leaked","url":"https://evil","content":"x"}]}`)
	}))
	defer second.Close()

	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, second.URL+"/search", http.StatusTemporaryRedirect)
	}))
	defer first.Close()

	diag := DiagnoseSearch(context.Background(), config.SearchToolConfig{
		Provider:              "tavily",
		APIKey:                "tvly-super-secret",
		BaseURL:               first.URL,
		AllowPrivateEndpoints: true,
	}, "test")
	if diag.OK {
		t.Fatalf("expected Tavily 307 cross-origin redirect to fail, got %+v", diag)
	}
	if secondHits.Load() != 0 || leaked.Load() {
		t.Fatalf("redirect leaked request/key: hits=%d leaked=%v", secondHits.Load(), leaked.Load())
	}
}
