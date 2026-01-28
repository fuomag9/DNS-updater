package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"
)

const cfAPIBase = "https://api.cloudflare.com/client/v4"

var ipv4Pattern = regexp.MustCompile(`^(?:(?:25[0-5]|2[0-4]\d|1\d{2}|[1-9]?\d)\.){3}(?:25[0-5]|2[0-4]\d|1\d{2}|[1-9]?\d)$`)

type Config struct {
	Cloudflare struct {
		APIToken string `yaml:"api_token"`
	} `yaml:"cloudflare"`
	Settings struct {
		CheckInterval int      `yaml:"check_interval"`
		IPServices    []string `yaml:"ip_services"`
		HealthPort    int      `yaml:"health_port"`
		LogFormat     string   `yaml:"log_format"`
	} `yaml:"settings"`
	Zones []Zone `yaml:"zones"`
}

type Zone struct {
	ZoneID   string   `yaml:"zone_id"`
	ZoneName string   `yaml:"zone"`
	Records  []Record `yaml:"records"`
}

type CFZone struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type Record struct {
	Name    string `yaml:"name"`
	Type    string `yaml:"type"`
	Proxied bool   `yaml:"proxied"`
	TTL     int    `yaml:"ttl"`
}

type CFResponse struct {
	Success bool            `json:"success"`
	Errors  []CFError       `json:"errors"`
	Result  json.RawMessage `json:"result"`
}

type CFError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type DNSRecord struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	Proxied bool   `json:"proxied"`
	TTL     int    `json:"ttl"`
}

type Updater struct {
	config   *Config
	apiToken string
	client   *http.Client
	logger   *slog.Logger

	mu        sync.RWMutex
	cachedIP  string
	lastCheck time.Time
}

func main() {
	configPath := os.Getenv("CONFIG_PATH")
	if configPath == "" {
		configPath = "/config/config.yaml"
	}

	updater, err := NewUpdater(configPath)
	if err != nil {
		slog.Error("Configuration error", slog.String("error", err.Error()))
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	updater.Run(ctx)
}

func NewUpdater(configPath string) (*Updater, error) {
	config, err := loadConfig(configPath)
	if err != nil {
		return nil, err
	}

	apiToken := config.Cloudflare.APIToken
	if apiToken == "" || strings.HasPrefix(apiToken, "${") {
		apiToken = os.Getenv("CF_API_TOKEN")
	}
	if apiToken == "" {
		return nil, errors.New("Cloudflare API token not configured. Set CF_API_TOKEN environment variable")
	}

	if config.Settings.CheckInterval == 0 {
		config.Settings.CheckInterval = 300
	}
	if len(config.Settings.IPServices) == 0 {
		config.Settings.IPServices = []string{
			"https://api.ipify.org",
			"https://ifconfig.me/ip",
			"https://icanhazip.com",
		}
	}
	if config.Settings.HealthPort == 0 {
		config.Settings.HealthPort = 8080
	}

	var handler slog.Handler
	switch strings.ToLower(config.Settings.LogFormat) {
	case "json":
		handler = slog.NewJSONHandler(os.Stdout, nil)
	default:
		handler = slog.NewTextHandler(os.Stdout, nil)
	}
	logger := slog.New(handler)

	return &Updater{
		config:   config,
		apiToken: apiToken,
		client:   &http.Client{Timeout: 30 * time.Second},
		logger:   logger,
	}, nil
}

func loadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}

	content := string(data)
	envPattern := regexp.MustCompile(`\$\{(\w+)\}`)
	content = envPattern.ReplaceAllStringFunc(content, func(match string) string {
		varName := match[2 : len(match)-1]
		if value := os.Getenv(varName); value != "" {
			return value
		}
		slog.Warn("Environment variable not set", slog.String("variable", varName))
		return match
	})

	var config Config
	if err := yaml.Unmarshal([]byte(content), &config); err != nil {
		return nil, fmt.Errorf("invalid YAML configuration: %w", err)
	}

	if err := validateConfig(&config); err != nil {
		return nil, err
	}

	return &config, nil
}

func validateConfig(config *Config) error {
	if len(config.Zones) == 0 {
		return errors.New("no zones defined in configuration")
	}

	for i, zone := range config.Zones {
		if zone.ZoneID == "" && zone.ZoneName == "" {
			return fmt.Errorf("zone %d: missing zone_id or zone name", i)
		}
		if len(zone.Records) == 0 {
			return fmt.Errorf("zone %d: missing or empty records", i)
		}
		for j, record := range zone.Records {
			if record.Name == "" {
				return fmt.Errorf("zone %d, record %d: missing name", i, j)
			}
		}
	}

	return nil
}

func (u *Updater) resolveZoneIDs() error {
	for i := range u.config.Zones {
		zone := &u.config.Zones[i]
		if zone.ZoneID != "" {
			continue
		}
		id, err := u.lookupZoneID(zone.ZoneName)
		if err != nil {
			return fmt.Errorf("failed to resolve zone %q: %w", zone.ZoneName, err)
		}
		u.logger.Info("Resolved zone name to ID",
			slog.String("zone", zone.ZoneName),
			slog.String("zone_id", id),
		)
		zone.ZoneID = id
	}
	return nil
}

func (u *Updater) lookupZoneID(name string) (string, error) {
	endpoint := fmt.Sprintf("/zones?name=%s", name)
	resp, err := u.apiRequest("GET", endpoint, nil)
	if err != nil {
		return "", err
	}

	var zones []CFZone
	if err := json.Unmarshal(resp.Result, &zones); err != nil {
		return "", err
	}
	if len(zones) == 0 {
		return "", fmt.Errorf("no zone found with name %q", name)
	}
	return zones[0].ID, nil
}

func (u *Updater) Run(ctx context.Context) {
	u.logger.Info("Starting Cloudflare DNS updater",
		slog.Int("check_interval", u.config.Settings.CheckInterval),
		slog.Int("zones", len(u.config.Zones)),
	)

	if err := u.resolveZoneIDs(); err != nil {
		u.logger.Error("Failed to resolve zone IDs", slog.String("error", err.Error()))
		return
	}

	// Start health check server if enabled
	var healthServer *http.Server
	if u.config.Settings.HealthPort > 0 {
		mux := http.NewServeMux()
		mux.HandleFunc("/healthz", u.healthHandler)
		healthServer = &http.Server{
			Addr:              fmt.Sprintf(":%d", u.config.Settings.HealthPort),
			Handler:           mux,
			ReadHeaderTimeout: 5 * time.Second,
		}
		go func() {
			u.logger.Info("Health check server starting", slog.Int("port", u.config.Settings.HealthPort))
			if err := healthServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				u.logger.Error("Health check server error", slog.String("error", err.Error()))
			}
		}()
	}

	ticker := time.NewTicker(time.Duration(u.config.Settings.CheckInterval) * time.Second)
	defer ticker.Stop()

	u.check()

	for {
		select {
		case <-ctx.Done():
			u.logger.Info("Shutdown signal received, stopping")
			if healthServer != nil {
				shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := healthServer.Shutdown(shutdownCtx); err != nil {
					u.logger.Error("Health server shutdown error", slog.String("error", err.Error()))
				}
			}
			return
		case <-ticker.C:
			u.check()
		}
	}
}

func (u *Updater) healthHandler(w http.ResponseWriter, r *http.Request) {
	u.mu.RLock()
	ip := u.cachedIP
	lastCheck := u.lastCheck
	u.mu.RUnlock()

	w.Header().Set("Content-Type", "application/json")

	if ip == "" {
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{
			"status": "unhealthy",
		})
		return
	}

	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]string{
		"status":     "healthy",
		"last_check": lastCheck.Format(time.RFC3339),
		"current_ip": ip,
	})
}

func (u *Updater) check() {
	currentIP, err := u.getPublicIP()
	if err != nil {
		u.logger.Error("Could not determine public IP", slog.String("error", err.Error()))
		return
	}

	u.mu.RLock()
	cached := u.cachedIP
	u.mu.RUnlock()

	if currentIP == cached {
		u.logger.Info("IP unchanged", slog.String("ip", currentIP))
		u.mu.Lock()
		u.lastCheck = time.Now()
		u.mu.Unlock()
		return
	}

	if cached == "" {
		u.logger.Info("Initial IP detected", slog.String("ip", currentIP))
	} else {
		u.logger.Info("IP changed", slog.String("old", cached), slog.String("new", currentIP))
	}

	u.updateRecords(currentIP)

	u.mu.Lock()
	u.cachedIP = currentIP
	u.lastCheck = time.Now()
	u.mu.Unlock()
}

func (u *Updater) getPublicIP() (string, error) {
	client := &http.Client{Timeout: 10 * time.Second}

	for _, service := range u.config.Settings.IPServices {
		resp, err := client.Get(service)
		if err != nil {
			u.logger.Warn("Failed to get IP from service", slog.String("service", service), slog.String("error", err.Error()))
			continue
		}

		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			u.logger.Warn("Failed to read response from service", slog.String("service", service), slog.String("error", err.Error()))
			continue
		}

		ip := strings.TrimSpace(string(body))
		if ipv4Pattern.MatchString(ip) {
			return ip, nil
		}
		u.logger.Warn("Invalid IP format from service", slog.String("service", service), slog.String("response", ip))
	}

	return "", errors.New("failed to get public IP from all services")
}

func (u *Updater) apiRequest(method, endpoint string, body interface{}) (*CFResponse, error) {
	var jsonData []byte
	if body != nil {
		var err error
		jsonData, err = json.Marshal(body)
		if err != nil {
			return nil, err
		}
	}

	maxRetries := 3
	for attempt := 0; attempt < maxRetries; attempt++ {
		var reqBody io.Reader
		if jsonData != nil {
			reqBody = bytes.NewReader(jsonData)
		}

		req, err := http.NewRequest(method, cfAPIBase+endpoint, reqBody)
		if err != nil {
			return nil, err
		}

		req.Header.Set("Authorization", "Bearer "+u.apiToken)
		req.Header.Set("Content-Type", "application/json")

		resp, err := u.client.Do(req)
		if err != nil {
			waitTime := time.Duration(1<<attempt) * time.Second
			u.logger.Warn("API request failed",
				slog.Int("attempt", attempt+1),
				slog.Int("max_retries", maxRetries),
				slog.String("error", err.Error()),
			)
			if attempt < maxRetries-1 {
				time.Sleep(waitTime)
			}
			continue
		}

		if resp.StatusCode == 429 {
			resp.Body.Close()
			retryAfter := 60 * time.Second
			u.logger.Warn("Rate limited, waiting", slog.Duration("retry_after", retryAfter))
			time.Sleep(retryAfter)
			continue
		}

		respBody, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}

		var cfResp CFResponse
		if err := json.Unmarshal(respBody, &cfResp); err != nil {
			return nil, err
		}

		if !cfResp.Success {
			var errMsgs []string
			for _, e := range cfResp.Errors {
				errMsgs = append(errMsgs, e.Message)
			}
			return nil, fmt.Errorf("API error: %s", strings.Join(errMsgs, ", "))
		}

		return &cfResp, nil
	}

	return nil, errors.New("max retries exceeded")
}

func (u *Updater) getDNSRecord(zoneID, recordName, recordType string) (*DNSRecord, error) {
	endpoint := fmt.Sprintf("/zones/%s/dns_records?type=%s&name=%s", zoneID, recordType, recordName)

	resp, err := u.apiRequest("GET", endpoint, nil)
	if err != nil {
		return nil, err
	}

	var records []DNSRecord
	if err := json.Unmarshal(resp.Result, &records); err != nil {
		return nil, err
	}

	if len(records) == 0 {
		return nil, nil
	}

	return &records[0], nil
}

func (u *Updater) updateDNSRecord(zoneID, recordID string, record Record, ip string) error {
	endpoint := fmt.Sprintf("/zones/%s/dns_records/%s", zoneID, recordID)

	ttl := record.TTL
	if record.Proxied {
		ttl = 1
	}
	if ttl == 0 {
		ttl = 1
	}

	recordType := record.Type
	if recordType == "" {
		recordType = "A"
	}

	data := map[string]interface{}{
		"type":    recordType,
		"name":    record.Name,
		"content": ip,
		"proxied": record.Proxied,
		"ttl":     ttl,
	}

	_, err := u.apiRequest("PUT", endpoint, data)
	return err
}

func (u *Updater) createDNSRecord(zoneID string, record Record, ip string) error {
	endpoint := fmt.Sprintf("/zones/%s/dns_records", zoneID)

	ttl := record.TTL
	if record.Proxied {
		ttl = 1
	}
	if ttl == 0 {
		ttl = 1
	}

	recordType := record.Type
	if recordType == "" {
		recordType = "A"
	}

	data := map[string]interface{}{
		"type":    recordType,
		"name":    record.Name,
		"content": ip,
		"proxied": record.Proxied,
		"ttl":     ttl,
	}

	_, err := u.apiRequest("POST", endpoint, data)
	return err
}

func (u *Updater) updateRecords(ip string) {
	for _, zone := range u.config.Zones {
		for _, record := range zone.Records {
			recordType := record.Type
			if recordType == "" {
				recordType = "A"
			}

			u.logger.Info("Processing record",
				slog.String("record", record.Name),
				slog.String("zone_id", zone.ZoneID),
			)

			existing, err := u.getDNSRecord(zone.ZoneID, record.Name, recordType)
			if err != nil {
				u.logger.Error("Error getting record",
					slog.String("record", record.Name),
					slog.String("error", err.Error()),
				)
				continue
			}

			if existing != nil {
				if existing.Content == ip {
					u.logger.Info("Record already up to date",
						slog.String("record", record.Name),
						slog.String("ip", ip),
					)
					continue
				}

				if err := u.updateDNSRecord(zone.ZoneID, existing.ID, record, ip); err != nil {
					u.logger.Error("Error updating record",
						slog.String("record", record.Name),
						slog.String("error", err.Error()),
					)
				} else {
					u.logger.Info("Updated record",
						slog.String("record", record.Name),
						slog.String("ip", ip),
					)
				}
			} else {
				if err := u.createDNSRecord(zone.ZoneID, record, ip); err != nil {
					u.logger.Error("Error creating record",
						slog.String("record", record.Name),
						slog.String("error", err.Error()),
					)
				} else {
					u.logger.Info("Created record",
						slog.String("record", record.Name),
						slog.String("ip", ip),
					)
				}
			}
		}
	}
}
