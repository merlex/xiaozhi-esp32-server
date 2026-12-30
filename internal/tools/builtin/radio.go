package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/merlex/xiaozhi-esp32-server/internal/media"
	"github.com/merlex/xiaozhi-esp32-server/internal/tools"
)

func playRadioToolDef() tools.ToolDef {
	return tools.ToolDef{
		Name:        "builtin__play_radio",
		Original:    "play_radio",
		Provider:    "builtin",
		Description: "Найти и подготовить онлайн-радиостанцию (MP3) через RadioBrowser для воспроизведения в текущей сессии.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","description":"Название станции или жанр"},"tag":{"type":"string","description":"Тег/жанр (опционально)"},"country":{"type":"string","description":"Страна (опционально)"}}}`),
		SessionOnly: true,
	}
}

func stopMediaToolDef() tools.ToolDef {
	return tools.ToolDef{
		Name:        "builtin__stop_media",
		Original:    "stop_media",
		Provider:    "builtin",
		Description: "Остановить воспроизведение онлайн-радио в текущей сессии.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{}}`),
		SessionOnly: true,
	}
}

func (p *Provider) callPlayRadio(ctx context.Context, call tools.CallContext, args json.RawMessage) (tools.Result, error) {
	if call.Admin || call.Media == nil {
		return tools.Result{Content: "play_radio требует активную сессию устройства", IsError: true}, tools.ErrSessionRequired
	}
	var in struct {
		Query   string `json:"query"`
		Tag     string `json:"tag"`
		Country string `json:"country"`
	}
	if len(args) > 0 && string(args) != "null" {
		_ = json.Unmarshal(args, &in)
	}
	stations, err := media.SearchStations(ctx, p.httpClient, p.radioBrowserBase, in.Query, in.Tag, in.Country, 5)
	if err != nil {
		return tools.Result{Content: "не удалось найти радиостанцию", IsError: true}, err
	}
	if len(stations) == 0 {
		return tools.Result{Content: "радиостанция не найдена", IsError: true}, nil
	}
	timeout := p.cfg.Media.StreamTimeout.D()
	allowPrivate := p.cfg.Media.AllowPrivateStreams
	var lastErr error
	for _, st := range stations {
		u := st.StreamURL()
		if u == "" {
			continue
		}
		if err := media.Preflight(ctx, u, timeout, allowPrivate); err != nil {
			lastErr = err
			continue
		}
		name := strings.TrimSpace(st.Name)
		if name == "" {
			name = "онлайн-радио"
		}
		if err := call.Media.SetPending(call.MediaToken, media.PlaybackRequest{
			StationName: name,
			StreamURL:   u,
		}); err != nil {
			return tools.Result{Content: "ход уже отменён, радио не подготовлено", IsError: true}, err
		}
		return tools.Result{
			Content: fmt.Sprintf("Станция подготовлена: %s. Воспроизведение ещё не началось и запустится после завершения текущего ответа/подтверждений.", name),
		}, nil
	}
	if lastErr != nil {
		return tools.Result{Content: "ни одна найденная станция не прошла проверку потока", IsError: true}, lastErr
	}
	return tools.Result{Content: "не найдены рабочие MP3-потоки", IsError: true}, nil
}

func (p *Provider) callStopMedia(call tools.CallContext) (tools.Result, error) {
	if call.Admin || call.Media == nil {
		return tools.Result{Content: "stop_media требует активную сессию устройства", IsError: true}, tools.ErrSessionRequired
	}
	if call.Media.Stop(call.MediaToken) {
		return tools.Result{Content: "Воспроизведение остановлено."}, nil
	}
	return tools.Result{Content: "Активное воспроизведение не найдено."}, nil
}
