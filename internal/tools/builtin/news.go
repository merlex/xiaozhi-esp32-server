package builtin

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/merlex/xiaozhi-esp32-server/internal/tools"
)

func newsToolDef() tools.ToolDef {
	return tools.ToolDef{
		Name:        "builtin__news",
		Original:    "news",
		Provider:    "builtin",
		Description: "Получить свежие заголовки новостей из настроенных RSS/Atom-лент с необязательным фильтром по теме.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"topic":{"type":"string","description":"Ключевое слово для фильтрации (опционально)"},"limit":{"type":"integer","description":"Максимум новостей (опционально)"}}}`),
	}
}

type feedItem struct {
	Source  string
	Title   string
	Link    string
	PubDate string
	Desc    string
}

func (p *Provider) callNews(ctx context.Context, args json.RawMessage) (tools.Result, error) {
	var in struct {
		Topic string `json:"topic"`
		Limit int    `json:"limit"`
	}
	if len(args) > 0 && string(args) != "null" {
		_ = json.Unmarshal(args, &in)
	}
	feeds := p.cfg.Tools.News.Feeds
	if len(feeds) == 0 {
		return tools.Result{Content: "RSS-ленты не настроены", IsError: true}, nil
	}
	maxItems := p.cfg.Tools.News.MaxItems
	if maxItems <= 0 {
		maxItems = 5
	}
	limit := maxItems
	if in.Limit > 0 && in.Limit < limit {
		limit = in.Limit
	}
	topic := strings.ToLower(strings.TrimSpace(in.Topic))

	var collected []feedItem
	var lastErr error
	for _, feedURL := range feeds {
		items, err := p.fetchFeed(ctx, feedURL)
		if err != nil {
			lastErr = err
			continue
		}
		for _, it := range items {
			if topic != "" {
				hay := strings.ToLower(it.Title + " " + it.Desc)
				if !strings.Contains(hay, topic) {
					continue
				}
			}
			collected = append(collected, it)
			if len(collected) >= limit {
				break
			}
		}
		if len(collected) >= limit {
			break
		}
	}
	if len(collected) == 0 {
		if lastErr != nil {
			return tools.Result{Content: "не удалось загрузить новости", IsError: true}, lastErr
		}
		return tools.Result{Content: "подходящих новостей не найдено"}, nil
	}
	var b strings.Builder
	for i, it := range collected {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%d. %s", i+1, it.Title)
		if it.Source != "" {
			fmt.Fprintf(&b, " [%s]", it.Source)
		}
		if it.PubDate != "" {
			fmt.Fprintf(&b, " (%s)", it.PubDate)
		}
		if it.Link != "" {
			fmt.Fprintf(&b, " %s", it.Link)
		}
	}
	return tools.Result{Content: b.String()}, nil
}

func (p *Provider) fetchFeed(ctx context.Context, feedURL string) ([]feedItem, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, feedURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "xiaozhi-go/0.1")
	resp, err := p.publicClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("feed fetch: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("feed http %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return nil, err
	}
	return parseFeedXML(body)
}

func parseFeedXML(data []byte) ([]feedItem, error) {
	var rss struct {
		Channel struct {
			Title string `xml:"title"`
			Items []struct {
				Title       string `xml:"title"`
				Link        string `xml:"link"`
				PubDate     string `xml:"pubDate"`
				Description string `xml:"description"`
			} `xml:"item"`
		} `xml:"channel"`
	}
	if err := xml.Unmarshal(data, &rss); err == nil && len(rss.Channel.Items) > 0 {
		src := strings.TrimSpace(rss.Channel.Title)
		out := make([]feedItem, 0, len(rss.Channel.Items))
		for _, it := range rss.Channel.Items {
			title := strings.TrimSpace(it.Title)
			if title == "" {
				continue
			}
			out = append(out, feedItem{
				Source:  src,
				Title:   title,
				Link:    strings.TrimSpace(it.Link),
				PubDate: strings.TrimSpace(it.PubDate),
				Desc:    strings.TrimSpace(it.Description),
			})
		}
		return out, nil
	}

	var atom struct {
		Title   string `xml:"title"`
		Entries []struct {
			Title   string `xml:"title"`
			Summary string `xml:"summary"`
			Updated string `xml:"updated"`
			Links   []struct {
				Href string `xml:"href,attr"`
			} `xml:"link"`
		} `xml:"entry"`
	}
	if err := xml.Unmarshal(data, &atom); err == nil && len(atom.Entries) > 0 {
		src := strings.TrimSpace(atom.Title)
		out := make([]feedItem, 0, len(atom.Entries))
		for _, e := range atom.Entries {
			title := strings.TrimSpace(e.Title)
			if title == "" {
				continue
			}
			link := ""
			if len(e.Links) > 0 {
				link = strings.TrimSpace(e.Links[0].Href)
			}
			out = append(out, feedItem{
				Source:  src,
				Title:   title,
				Link:    link,
				PubDate: strings.TrimSpace(e.Updated),
				Desc:    strings.TrimSpace(e.Summary),
			})
		}
		return out, nil
	}
	return nil, nil
}
