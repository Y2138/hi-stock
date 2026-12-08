package datasource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"hi-stock/backend/internal/storage"
)

// HithinkClient calls the Hithink (扶摇) REST API with strict `code == 0` envelope checks,
// rate limiting, and exponential backoff on 429/5xx. API keys never enter logs or URLs.
type HithinkClient struct {
	BaseURL     string
	APIKey      string
	HTTP        *http.Client
	MinInterval time.Duration
	MaxRetries  int

	mu      sync.Mutex
	lastReq time.Time
}

type HithinkEnvelope struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Msg     string          `json:"msg"`
	Data    json.RawMessage `json:"data"`
}

func NewHithinkClient(baseURL, apiKey string) *HithinkClient {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = "https://open.hithink.com"
	}
	return &HithinkClient{
		BaseURL:     strings.TrimRight(baseURL, "/"),
		APIKey:      apiKey,
		HTTP:        &http.Client{Timeout: 30 * time.Second},
		MinInterval: 120 * time.Millisecond,
		MaxRetries:  3,
	}
}

// Get executes a rate-limited GET against Hithink and enforces business envelope `code == 0`.
func (c *HithinkClient) Get(ctx context.Context, path string, params map[string]string) (json.RawMessage, error) {
	if strings.TrimSpace(c.APIKey) == "" {
		return nil, errors.New("hithink api key is not configured")
	}
	u, err := url.Parse(c.BaseURL + path)
	if err != nil {
		return nil, fmt.Errorf("invalid url: %w", err)
	}
	q := u.Query()
	for k, v := range params {
		if v != "" {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()

	retries := c.MaxRetries
	if retries < 0 {
		retries = 0
	}
	var lastErr error
	for attempt := 0; attempt <= retries; attempt++ {
		if err := c.waitRateLimit(ctx); err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
		req.Header.Set("Accept", "application/json")

		resp, err := c.HTTP.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("hithink %s network error: %w", path, err)
			if attempt < retries && sleepCtx(ctx, backoffDuration(attempt)) == nil {
				continue
			}
			return nil, lastErr
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		resp.Body.Close()
		if readErr != nil {
			lastErr = fmt.Errorf("hithink %s read error: %w", path, readErr)
			if attempt < retries && sleepCtx(ctx, backoffDuration(attempt)) == nil {
				continue
			}
			return nil, lastErr
		}

		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			lastErr = fmt.Errorf("hithink %s HTTP %d", path, resp.StatusCode)
			if attempt < retries && sleepCtx(ctx, backoffDuration(attempt)) == nil {
				continue
			}
			return nil, lastErr
		}
		if resp.StatusCode >= 400 {
			return nil, fmt.Errorf("hithink %s HTTP %d", path, resp.StatusCode)
		}

		var env HithinkEnvelope
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("hithink %s invalid json envelope: %w", path, err)
		}
		// Hard constraint (AGENTS.md Section 3): MUST verify business envelope code == 0.
		if env.Code != 0 {
			msg := env.Message
			if msg == "" {
				msg = env.Msg
			}
			return nil, fmt.Errorf("hithink %s business error code=%d msg=%s", path, env.Code, msg)
		}
		if len(env.Data) == 0 || string(env.Data) == "null" {
			return nil, fmt.Errorf("hithink %s returned empty data", path)
		}
		return env.Data, nil
	}
	return nil, lastErr
}

func (c *HithinkClient) waitRateLimit(ctx context.Context) error {
	if c.MinInterval <= 0 {
		return nil
	}
	c.mu.Lock()
	wait := c.MinInterval - time.Since(c.lastReq)
	if wait > 0 {
		c.lastReq = time.Now().Add(wait)
		c.mu.Unlock()
		return sleepCtx(ctx, wait)
	}
	c.lastReq = time.Now()
	c.mu.Unlock()
	return nil
}

func backoffDuration(attempt int) time.Duration {
	return time.Duration(1<<uint(attempt)) * 250 * time.Millisecond
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// BarRecord represents a single OHLCV bar ready to upsert into DuckDB market_bar.
type BarRecord struct {
	InstrumentID int64
	Freq         string
	BarDate      string // YYYY-MM-DD
	BarTime      string
	Open         float64
	High         float64
	Low          float64
	Close        float64
	Volume       *float64
	Turnover     *float64
	Adjustment   string
	Channel      string
	PrevClose    *float64
	VolumeUnit   string
}

// UpsertBarsToDuckDB replaces overlapping bars for (instrument_id, freq, bar_date, bar_time)
// and appends the fresh rows into DuckDB market_bar.
func UpsertBarsToDuckDB(ctx context.Context, duck *storage.DuckDBStore, bars []BarRecord) (int, error) {
	if len(bars) == 0 {
		return 0, nil
	}
	tx, err := duck.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	delStmt, err := tx.PrepareContext(ctx, `
		DELETE FROM market_bar
		WHERE instrument_id = ? AND freq = ? AND bar_date = CAST(? AS DATE) AND bar_time = CAST(? AS TIMESTAMPTZ)
	`)
	if err != nil {
		return 0, err
	}
	defer delStmt.Close()

	insStmt, err := tx.PrepareContext(ctx, `
		INSERT INTO market_bar (
			instrument_id, freq, bar_date, bar_time,
			open, high, low, close, volume,
			adjustment, channel, fetched_at, turnover,
			open_raw, high_raw, low_raw, close_raw, prev_close, volume_unit
		) VALUES (
			?, ?, CAST(? AS DATE), CAST(? AS TIMESTAMPTZ),
			?, ?, ?, ?, ?,
			?, ?, CURRENT_TIMESTAMP, ?,
			NULL, NULL, NULL, NULL, ?, ?
		)
	`)
	if err != nil {
		return 0, err
	}
	defer insStmt.Close()

	for _, b := range bars {
		if b.Freq == "" {
			b.Freq = "day"
		}
		if b.Channel == "" {
			b.Channel = "hithink"
		}
		barTime := strings.TrimSpace(b.BarTime)
		if barTime == "" {
			barTime = b.BarDate + " 00:00:00+00"
		}
		if _, err := delStmt.ExecContext(ctx, b.InstrumentID, b.Freq, b.BarDate, barTime); err != nil {
			return 0, err
		}
		if _, err := insStmt.ExecContext(ctx,
			b.InstrumentID, b.Freq, b.BarDate, barTime,
			b.Open, b.High, b.Low, b.Close, b.Volume,
			b.Adjustment, b.Channel, b.Turnover, b.PrevClose, b.VolumeUnit,
		); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(bars), nil
}
