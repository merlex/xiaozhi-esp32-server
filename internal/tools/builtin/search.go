package builtin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/merlex/xiaozhi-esp32-server/internal/tools"
)

func searchToolDef() tools.ToolDef {
	return tools.ToolDef{
		Name:        "builtin__search",
		Original:    "search",
		Provider:    "builtin",
		Description: "Поиск актуальной информации в интернете через настроенного провайдера.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","description":"Поисковый запрос"}},"required":["query"]}`),
	}
}

func (p *Provider) callSearch(ctx context.Context, args json.RawMessage) (tools.Result, error) {
	var in struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return tools.Result{Content: "некорректные аргументы поиска", IsError: true}, err
	}
	q := strings.TrimSpace(in.Query)
	if q == "" {
		return tools.Result{Content: "пустой поисковый запрос", IsError: true}, nil
	}
	switch strings.ToLower(strings.TrimSpace(p.cfg.Tools.Search.Provider)) {
	case "tavily":
		return p.searchTavily(ctx, q)
	case "yandex":
		return p.searchYandex(ctx, q)
	default:
		return tools.Result{Content: "провайдер поиска не поддерживается", IsError: true}, fmt.Errorf("unsupported search provider")
	}
}

func (p *Provider) searchTavily(ctx context.Context, query string) (tools.Result, error) {
	base := strings.TrimRight(strings.TrimSpace(p.cfg.Tools.Search.BaseURL), "/")
	if base == "" {
		base = "https://api.tavily.com"
	}
	payload, _ := json.Marshal(map[string]any{
		"api_key":     p.cfg.Tools.Search.APIKey,
		"query":       query,
		"max_results": 5,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/search", bytes.NewReader(payload))
	if err != nil {
		return tools.Result{IsError: true}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.searchClient.Do(req)
	if err != nil {
		return tools.Result{IsError: true}, fmt.Errorf("tavily request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return tools.Result{IsError: true}, fmt.Errorf("tavily http %d", resp.StatusCode)
	}
	var out struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return tools.Result{IsError: true}, fmt.Errorf("tavily decode: %w", err)
	}
	if len(out.Results) == 0 {
		return tools.Result{Content: "ничего не найдено"}, nil
	}
	var b strings.Builder
	for i, r := range out.Results {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%d. %s — %s (%s)", i+1, strings.TrimSpace(r.Title), strings.TrimSpace(r.Content), strings.TrimSpace(r.URL))
	}
	return tools.Result{Content: b.String()}, nil
}

var xmlTagRe = regexp.MustCompile(`<[^>]+>`)

func cleanXMLText(inner string) string {
	s := xmlTagRe.ReplaceAllString(inner, "")
	return strings.Join(strings.Fields(s), " ")
}

func (p *Provider) searchYandex(ctx context.Context, query string) (tools.Result, error) {
	if strings.TrimSpace(p.cfg.Tools.Search.FolderID) == "" {
		return tools.Result{Content: "не задан tools.search.folder_id для Yandex Search API v2", IsError: true}, fmt.Errorf("yandex search missing folder_id")
	}
	endpoint := strings.TrimRight(strings.TrimSpace(p.cfg.Tools.Search.BaseURL), "/")
	if endpoint == "" {
		endpoint = "https://searchapi.api.cloud.yandex.net/v2/web/search"
	} else if !strings.HasSuffix(endpoint, "/v2/web/search") {
		endpoint += "/v2/web/search"
	}
	payload, err := json.Marshal(map[string]any{
		"query": map[string]any{
			"searchType": "SEARCH_TYPE_RU",
			"queryText":  query,
		},
		"folderId":       strings.TrimSpace(p.cfg.Tools.Search.FolderID),
		"responseFormat": "FORMAT_XML",
	})
	if err != nil {
		return tools.Result{IsError: true}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return tools.Result{IsError: true}, err
	}
	req.Header.Set("Authorization", "Api-Key "+strings.TrimSpace(p.cfg.Tools.Search.APIKey))
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.searchClient.Do(req)
	if err != nil {
		return tools.Result{IsError: true}, fmt.Errorf("yandex search request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return tools.Result{IsError: true}, fmt.Errorf("yandex search http %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return tools.Result{IsError: true}, err
	}
	var apiResp struct {
		RawData string `json:"rawData"`
	}
	if err := json.Unmarshal(body, &apiResp); err != nil {
		return tools.Result{IsError: true}, fmt.Errorf("yandex v2 json decode: %w", err)
	}
	if strings.TrimSpace(apiResp.RawData) == "" {
		return tools.Result{IsError: true}, fmt.Errorf("yandex v2 missing rawData")
	}
	rawXML, err := base64.StdEncoding.DecodeString(apiResp.RawData)
	if err != nil {
		return tools.Result{IsError: true}, fmt.Errorf("yandex v2 rawData base64 decode: %w", err)
	}
	var yxml struct {
		Groups []struct {
			Doc struct {
				URL       string `xml:"url"`
				TitleNode struct {
					Raw string `xml:",innerxml"`
				} `xml:"title"`
				Headline struct {
					Raw string `xml:",innerxml"`
				} `xml:"headline"`
				Passages []struct {
					Raw string `xml:",innerxml"`
				} `xml:"passages>passage"`
			} `xml:"doc"`
		} `xml:"response>results>grouping>group"`
	}
	if err := xml.Unmarshal(rawXML, &yxml); err != nil {
		return tools.Result{IsError: true}, fmt.Errorf("yandex xml decode: %w", err)
	}
	if len(yxml.Groups) == 0 {
		return tools.Result{Content: "ничего не найдено"}, nil
	}
	var b strings.Builder
	for i, g := range yxml.Groups {
		if i >= 5 {
			break
		}
		if i > 0 {
			b.WriteByte('\n')
		}
		title := cleanXMLText(g.Doc.TitleNode.Raw)
		snippet := cleanXMLText(g.Doc.Headline.Raw)
		if snippet == "" && len(g.Doc.Passages) > 0 {
			snippet = cleanXMLText(g.Doc.Passages[0].Raw)
		}
		fmt.Fprintf(&b, "%d. %s — %s (%s)", i+1, title, snippet, strings.TrimSpace(g.Doc.URL))
	}
	return tools.Result{Content: b.String()}, nil
}
