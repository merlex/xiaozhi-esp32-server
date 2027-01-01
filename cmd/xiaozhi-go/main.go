// Command xiaozhi-go is a lightweight Go backend for xiaozhi-esp32 devices.
package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/app"
	"github.com/merlex/xiaozhi-esp32-server/internal/config"
)

func main() {
	configPath := flag.String("config", "configs/config.yaml", "path to config yaml")
	healthcheck := flag.Bool("healthcheck", false, "run HTTP healthcheck against the server and exit")
	healthcheckURL := flag.String("healthcheck-url", "", "override URL for -healthcheck (default derived from config)")
	flag.Parse()

	if *healthcheck {
		if err := runHealthcheck(resolveHealthcheckURL(*configPath, *healthcheckURL)); err != nil {
			fmt.Fprintln(os.Stderr, "healthcheck error:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	application, err := app.New(*configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "startup error:", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := application.Run(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "run error:", err)
		os.Exit(1)
	}
}

func resolveHealthcheckURL(configPath, explicitURL string) string {
	if explicitURL != "" {
		return explicitURL
	}
	if cfg, err := config.LoadBase(configPath); err == nil {
		if host, port, err := net.SplitHostPort(cfg.Server.HTTPListen); err == nil && port != "" {
			if host == "" || host == "0.0.0.0" || host == "::" {
				host = "127.0.0.1"
			}
			return "http://" + net.JoinHostPort(host, port) + "/healthz"
		}
	}
	return "http://127.0.0.1:8003/healthz"
}

func runHealthcheck(url string) error {
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status code %d from %s", resp.StatusCode, url)
	}
	return nil
}
