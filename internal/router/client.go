package router

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// LogType identifies a supported Huawei EG8021V5 log endpoint.
type LogType string

const (
	LogTypeUser  LogType = "user-log"
	LogTypeDebug LogType = "debug-log"
	LogTypeAP    LogType = "ap-log"
)

var logPaths = map[LogType]string{
	LogTypeUser:  "/html/ssmp/userlog/logview.asp",
	LogTypeDebug: "/html/ssmp/debuglog/debuglogview.asp",
	LogTypeAP:    "/html/ssmp/aplog/aplogview.asp",
}

var (
	logAreaPattern       = regexp.MustCompile(`(?s)document\.getElementById\("logarea"\)\.value='(.*?)';`)
	apLogInfoTextPattern = regexp.MustCompile(`(?s)var\s+ApLogInfoText\s*=\s*'(.*?)';`)
	stWlanPattern        = regexp.MustCompile(`new stWlan\("([^"]+)","([^"]+)","([^"]+)","([^"]+)"`)
	stPacketPattern      = regexp.MustCompile(`new stPacketInfo\("([^"]+)","([^"]+)","([^"]+)","([^"]+)","([^"]+)"\)`)
	stOpticInfoPattern   = regexp.MustCompile(`new stOpticInfo\(([^)]+)\)`)
	stDeviceInfoPattern  = regexp.MustCompile(`new stDeviceInfo\(([^)]+)\)`)
	devUptimePattern     = regexp.MustCompile(`var\s+dev_uptime\s*=\s*['"]?(\d+)['"]?`)
	quotedStringPattern  = regexp.MustCompile(`"([^"]*)"`)
	hexEscapeRegexp = regexp.MustCompile(`\\x([0-9a-fA-F]{2})`)
	utf8BOM         = "\xef\xbb\xbf"
)

// Config holds connection settings for the EG8021V5 router.
type Config struct {
	BaseURL  string
	Username string
	Password string
	Timeout  time.Duration
}

// LogResult represents the parsed log payload returned by the router.
type LogResult struct {
	Source     LogType           `json:"source"`
	DeviceInfo map[string]string `json:"device_info"`
	TotalLines int               `json:"total_lines"`
	Lines      []string          `json:"lines"`
	Raw        string            `json:"-"`
}

// FilterOptions controls optional filtering applied to log lines.
type FilterOptions struct {
	Level string
	Type  string
	Limit int
}

// WLANStat represents per-interface Wireless Statistics from wlaninfo.asp.
type WLANStat struct {
	Domain          string `json:"domain"`
	Interface       string `json:"interface,omitempty"`
	SSID            string `json:"ssid,omitempty"`
	Enabled         bool   `json:"enabled"`
	BytesSent       uint64 `json:"bytes_sent"`
	PacketsSent     uint64 `json:"packets_sent"`
	BytesReceived   uint64 `json:"bytes_received"`
	PacketsReceived uint64 `json:"packets_received"`
}

// WLANStatsResult wraps the Wireless Statistics list returned by the router.
type WLANStatsResult struct {
	Count int        `json:"count"`
	Stats []WLANStat `json:"stats"`
}

// OpticalInfo represents the GPON/EPON optical transceiver status from opticinfo.asp.
type OpticalInfo struct {
	Domain          string  `json:"domain"`
	LinkStatus      string  `json:"link_status"`
	TxPowerDbm      float64 `json:"tx_power_dbm"`
	RxPowerDbm      float64 `json:"rx_power_dbm"`
	VoltageMv       float64 `json:"voltage_mv"`
	TemperatureC    float64 `json:"temperature_c"`
	BiasCurrentMa   float64 `json:"bias_current_ma"`
	VendorName      string  `json:"vendor_name,omitempty"`
	VendorSN        string  `json:"vendor_sn,omitempty"`
	DateCode        string  `json:"date_code,omitempty"`
	TxWaveLengthNm  int     `json:"tx_wavelength_nm,omitempty"`
	RxWaveLengthNm  int     `json:"rx_wavelength_nm,omitempty"`
	MaxTxDistanceKm int     `json:"max_tx_distance_km,omitempty"`
	LosStatus       int     `json:"los_status"`
}

// DeviceInfo represents router hardware/firmware metadata from deviceinfo.asp.
type DeviceInfo struct {
	ProductName string `json:"product_name"`
	Firmware    string `json:"firmware"`
	Hardware    string `json:"hardware"`
	Serial      string `json:"serial"`
	MAC         string `json:"mac"`
	Description string `json:"description"`
	UptimeSec   int64  `json:"uptime_seconds"`
}

// MetricsSnapshot combines WLAN statistics, optical readings, and device info fetched in a single session.
type MetricsSnapshot struct {
	WLANStats   []WLANStat
	OpticalInfo *OpticalInfo
	DeviceInfo  *DeviceInfo
}

// Client interacts with the Huawei EG8021V5 web interface.
// Sessions are serialized with a mutex and logged out immediately after each fetch.
type Client struct {
	cfg Config
	mu  sync.Mutex
}

// NewClient constructs a new EG8021V5 router client.
func NewClient(cfg Config) (*Client, error) {
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if cfg.BaseURL == "" {
		return nil, errors.New("router base URL is required")
	}
	if cfg.Username == "" {
		return nil, errors.New("router username is required")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 15 * time.Second
	}
	return &Client{cfg: cfg}, nil
}

// FetchLog logs into the router, fetches the requested log page, and always logs out afterward.
func (c *Client) FetchLog(ctx context.Context, password string, logType LogType) (*LogResult, error) {
	path, ok := logPaths[logType]
	if !ok {
		return nil, fmt.Errorf("unsupported log type: %s", logType)
	}

	body, err := c.fetchPageWithSession(ctx, password, path)
	if err != nil {
		return nil, err
	}

	raw, err := extractLogArea(body)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}

	deviceInfo, lines := parseLogText(raw)
	return &LogResult{
		Source:     logType,
		DeviceInfo: deviceInfo,
		TotalLines: len(lines),
		Lines:      lines,
		Raw:        raw,
	}, nil
}

// FetchWLANStats logs into the router, fetches WLAN Wireless Statistics, and always logs out afterward.
func (c *Client) FetchWLANStats(ctx context.Context, password string) (*WLANStatsResult, error) {
	const path = "/html/amp/wlaninfo/wlaninfo.asp"

	body, err := c.fetchPageWithSession(ctx, password, path)
	if err != nil {
		return nil, err
	}

	stats := parseWLANStats(body)
	return &WLANStatsResult{
		Count: len(stats),
		Stats: stats,
	}, nil
}

// FetchOpticalInfo logs into the router, fetches Optical Information, and always logs out afterward.
func (c *Client) FetchOpticalInfo(ctx context.Context, password string) (*OpticalInfo, error) {
	const path = "/html/amp/opticinfo/opticinfo.asp"

	body, err := c.fetchPageWithSession(ctx, password, path)
	if err != nil {
		return nil, err
	}

	info, err := parseOpticalInfo(body)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return info, nil
}

// FetchDeviceInfo logs into the router, fetches Device Information, and always logs out afterward.
func (c *Client) FetchDeviceInfo(ctx context.Context, password string) (*DeviceInfo, error) {
	const path = "/html/ssmp/deviceinfo/deviceinfo.asp"

	body, err := c.fetchPageWithSession(ctx, password, path)
	if err != nil {
		return nil, err
	}

	info, err := parseDeviceInfo(body)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return info, nil
}

// FetchMetricsSnapshot fetches WLAN stats and Optical info in a single login/logout session.
func (c *Client) FetchMetricsSnapshot(ctx context.Context, password string) (*MetricsSnapshot, error) {
	if password == "" {
		password = c.cfg.Password
	}
	if password == "" {
		return nil, errors.New("router password is required")
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, fmt.Errorf("create cookie jar: %w", err)
	}
	httpClient := &http.Client{
		Jar:     jar,
		Timeout: c.cfg.Timeout,
	}

	token, err := c.getToken(ctx, httpClient, c.cfg.BaseURL+"/")
	if err != nil {
		return nil, fmt.Errorf("get login token: %w", err)
	}

	if err := c.login(ctx, httpClient, token, password); err != nil {
		return nil, fmt.Errorf("login: %w", err)
	}
	defer c.logout(context.WithoutCancel(ctx), httpClient)

	wlanBody, err := c.getPage(ctx, httpClient, "/html/amp/wlaninfo/wlaninfo.asp")
	if err != nil {
		return nil, fmt.Errorf("fetch wlaninfo.asp: %w", err)
	}

	opticBody, err := c.getPage(ctx, httpClient, "/html/amp/opticinfo/opticinfo.asp")
	if err != nil {
		return nil, fmt.Errorf("fetch opticinfo.asp: %w", err)
	}

	deviceBody, err := c.getPage(ctx, httpClient, "/html/ssmp/deviceinfo/deviceinfo.asp")
	if err != nil {
		return nil, fmt.Errorf("fetch deviceinfo.asp: %w", err)
	}

	opticInfo, _ := parseOpticalInfo(opticBody)
	deviceInfo, _ := parseDeviceInfo(deviceBody)
	return &MetricsSnapshot{
		WLANStats:   parseWLANStats(wlanBody),
		OpticalInfo: opticInfo,
		DeviceInfo:  deviceInfo,
	}, nil
}

func (c *Client) fetchPageWithSession(ctx context.Context, password, path string) (string, error) {
	if password == "" {
		password = c.cfg.Password
	}
	if password == "" {
		return "", errors.New("router password is required")
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	jar, err := cookiejar.New(nil)
	if err != nil {
		return "", fmt.Errorf("create cookie jar: %w", err)
	}
	httpClient := &http.Client{
		Jar:     jar,
		Timeout: c.cfg.Timeout,
	}

	token, err := c.getToken(ctx, httpClient, c.cfg.BaseURL+"/")
	if err != nil {
		return "", fmt.Errorf("get login token: %w", err)
	}

	if err := c.login(ctx, httpClient, token, password); err != nil {
		return "", fmt.Errorf("login: %w", err)
	}
	// Ensure we always log out even if fetching/parsing fails or the caller cancels ctx.
	defer c.logout(context.WithoutCancel(ctx), httpClient)

	body, err := c.getPage(ctx, httpClient, path)
	if err != nil {
		return "", fmt.Errorf("fetch %s: %w", path, err)
	}
	return body, nil
}

// ApplyFilter filters lines by optional level, log type, and trailing limit.
func (r *LogResult) ApplyFilter(opts FilterOptions) *LogResult {
	if opts.Level == "" && opts.Type == "" && opts.Limit <= 0 {
		return r
	}

	levelMatch := strings.ToLower(strings.TrimSpace(opts.Level))
	typeMatch := strings.ToLower(strings.TrimSpace(opts.Type))

	filtered := make([]string, 0, len(r.Lines))
	for _, line := range r.Lines {
		lower := strings.ToLower(line)
		if levelMatch != "" && !strings.Contains(lower, "["+levelMatch+"]") {
			continue
		}
		if typeMatch != "" && !strings.Contains(lower, "["+typeMatch+"]") {
			continue
		}
		filtered = append(filtered, line)
	}

	if opts.Limit > 0 && len(filtered) > opts.Limit {
		filtered = filtered[len(filtered)-opts.Limit:]
	}

	return &LogResult{
		Source:     r.Source,
		DeviceInfo: r.DeviceInfo,
		TotalLines: len(filtered),
		Lines:      filtered,
		Raw:        r.Raw,
	}
}

func (c *Client) getToken(ctx context.Context, httpClient *http.Client, referer string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.BaseURL+"/asp/GetRandCount.asp", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Referer", referer)

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("unexpected status %d", resp.StatusCode)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}

	token := strings.TrimSpace(strings.TrimPrefix(string(data), utf8BOM))
	if token == "" {
		return "", errors.New("empty token response")
	}
	return token, nil
}

func (c *Client) login(ctx context.Context, httpClient *http.Client, token, password string) error {
	form := url.Values{
		"UserName":     {c.cfg.Username},
		"PassWord":     {base64.StdEncoding.EncodeToString([]byte(password))},
		"Language":     {"english"},
		"x.X_HW_Token": {token},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.BaseURL+"/login.cgi", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", c.cfg.BaseURL+"/")
	req.Header.Set("Cookie", "Cookie=body:Language:english:id=-1")

	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status %d", resp.StatusCode)
	}

	// Verify that a session ID cookie was issued.
	u, err := url.Parse(c.cfg.BaseURL)
	if err != nil {
		return err
	}
	hasSID := false
	for _, ck := range httpClient.Jar.Cookies(u) {
		if strings.Contains(ck.Value, "sid=") {
			hasSID = true
			break
		}
	}
	if !hasSID && !strings.Contains(string(body), "index.asp") {
		return errors.New("login failed: no session cookie returned (check credentials)")
	}
	return nil
}

func (c *Client) logout(ctx context.Context, httpClient *http.Client) {
	logoutCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	token, err := c.getToken(logoutCtx, httpClient, c.cfg.BaseURL+"/index.asp")
	if err != nil {
		return
	}

	form := url.Values{
		"x.X_HW_Token": {token},
	}
	req, err := http.NewRequestWithContext(
		logoutCtx,
		http.MethodPost,
		c.cfg.BaseURL+"/logout.cgi?RequestFile=html/logout.html",
		strings.NewReader(form.Encode()),
	)
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", c.cfg.BaseURL+"/index.asp")

	// Huawei ONTs commonly close the connection immediately upon logout; ignore EOF/reset errors.
	resp, err := httpClient.Do(req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}

func (c *Client) getPage(ctx context.Context, httpClient *http.Client, path string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cfg.BaseURL+path, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Referer", c.cfg.BaseURL+"/index.asp")

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("unexpected status %d", resp.StatusCode)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func extractLogArea(html string) (string, error) {
	matches := logAreaPattern.FindStringSubmatch(html)
	if len(matches) < 2 {
		matches = apLogInfoTextPattern.FindStringSubmatch(html)
	}
	if len(matches) < 2 {
		return "", errors.New("logarea content not found in response")
	}

	decoded := decodeHexEscapes(matches[1])
	return strings.ReplaceAll(decoded, "\r\n", "\n"), nil
}

func decodeHexEscapes(s string) string {
	return hexEscapeRegexp.ReplaceAllStringFunc(s, func(match string) string {
		val, err := strconv.ParseUint(match[2:], 16, 8)
		if err != nil {
			return match
		}
		return string(rune(val))
	})
}

func parseWLANStats(html string) []WLANStat {
	type wlanMeta struct {
		enabled bool
		iface   string
		ssid    string
	}
	metaByDomain := make(map[string]wlanMeta)
	for _, m := range stWlanPattern.FindAllStringSubmatch(html, -1) {
		domain := decodeHexEscapes(m[1])
		metaByDomain[domain] = wlanMeta{
			enabled: m[2] == "1",
			iface:   decodeHexEscapes(m[3]),
			ssid:    decodeHexEscapes(m[4]),
		}
	}

	stats := make([]WLANStat, 0)
	for _, m := range stPacketPattern.FindAllStringSubmatch(html, -1) {
		domain := decodeHexEscapes(m[1])
		bytesSent, _ := strconv.ParseUint(m[2], 10, 64)
		packetsSent, _ := strconv.ParseUint(m[3], 10, 64)
		bytesRecv, _ := strconv.ParseUint(m[4], 10, 64)
		packetsRecv, _ := strconv.ParseUint(m[5], 10, 64)

		meta := metaByDomain[domain]
		stats = append(stats, WLANStat{
			Domain:          domain,
			Interface:       meta.iface,
			SSID:            meta.ssid,
			Enabled:         meta.enabled,
			BytesSent:       bytesSent,
			PacketsSent:     packetsSent,
			BytesReceived:   bytesRecv,
			PacketsReceived: packetsRecv,
		})
	}
	return stats
}

func parseOpticalInfo(html string) (*OpticalInfo, error) {
	m := stOpticInfoPattern.FindStringSubmatch(html)
	if len(m) < 2 {
		return nil, errors.New("stOpticInfo not found in response")
	}

	rawArgs := quotedStringPattern.FindAllStringSubmatch(m[1], -1)
	if len(rawArgs) < 7 {
		return nil, errors.New("unexpected stOpticInfo argument count")
	}

	arg := func(i int) string {
		if i >= len(rawArgs) {
			return ""
		}
		return strings.TrimSpace(decodeHexEscapes(rawArgs[i][1]))
	}
	parseFloat := func(s string) float64 {
		v, _ := strconv.ParseFloat(s, 64)
		return v
	}
	parseInt := func(s string) int {
		v, _ := strconv.Atoi(s)
		return v
	}

	return &OpticalInfo{
		Domain:          arg(0),
		LinkStatus:      arg(1),
		TxPowerDbm:      parseFloat(arg(2)),
		RxPowerDbm:      parseFloat(arg(3)),
		VoltageMv:       parseFloat(arg(4)),
		TemperatureC:    parseFloat(arg(5)),
		BiasCurrentMa:   parseFloat(arg(6)),
		VendorName:      arg(9),
		VendorSN:        arg(10),
		DateCode:        arg(11),
		TxWaveLengthNm:  parseInt(arg(12)),
		RxWaveLengthNm:  parseInt(arg(13)),
		MaxTxDistanceKm: parseInt(arg(14)),
		LosStatus:       parseInt(arg(15)),
	}, nil
}

func parseDeviceInfo(html string) (*DeviceInfo, error) {
	m := stDeviceInfoPattern.FindStringSubmatch(html)
	if len(m) < 2 {
		return nil, errors.New("stDeviceInfo not found in response")
	}

	rawArgs := quotedStringPattern.FindAllStringSubmatch(m[1], -1)
	arg := func(i int) string {
		if i >= len(rawArgs) {
			return ""
		}
		return strings.TrimSpace(decodeHexEscapes(rawArgs[i][1]))
	}

	var uptime int64
	if um := devUptimePattern.FindStringSubmatch(html); len(um) >= 2 {
		uptime, _ = strconv.ParseInt(um[1], 10, 64)
	}

	return &DeviceInfo{
		ProductName: arg(4),
		Firmware:    arg(3),
		Hardware:    arg(2),
		Serial:      arg(1),
		MAC:         arg(7),
		Description: arg(8),
		UptimeSec:   uptime,
	}, nil
}

func parseLogText(raw string) (map[string]string, []string) {
	deviceInfo := make(map[string]string)
	lines := make([]string, 0)

	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// Header entries appear as Key:Value; before timestamped log lines.
		if len(lines) == 0 && strings.HasSuffix(line, ";") && strings.Contains(line, ":") {
			k, v, ok := strings.Cut(strings.TrimSuffix(line, ";"), ":")
			if ok && !strings.Contains(k, " ") {
				deviceInfo[strings.TrimSpace(k)] = strings.TrimSpace(v)
				continue
			}
		}
		lines = append(lines, line)
	}

	return deviceInfo, lines
}
