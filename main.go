package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"eg8021v5-api/internal/router"
)

func main() {
	baseURL := envOrDefault("ROUTER_URL", "http://192.168.18.1")
	username := envOrDefault("ROUTER_USER", "Epadmin")
	password := os.Getenv("ROUTER_PASS")
	port := envOrDefault("PORT", "8080")

	client, err := router.NewClient(router.Config{
		BaseURL:  baseURL,
		Username: username,
		Password: password,
		Timeout:  20 * time.Second,
	})
	if err != nil {
		log.Fatalf("init router client: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /api/v1/user-log", handleLog(client, router.LogTypeUser))
	mux.HandleFunc("GET /api/v1/debug-log", handleLog(client, router.LogTypeDebug))
	mux.HandleFunc("GET /api/v1/ap-log", handleLog(client, router.LogTypeAP))
	mux.HandleFunc("GET /api/v1/wlan-stats", handleWLANStats(client))
	mux.HandleFunc("GET /api/v1/optical-info", handleOpticalInfo(client))
	mux.HandleFunc("GET /api/v1/device-info", handleDeviceInfo(client))
	mux.HandleFunc("GET /metrics", handleMetrics(client, 20*time.Second))

	server := &http.Server{
		Addr:              ":" + port,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		log.Printf("EG8021V5 log API listening on http://localhost:%s (target: %s)", port, baseURL)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("http server: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("shutting down server...")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Printf("shutdown error: %v", err)
	}
}

func handleLog(client *router.Client, logType router.LogType) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		password, ok := extractBearerToken(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing or invalid Authorization Bearer token"})
			return
		}

		result, err := client.FetchLog(r.Context(), password, logType)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}

		q := r.URL.Query()
		if q.Get("format") == "raw" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(result.Raw))
			return
		}

		limit := 0
		if rawLimit := q.Get("limit"); rawLimit != "" {
			n, err := strconv.Atoi(rawLimit)
			if err != nil || n < 0 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid limit parameter"})
				return
			}
			limit = n
		}

		filtered := result.ApplyFilter(router.FilterOptions{
			Level: q.Get("level"),
			Type:  q.Get("type"),
			Limit: limit,
		})
		writeJSON(w, http.StatusOK, filtered)
	}
}

func handleWLANStats(client *router.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		password, ok := extractBearerToken(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing or invalid Authorization Bearer token"})
			return
		}

		result, err := client.FetchWLANStats(r.Context(), password)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, result)
	}
}

func handleOpticalInfo(client *router.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		password, ok := extractBearerToken(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing or invalid Authorization Bearer token"})
			return
		}

		info, err := client.FetchOpticalInfo(r.Context(), password)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, info)
	}
}

func handleDeviceInfo(client *router.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		password, ok := extractBearerToken(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing or invalid Authorization Bearer token"})
			return
		}

		info, err := client.FetchDeviceInfo(r.Context(), password)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, info)
	}
}

func handleMetrics(client *router.Client, cacheTTL time.Duration) http.HandlerFunc {
	var (
		mu       sync.Mutex
		cached   string
		cachedAt time.Time
	)

	return func(w http.ResponseWriter, r *http.Request) {
		password, ok := extractBearerToken(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing or invalid Authorization Bearer token"})
			return
		}

		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")

		mu.Lock()
		if cached != "" && time.Since(cachedAt) < cacheTTL {
			body := cached
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(body))
			return
		}
		mu.Unlock()

		snap, err := client.FetchMetricsSnapshot(r.Context(), password)
		if err != nil {
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintln(w, "# HELP eg8021v5_up Whether scraping the EG8021V5 router succeeded.")
			_, _ = fmt.Fprintln(w, "# TYPE eg8021v5_up gauge")
			_, _ = fmt.Fprintln(w, "eg8021v5_up 0")
			return
		}

		body := formatPrometheusMetrics(snap)
		mu.Lock()
		cached = body
		cachedAt = time.Now()
		mu.Unlock()

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(body))
	}
}

func formatPrometheusMetrics(snap *router.MetricsSnapshot) string {
	var b strings.Builder
	b.WriteString("# HELP eg8021v5_up Whether scraping the EG8021V5 router succeeded.\n")
	b.WriteString("# TYPE eg8021v5_up gauge\n")
	b.WriteString("eg8021v5_up 1\n")

	b.WriteString("# HELP eg8021v5_wlan_enabled Whether the WLAN interface is enabled (1=yes, 0=no).\n")
	b.WriteString("# TYPE eg8021v5_wlan_enabled gauge\n")
	for _, s := range snap.WLANStats {
		enabled := 0
		if s.Enabled {
			enabled = 1
		}
		fmt.Fprintf(&b, "eg8021v5_wlan_enabled{%s} %d\n", wlanLabels(s), enabled)
	}

	b.WriteString("# HELP eg8021v5_wlan_bytes_sent_total Total bytes sent on the WLAN interface.\n")
	b.WriteString("# TYPE eg8021v5_wlan_bytes_sent_total counter\n")
	for _, s := range snap.WLANStats {
		fmt.Fprintf(&b, "eg8021v5_wlan_bytes_sent_total{%s} %d\n", wlanLabels(s), s.BytesSent)
	}

	b.WriteString("# HELP eg8021v5_wlan_packets_sent_total Total packets sent on the WLAN interface.\n")
	b.WriteString("# TYPE eg8021v5_wlan_packets_sent_total counter\n")
	for _, s := range snap.WLANStats {
		fmt.Fprintf(&b, "eg8021v5_wlan_packets_sent_total{%s} %d\n", wlanLabels(s), s.PacketsSent)
	}

	b.WriteString("# HELP eg8021v5_wlan_bytes_received_total Total bytes received on the WLAN interface.\n")
	b.WriteString("# TYPE eg8021v5_wlan_bytes_received_total counter\n")
	for _, s := range snap.WLANStats {
		fmt.Fprintf(&b, "eg8021v5_wlan_bytes_received_total{%s} %d\n", wlanLabels(s), s.BytesReceived)
	}

	b.WriteString("# HELP eg8021v5_wlan_packets_received_total Total packets received on the WLAN interface.\n")
	b.WriteString("# TYPE eg8021v5_wlan_packets_received_total counter\n")
	for _, s := range snap.WLANStats {
		fmt.Fprintf(&b, "eg8021v5_wlan_packets_received_total{%s} %d\n", wlanLabels(s), s.PacketsReceived)
	}

	if o := snap.OpticalInfo; o != nil {
		b.WriteString("# HELP eg8021v5_optic_tx_power_dbm Optical transmit power in dBm.\n")
		b.WriteString("# TYPE eg8021v5_optic_tx_power_dbm gauge\n")
		fmt.Fprintf(&b, "eg8021v5_optic_tx_power_dbm %.2f\n", o.TxPowerDbm)

		b.WriteString("# HELP eg8021v5_optic_rx_power_dbm Optical receive power in dBm.\n")
		b.WriteString("# TYPE eg8021v5_optic_rx_power_dbm gauge\n")
		fmt.Fprintf(&b, "eg8021v5_optic_rx_power_dbm %.2f\n", o.RxPowerDbm)

		b.WriteString("# HELP eg8021v5_optic_temperature_c Optical transceiver temperature in Celsius.\n")
		b.WriteString("# TYPE eg8021v5_optic_temperature_c gauge\n")
		fmt.Fprintf(&b, "eg8021v5_optic_temperature_c %.2f\n", o.TemperatureC)

		b.WriteString("# HELP eg8021v5_optic_voltage_mv Optical transceiver supply voltage in mV.\n")
		b.WriteString("# TYPE eg8021v5_optic_voltage_mv gauge\n")
		fmt.Fprintf(&b, "eg8021v5_optic_voltage_mv %.2f\n", o.VoltageMv)

		b.WriteString("# HELP eg8021v5_optic_bias_current_ma Optical laser bias current in mA.\n")
		b.WriteString("# TYPE eg8021v5_optic_bias_current_ma gauge\n")
		fmt.Fprintf(&b, "eg8021v5_optic_bias_current_ma %.2f\n", o.BiasCurrentMa)

		b.WriteString("# HELP eg8021v5_optic_los_status Optical Loss of Signal status (0=ok).\n")
		b.WriteString("# TYPE eg8021v5_optic_los_status gauge\n")
		fmt.Fprintf(&b, "eg8021v5_optic_los_status %d\n", o.LosStatus)
	}

	if d := snap.DeviceInfo; d != nil {
		b.WriteString("# HELP eg8021v5_device_uptime_seconds Device uptime in seconds.\n")
		b.WriteString("# TYPE eg8021v5_device_uptime_seconds gauge\n")
		fmt.Fprintf(&b, "eg8021v5_device_uptime_seconds %d\n", d.UptimeSec)
	}

	return b.String()
}

func wlanLabels(s router.WLANStat) string {
	return fmt.Sprintf(
		`domain="%s",interface="%s",ssid="%s"`,
		escapePromLabel(s.Domain),
		escapePromLabel(s.Interface),
		escapePromLabel(s.SSID),
	)
}

func escapePromLabel(v string) string {
	r := strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`)
	return r.Replace(v)
}

func extractBearerToken(r *http.Request) (string, bool) {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	scheme, token, found := strings.Cut(auth, " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return "", false
	}
	return token, true
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
