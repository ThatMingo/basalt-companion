package basalt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

var (
	ErrUnauthorized = errors.New("Basalt-Ada rejected authentication; check api-key file")
	ErrBusy         = errors.New("Basalt-Ada is busy with active or queued requests")
	ErrUnsupported  = errors.New("operation not supported by this Basalt-Ada engine/platform")
	ErrUnavailable  = errors.New("Basalt-Ada server unreachable")
)

// Health mirrors GET /health from Basalt-Ada.
type Health struct {
	Service      string   `json:"service"`
	Status       string   `json:"status"`
	Model        string   `json:"model"`
	MaxContext   int      `json:"max_context"`
	Images       bool     `json:"images"`
	APIKey       bool     `json:"api_key"`
	Loaded       bool     `json:"loaded"`
	Loading      bool     `json:"loading"`
	Percent      *float64 `json:"percent"`
	Progress     *float64 `json:"progress"`
	Message      *string  `json:"message"`
	LoadedModels []string `json:"loaded_models,omitempty"`
}

// ModelEntry mirrors an item in GET /v1/models or GET /v1/status.models.
type ModelEntry struct {
	ID            string `json:"id"`
	OwnedBy       string `json:"owned_by"`
	Source        string `json:"source"`
	Asleep        bool   `json:"asleep"`
	ParkedMiB     *int   `json:"parked_mib,omitempty"`
	Running       int    `json:"running,omitempty"`
	Queued        int    `json:"queued,omitempty"`
	ContextLength int    `json:"context_length,omitempty"`
	Parent        string `json:"parent,omitempty"`
	Status        struct {
		Value string `json:"value"` // starting, loading, loaded, unloaded, failed
		Error string `json:"error,omitempty"`
	} `json:"status"`
	Meta struct {
		NCtx int `json:"n_ctx"`
	} `json:"meta"`
	Architecture struct {
		InputModalities  []string `json:"input_modalities"`
		OutputModalities []string `json:"output_modalities"`
	} `json:"architecture"`
	KV *struct {
		Supported    []string `json:"supported"`
		Default      string   `json:"default"`
		Experimental []string `json:"experimental"`
	} `json:"kv,omitempty"`
	Basalt *struct {
		GPUs   int    `json:"gpus"`
		GPUIDs []int  `json:"gpu_ids"`
		KV     string `json:"kv"`
		Slots  int    `json:"slots"`
		Video  bool   `json:"video"`
	} `json:"basalt,omitempty"`
}

// LoadProgress captures active model load progress when loading=true.
type LoadProgress struct {
	Model   string   `json:"model,omitempty"`
	Percent *float64 `json:"percent,omitempty"`
	Message string   `json:"message,omitempty"`
}

// Timings captures last-request throughput and speculative draft stats from /v1/status.
type Timings struct {
	CacheN             int     `json:"cache_n"`
	PromptN            int     `json:"prompt_n"`
	PromptPerSecond    float64 `json:"prompt_per_second"`
	PredictedN         int     `json:"predicted_n"`
	PredictedPerSecond float64 `json:"predicted_per_second"`
	DraftN             int     `json:"draft_n"`
	DraftNAccepted     int     `json:"draft_n_accepted"`
	At                 int64   `json:"at"`
}

// MachineTelemetry mirrors /v1/status.machine when reported by Basalt-Ada.
type MachineTelemetry struct {
	At  int64 `json:"at"`
	GPU *struct {
		Name     string  `json:"name"`
		UsedMiB  float64 `json:"used_mib"`
		TotalMiB float64 `json:"total_mib"`
		UtilPct  float64 `json:"util_pct"`
		TempC    float64 `json:"temp_c"`
		PowerW   float64 `json:"power_w"`
	} `json:"gpu,omitempty"`
	RAM *struct {
		UsedGiB  float64 `json:"used_gib"`
		TotalGiB float64 `json:"total_gib"`
	} `json:"ram,omitempty"`
}

// V1Status captures live metrics and model list from GET /v1/status.
type V1Status struct {
	Service       string            `json:"service"`
	Model         string            `json:"model"`
	Loaded        bool              `json:"loaded"`
	Loading       bool              `json:"loading"`
	Load          *LoadProgress     `json:"load,omitempty"`
	Asleep        bool              `json:"asleep"`
	ExternalSleep bool              `json:"external_sleep"`
	UptimeS       int64             `json:"uptime_s"`
	Engine        string            `json:"engine"`
	Models        []ModelEntry      `json:"models,omitempty"`
	LastTimings   *Timings          `json:"last_timings,omitempty"`
	Machine       *MachineTelemetry `json:"machine,omitempty"`
	Concurrency   *struct {
		Serving int `json:"serving"`
		Running int `json:"running"`
		Queued  int `json:"queued"`
	} `json:"concurrency,omitempty"`
	Activity *struct {
		Requests int `json:"requests"`
		InFlight int `json:"in_flight"`
	} `json:"activity,omitempty"`
	Startup *struct {
		State   string   `json:"state"`
		Total   int      `json:"total"`
		Checked int      `json:"checked"`
		Failed  []string `json:"failed"`
	} `json:"startup,omitempty"`
}

// Client talks to a running Basalt-Ada HTTP server.
type Client struct {
	BaseURLFunc func() string
	APIKeyFile  string
	httpClient  *http.Client
}

// NewClient creates a pooled HTTP client for Basalt-Ada.
func NewClient(baseURLFunc func() string, apiKeyFile string) *Client {
	return &Client{
		BaseURLFunc: baseURLFunc,
		APIKeyFile:  apiKeyFile,
		httpClient: &http.Client{
			Transport: &http.Transport{
				MaxIdleConns:        8,
				IdleConnTimeout:     30 * time.Second,
				DisableCompression:  false,
				DialContext:         (&net.Dialer{Timeout: 2 * time.Second}).DialContext,
				ResponseHeaderTimeout: 0, // per-request context controls timeout
			},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

// DeriveURL builds a reachable HTTP base URL from server.host and server.port.
func DeriveURL(host string, port int) string {
	h := strings.TrimSpace(host)
	if h == "" || h == "0.0.0.0" || h == "::" || h == "[::]" {
		h = "127.0.0.1"
	}
	if port <= 0 {
		port = 8080
	}
	return "http://" + net.JoinHostPort(h, strconv.Itoa(port))
}

func (c *Client) baseURL() string {
	if c.BaseURLFunc != nil {
		if u := strings.TrimRight(strings.TrimSpace(c.BaseURLFunc()), "/"); u != "" {
			return u
		}
	}
	return "http://127.0.0.1:8080"
}

func (c *Client) apiKey() string {
	if c.APIKeyFile == "" {
		return ""
	}
	b, err := os.ReadFile(c.APIKeyFile)
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(string(b), "\n")
	return strings.TrimSpace(strings.TrimSuffix(line, "\r"))
}

// HasAPIKeyConfigured reports whether an API key file is configured and readable.
func (c *Client) HasAPIKeyConfigured() bool {
	return c.apiKey() != ""
}

func (c *Client) client() *http.Client {
	if c.httpClient != nil {
		return c.httpClient
	}
	return http.DefaultClient
}

func (c *Client) doJSON(ctx context.Context, method, path string, timeout time.Duration, withAuth bool, body any, dst any) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL()+path, reader)
	if err != nil {
		return 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if withAuth {
		if key := c.apiKey(); key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
	}

	resp, err := c.client().Do(req)
	if err != nil {
		return 0, ErrUnavailable
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, err
	}

	if resp.StatusCode == http.StatusUnauthorized {
		return resp.StatusCode, ErrUnauthorized
	}
	if resp.StatusCode == http.StatusConflict {
		return resp.StatusCode, fmt.Errorf("%w: %s", ErrBusy, extractErrorMsg(raw))
	}
	if resp.StatusCode == http.StatusNotImplemented {
		return resp.StatusCode, fmt.Errorf("%w: %s", ErrUnsupported, extractErrorMsg(raw))
	}
	// /health returns 503 with valid JSON when health-loading=503 while loading.
	if resp.StatusCode/100 != 2 && !(path == "/health" && resp.StatusCode == http.StatusServiceUnavailable) {
		msg := extractErrorMsg(raw)
		if msg == "" {
			msg = fmt.Sprintf("Basalt-Ada returned HTTP %d", resp.StatusCode)
		}
		return resp.StatusCode, errors.New(msg)
	}
	if dst != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, dst); err != nil {
			return resp.StatusCode, fmt.Errorf("unexpected response from %s", path)
		}
	}
	return resp.StatusCode, nil
}

func extractErrorMsg(raw []byte) string {
	var parsed struct {
		Reason string `json:"reason"`
		Status string `json:"status"`
		Error  struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &parsed) == nil {
		if parsed.Error.Message != "" {
			return parsed.Error.Message
		}
		if parsed.Reason != "" {
			return parsed.Reason
		}
		if parsed.Status != "" {
			return parsed.Status
		}
	}
	s := strings.TrimSpace(string(raw))
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

func (c *Client) Health(ctx context.Context) (*Health, error) {
	var h Health
	_, err := c.doJSON(ctx, http.MethodGet, "/health", 2500*time.Millisecond, false, nil, &h)
	if err != nil {
		return nil, err
	}
	return &h, nil
}

func (c *Client) Status(ctx context.Context) (*V1Status, error) {
	var st V1Status
	_, err := c.doJSON(ctx, http.MethodGet, "/v1/status", 3500*time.Millisecond, true, nil, &st)
	if err != nil {
		return nil, err
	}
	return &st, nil
}

func (c *Client) Models(ctx context.Context) ([]ModelEntry, error) {
	var out struct {
		Data []ModelEntry `json:"data"`
	}
	_, err := c.doJSON(ctx, http.MethodGet, "/v1/models", 3500*time.Millisecond, true, nil, &out)
	if err != nil {
		return nil, err
	}
	return out.Data, nil
}

func (c *Client) Load(ctx context.Context, model string) (map[string]any, error) {
	payload := map[string]any{}
	if model != "" {
		payload["model"] = model
	}
	var res map[string]any
	_, err := c.doJSON(ctx, http.MethodPost, "/v1/load", 15*time.Minute, true, payload, &res)
	return res, err
}

func (c *Client) Unload(ctx context.Context, model string) (map[string]any, error) {
	payload := map[string]any{}
	if model != "" {
		payload["model"] = model
	}
	var res map[string]any
	_, err := c.doJSON(ctx, http.MethodPost, "/v1/unload", 90*time.Second, true, payload, &res)
	return res, err
}

func (c *Client) Sleep(ctx context.Context, model string) (map[string]any, error) {
	payload := map[string]any{}
	if model != "" {
		payload["model"] = model
	}
	var res map[string]any
	_, err := c.doJSON(ctx, http.MethodPost, "/sleep", 90*time.Second, true, payload, &res)
	return res, err
}

func (c *Client) Wake(ctx context.Context, model string) (map[string]any, error) {
	payload := map[string]any{}
	if model != "" {
		payload["model"] = model
	}
	var res map[string]any
	_, err := c.doJSON(ctx, http.MethodPost, "/wake", 5*time.Minute, true, payload, &res)
	return res, err
}

func (c *Client) Trim(ctx context.Context) (map[string]any, error) {
	var res map[string]any
	_, err := c.doJSON(ctx, http.MethodPost, "/v1/trim", 90*time.Second, true, map[string]any{}, &res)
	return res, err
}

func (c *Client) ClearCache(ctx context.Context) (map[string]any, error) {
	var res map[string]any
	_, err := c.doJSON(ctx, http.MethodPost, "/v1/cache/clear", 5*time.Minute, true, map[string]any{}, &res)
	return res, err
}
