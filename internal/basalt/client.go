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
	ErrUnauthorized = errors.New("Basalt-Ada rejected authentication; check -basalt-api-key-file")
	ErrBusy         = errors.New("Basalt-Ada is busy with active or queued requests")
	ErrUnsupported  = errors.New("Operation not supported by this Basalt-Ada engine/platform")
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

// ModelEntry mirrors an item in GET /v1/models.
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

// V1Status captures key live metrics from GET /v1/status.
type V1Status struct {
	Service       string `json:"service"`
	Model         string `json:"model"`
	Loaded        bool   `json:"loaded"`
	Loading       bool   `json:"loading"`
	Asleep        bool   `json:"asleep"`
	ExternalSleep bool   `json:"external_sleep"`
	UptimeS       int64  `json:"uptime_s"`
	Engine        string `json:"engine"`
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
}

// DeriveURL builds a reachable HTTP base URL from server.host and server.port.
// Empty, wildcard (0.0.0.0 / ::) hosts map to 127.0.0.1 for local server probes.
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

	httpClient := &http.Client{
		Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := httpClient.Do(req)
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

// Health probes GET /health without triggering a model load.
func (c *Client) Health(ctx context.Context) (*Health, error) {
	var h Health
	_, err := c.doJSON(ctx, http.MethodGet, "/health", 2500*time.Millisecond, false, nil, &h)
	if err != nil {
		return nil, err
	}
	return &h, nil
}

// Models fetches GET /v1/models without triggering a model load.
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

// Status fetches GET /v1/status without triggering a model load.
func (c *Client) Status(ctx context.Context) (*V1Status, error) {
	var st V1Status
	_, err := c.doJSON(ctx, http.MethodGet, "/v1/status", 3500*time.Millisecond, true, nil, &st)
	if err != nil {
		return nil, err
	}
	return &st, nil
}

// Load requests POST /v1/load for the specified model.
func (c *Client) Load(ctx context.Context, model string) (map[string]any, error) {
	payload := map[string]any{}
	if model != "" {
		payload["model"] = model
	}
	var res map[string]any
	_, err := c.doJSON(ctx, http.MethodPost, "/v1/load", 15*time.Minute, true, payload, &res)
	return res, err
}

// Unload requests POST /v1/unload for the specified model.
func (c *Client) Unload(ctx context.Context, model string) (map[string]any, error) {
	payload := map[string]any{}
	if model != "" {
		payload["model"] = model
	}
	var res map[string]any
	_, err := c.doJSON(ctx, http.MethodPost, "/v1/unload", 90*time.Second, true, payload, &res)
	return res, err
}

// Sleep requests POST /sleep (for one model, or server-wide when model == "").
func (c *Client) Sleep(ctx context.Context, model string) (map[string]any, error) {
	payload := map[string]any{}
	if model != "" {
		payload["model"] = model
	}
	var res map[string]any
	_, err := c.doJSON(ctx, http.MethodPost, "/sleep", 90*time.Second, true, payload, &res)
	return res, err
}

// Wake requests POST /wake (for one model, or server-wide when model == "").
func (c *Client) Wake(ctx context.Context, model string) (map[string]any, error) {
	payload := map[string]any{}
	if model != "" {
		payload["model"] = model
	}
	var res map[string]any
	_, err := c.doJSON(ctx, http.MethodPost, "/wake", 5*time.Minute, true, payload, &res)
	return res, err
}

// Trim requests POST /v1/trim to move conversations to disk and reclaim RAM.
func (c *Client) Trim(ctx context.Context) (map[string]any, error) {
	var res map[string]any
	_, err := c.doJSON(ctx, http.MethodPost, "/v1/trim", 90*time.Second, true, map[string]any{}, &res)
	return res, err
}
