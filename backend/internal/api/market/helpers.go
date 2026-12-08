package market

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"hi-stock/backend/internal/httpserver"
	"hi-stock/backend/internal/storage"
)

var shanghaiLocation = time.FixedZone("Asia/Shanghai", 8*60*60)

const epochISO = "1970-01-01T00:00:00.000Z"

type dateRange struct {
	Start string
	End   string
}

func nowISO() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}

func nowShanghaiDate() string {
	return time.Now().In(shanghaiLocation).Format("2006-01-02")
}

func parseDate(raw, label string, required bool) (string, error) {
	if raw == "" {
		if required {
			return "", httpserver.BadRequest(label + " 必须为 YYYY-MM-DD")
		}
		return "", nil
	}
	at, err := time.ParseInLocation("2006-01-02", raw, time.UTC)
	if err != nil || at.Format("2006-01-02") != raw {
		return "", httpserver.BadRequest(fmt.Sprintf("%s 非法：%s", label, raw))
	}
	return raw, nil
}

func parseOptionalDate(q map[string][]string, key, label string) (string, error) {
	values, exists := q[key]
	if !exists {
		return "", nil
	}
	raw := ""
	if len(values) > 0 {
		raw = values[0]
	}
	if raw == "" {
		return "", httpserver.BadRequest(fmt.Sprintf("%s 非法：%s", label, raw))
	}
	return parseDate(raw, label, false)
}

func parseQueryInt(raw string, fallback, minValue, maxValue int, label string) (int, error) {
	if strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < minValue || value > maxValue {
		return 0, httpserver.BadRequest(fmt.Sprintf("%s 非法：%s", label, raw))
	}
	return value, nil
}

func firstQuery(q map[string][]string, key string) string {
	values := q[key]
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

func queryMap(r *http.Request) map[string][]string {
	return r.URL.Query()
}

func requireString(value, message string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", httpserver.BadRequest(message)
	}
	return value, nil
}

func queryFlag(raw string, label string) (bool, error) {
	switch raw {
	case "0", "false":
		return false, nil
	case "1", "true":
		return true, nil
	default:
		return false, httpserver.BadRequest(label + " 必须是 true/false 或 1/0")
	}
}

func (a *API) resolve(raw string) (string, error) {
	if !strings.HasPrefix(raw, storage.BlobPrefix) {
		return raw, nil
	}
	if a.store == nil || a.store.Blobs == nil {
		return "", errors.New("blob store is unavailable")
	}
	return a.store.Blobs.Resolve(raw)
}

func (a *API) resolveText(value sql.NullString) (string, error) {
	if !value.Valid {
		return "", nil
	}
	return a.resolve(value.String)
}

func (a *API) stringArray(ctx context.Context, value sql.NullString) ([]string, error) {
	if !value.Valid || strings.TrimSpace(value.String) == "" {
		return []string{}, nil
	}
	raw, err := a.resolve(value.String)
	if err != nil {
		return nil, err
	}
	var items []string
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		return nil, fmt.Errorf("decode string array: %w", err)
	}
	if items == nil {
		items = []string{}
	}
	return items, nil
}

func (a *API) jsonValue(ctx context.Context, value sql.NullString, fallback any) (any, error) {
	if !value.Valid || strings.TrimSpace(value.String) == "" {
		return fallback, nil
	}
	raw, err := a.resolve(value.String)
	if err != nil {
		return nil, err
	}
	var decoded any
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		return nil, fmt.Errorf("decode json value: %w", err)
	}
	return decoded, nil
}

func (a *API) storeJSON(value any) (string, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	if a.store == nil || a.store.Blobs == nil {
		return string(raw), nil
	}
	stored, _, err := a.store.Blobs.MaybeOffload(string(raw), storage.DefaultOffloadThreshold)
	return stored, err
}

func stringPointer(value string) *string {
	return &value
}

func boolPointer(value bool) *bool {
	return &value
}

func asString(value any) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return typed
	case []byte:
		return string(typed)
	case time.Time:
		return typed.UTC().Format(time.RFC3339Nano)
	case int64:
		return strconv.FormatInt(typed, 10)
	case int:
		return strconv.Itoa(typed)
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(typed)
	default:
		return fmt.Sprint(typed)
	}
}

func asStringPtr(value any) *string {
	if value == nil {
		return nil
	}
	text := asString(value)
	if text == "" {
		return nil
	}
	return &text
}

func asInt64(value any) int64 {
	switch typed := value.(type) {
	case nil:
		return 0
	case int64:
		return typed
	case int:
		return int64(typed)
	case int32:
		return int64(typed)
	case float64:
		return int64(typed)
	case float32:
		return int64(typed)
	case []byte:
		parsed, _ := strconv.ParseInt(string(typed), 10, 64)
		return parsed
	case string:
		parsed, _ := strconv.ParseInt(typed, 10, 64)
		return parsed
	default:
		parsed, _ := strconv.ParseInt(fmt.Sprint(typed), 10, 64)
		return parsed
	}
}

func asIntPtr(value any) *int64 {
	if value == nil {
		return nil
	}
	parsed := asInt64(value)
	return &parsed
}

func asFloat64(value any) float64 {
	switch typed := value.(type) {
	case nil:
		return 0
	case float64:
		return typed
	case float32:
		return float64(typed)
	case int64:
		return float64(typed)
	case int:
		return float64(typed)
	case []byte:
		parsed, _ := strconv.ParseFloat(string(typed), 64)
		return parsed
	case string:
		parsed, _ := strconv.ParseFloat(typed, 64)
		return parsed
	default:
		parsed, _ := strconv.ParseFloat(fmt.Sprint(typed), 64)
		return parsed
	}
}

func asFloatPtr(value any) *float64 {
	if value == nil {
		return nil
	}
	parsed := asFloat64(value)
	if math.IsNaN(parsed) || math.IsInf(parsed, 0) {
		return nil
	}
	return &parsed
}

func asBool(value any) bool {
	switch typed := value.(type) {
	case bool:
		return typed
	case int64:
		return typed != 0
	case int:
		return typed != 0
	case float64:
		return typed != 0
	case []byte:
		return string(typed) == "1" || strings.EqualFold(string(typed), "true")
	case string:
		return typed == "1" || strings.EqualFold(typed, "true")
	default:
		return false
	}
}

func asDateString(value any) *string {
	switch typed := value.(type) {
	case nil:
		return nil
	case time.Time:
		text := typed.Format("2006-01-02")
		return &text
	case []byte:
		return dateStringPointer(string(typed))
	case string:
		return dateStringPointer(typed)
	default:
		text := fmt.Sprint(value)
		if len(text) >= 10 {
			text = text[:10]
		}
		return &text
	}
}

func dateStringPointer(text string) *string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if len(text) >= 10 {
		text = text[:10]
	}
	return &text
}

func asISOTime(value any) *string {
	switch typed := value.(type) {
	case nil:
		return nil
	case time.Time:
		text := typed.UTC().Format(time.RFC3339Nano)
		return &text
	case []byte:
		return normalizeISOTime(string(typed))
	case string:
		return normalizeISOTime(typed)
	default:
		return normalizeISOTime(fmt.Sprint(typed))
	}
}

func normalizeISOTime(text string) *string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05Z07:00",
		"2006-01-02 15:04:05",
	} {
		if parsed, err := time.ParseInLocation(layout, text, time.UTC); err == nil {
			normalized := parsed.UTC().Format(time.RFC3339Nano)
			return &normalized
		}
	}
	return &text
}

func asShanghaiSecond(value any) *string {
	switch typed := value.(type) {
	case nil:
		return nil
	case time.Time:
		text := typed.In(shanghaiLocation).Format("2006-01-02T15:04:05")
		return &text
	case []byte:
		return shanghaiSecondFromString(string(typed))
	case string:
		return shanghaiSecondFromString(typed)
	default:
		return shanghaiSecondFromString(fmt.Sprint(typed))
	}
}

func shanghaiSecondFromString(text string) *string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05.999999999"} {
		if parsed, err := time.ParseInLocation(layout, text, time.UTC); err == nil {
			normalized := parsed.In(shanghaiLocation).Format("2006-01-02T15:04:05")
			return &normalized
		}
	}
	if len(text) >= 19 {
		normalized := strings.Replace(text[:19], " ", "T", 1)
		return &normalized
	}
	return &text
}

func parseStoredTime(text string) (time.Time, bool) {
	text = strings.TrimSpace(text)
	if text == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		"2006-01-02T15:04:05.999999Z07:00",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999",
	} {
		if parsed, err := time.ParseInLocation(layout, text, time.UTC); err == nil {
			return parsed, true
		}
	}
	return time.Time{}, false
}

func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "unique constraint") || strings.Contains(text, "constraint failed")
}

func (a *API) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	if a.store == nil || a.store.OLTP == nil {
		return errors.New("sqlite store is unavailable")
	}
	return a.store.OLTP.WithTx(ctx, fn)
}

func (a *API) oltp() (*sql.DB, error) {
	if a.store == nil || a.store.OLTP == nil || a.store.OLTP.Reader == nil {
		return nil, httpserver.DBUnavailable("本地运行库不可用")
	}
	return a.store.OLTP.Reader, nil
}

func (a *API) oltpWriter() (*sql.DB, error) {
	if a.store == nil || a.store.OLTP == nil || a.store.OLTP.Writer == nil {
		return nil, httpserver.DBUnavailable("本地运行库不可用")
	}
	return a.store.OLTP.Writer, nil
}

func (a *API) olap() (*sql.DB, error) {
	if a.store == nil || a.store.OLAP == nil || a.store.OLAP.DB == nil {
		return nil, httpserver.DBUnavailable("行情库不可用")
	}
	return a.store.OLAP.DB, nil
}
