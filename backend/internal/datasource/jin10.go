package datasource

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// NewsItem represents a normalized market flash item (e.g. from Jin10).
type NewsItem struct {
	ExternalID  string
	Source      string
	PublishedAt string
	Title       string
	Content     string
	Importance  int
}

// FetchJin10Flash fetches latest flash news items from a Jin10-compatible endpoint.
func FetchJin10Flash(ctx context.Context, client *http.Client, endpoint string) ([]NewsItem, error) {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	if strings.TrimSpace(endpoint) == "" {
		endpoint = "https://flash-api.jin10.com/get_flash_list?channel=-8200"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("x-app-id", "bVBF4FyRTn5NJF5n")
	req.Header.Set("x-version", "1.0.0")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("jin10 HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	var env struct {
		Data []struct {
			ID        string `json:"id"`
			Time      string `json:"time"`
			Important int    `json:"important"`
			Data      struct {
				Title   string `json:"title"`
				Content string `json:"content"`
			} `json:"data"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, err
	}
	items := make([]NewsItem, 0, len(env.Data))
	for _, row := range env.Data {
		if strings.TrimSpace(row.Data.Content) == "" && strings.TrimSpace(row.Data.Title) == "" {
			continue
		}
		items = append(items, NewsItem{
			ExternalID:  row.ID,
			Source:      "jin10",
			PublishedAt: row.Time,
			Title:       row.Data.Title,
			Content:     row.Data.Content,
			Importance:  row.Important,
		})
	}
	return items, nil
}
