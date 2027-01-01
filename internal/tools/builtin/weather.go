package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/merlex/xiaozhi-esp32-server/internal/tools"
)

func weatherToolDef() tools.ToolDef {
	return tools.ToolDef{
		Name:        "builtin__weather",
		Original:    "weather",
		Provider:    "builtin",
		Description: "Узнать текущую погоду в указанном городе через Open-Meteo (если город не указан, используется город по умолчанию).",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"city":{"type":"string","description":"Название города, например Москва"}}}`),
	}
}

func (p *Provider) callWeather(ctx context.Context, args json.RawMessage) (tools.Result, error) {
	var in struct {
		City string `json:"city"`
	}
	if len(args) > 0 && string(args) != "null" {
		_ = json.Unmarshal(args, &in)
	}
	city := strings.TrimSpace(in.City)
	if city == "" && p.cfg != nil {
		city = strings.TrimSpace(p.cfg.Tools.Weather.DefaultCity)
	}
	if city == "" {
		return tools.Result{Content: "не указан город", IsError: true}, fmt.Errorf("missing city")
	}

	geoURL := fmt.Sprintf("%s/v1/search?name=%s&count=1&language=ru&format=json",
		p.weatherGeoBase, url.QueryEscape(city))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, geoURL, nil)
	if err != nil {
		return tools.Result{IsError: true}, err
	}
	resp, err := p.publicClient.Do(req)
	if err != nil {
		return tools.Result{IsError: true}, fmt.Errorf("geocoding request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return tools.Result{IsError: true}, fmt.Errorf("geocoding http %d", resp.StatusCode)
	}
	var geo struct {
		Results []struct {
			Name      string  `json:"name"`
			Country   string  `json:"country"`
			Latitude  float64 `json:"latitude"`
			Longitude float64 `json:"longitude"`
		} `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&geo); err != nil {
		return tools.Result{IsError: true}, fmt.Errorf("geocoding decode: %w", err)
	}
	if len(geo.Results) == 0 {
		return tools.Result{Content: fmt.Sprintf("город %q не найден", city), IsError: true}, nil
	}
	loc := geo.Results[0]

	fcURL := fmt.Sprintf("%s/v1/forecast?latitude=%.4f&longitude=%.4f&current=temperature_2m,apparent_temperature,relative_humidity_2m,wind_speed_10m,weather_code&timezone=auto",
		p.weatherForecastBase, loc.Latitude, loc.Longitude)
	freq, err := http.NewRequestWithContext(ctx, http.MethodGet, fcURL, nil)
	if err != nil {
		return tools.Result{IsError: true}, err
	}
	fresp, err := p.publicClient.Do(freq)
	if err != nil {
		return tools.Result{IsError: true}, fmt.Errorf("forecast request: %w", err)
	}
	defer fresp.Body.Close()
	if fresp.StatusCode/100 != 2 {
		return tools.Result{IsError: true}, fmt.Errorf("forecast http %d", fresp.StatusCode)
	}
	var fc struct {
		Current struct {
			Temp       float64 `json:"temperature_2m"`
			Apparent   float64 `json:"apparent_temperature"`
			Humidity   int     `json:"relative_humidity_2m"`
			WindSpeed  float64 `json:"wind_speed_10m"`
			WeatherCod int     `json:"weather_code"`
		} `json:"current"`
	}
	if err := json.NewDecoder(fresp.Body).Decode(&fc); err != nil {
		return tools.Result{IsError: true}, fmt.Errorf("forecast decode: %w", err)
	}
	cond := wmoDescription(fc.Current.WeatherCod)
	place := loc.Name
	if loc.Country != "" {
		place += ", " + loc.Country
	}
	summary := fmt.Sprintf("%s: %.1f°C (ощущается как %.1f°C), %s, влажность %d%%, ветер %.1f км/ч.",
		place, fc.Current.Temp, fc.Current.Apparent, cond, fc.Current.Humidity, fc.Current.WindSpeed)
	return tools.Result{Content: summary}, nil
}

func wmoDescription(code int) string {
	switch code {
	case 0:
		return "ясно"
	case 1, 2:
		return "переменная облачность"
	case 3:
		return "пасмурно"
	case 45, 48:
		return "туман"
	case 51, 53, 55, 56, 57:
		return "морось"
	case 61, 63, 65, 66, 67, 80, 81, 82:
		return "дождь"
	case 71, 73, 75, 77, 85, 86:
		return "снег"
	case 95, 96, 99:
		return "гроза"
	default:
		return fmt.Sprintf("код погоды %d", code)
	}
}
