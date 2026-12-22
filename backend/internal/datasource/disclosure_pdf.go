package datasource

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/ledongthuc/pdf"
)

// Fetch only an exact, previously catalogued CNINFO attachment. No user URLs or redirects.
func FetchDisclosurePDF(ctx context.Context, d Disclosure) ([]byte, []string, error) {
	if _, err := time.Parse(time.DateOnly, d.Day); err != nil || !cnID.MatchString(d.ID) || !strings.EqualFold(d.URL, "https://static.cninfo.com.cn/finalpage/"+d.Day+"/"+d.ID+".PDF") {
		return nil, nil, errors.New("公告附件地址不匹配")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.URL, nil)
	if err != nil {
		return nil, nil, err
	}
	client := http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, nil, errors.New("公告附件下载失败")
	}
	const limit = 24 << 20
	raw, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || len(raw) > limit || !bytes.HasPrefix(raw, []byte("%PDF-")) {
		return nil, nil, errors.New("非 PDF 或超过 24 MiB")
	}
	pages, err := extractDisclosure(ctx, raw)
	return raw, pages, err
}

func extractDisclosure(ctx context.Context, raw []byte) (pages []string, err error) {
	defer func() {
		if recover() != nil {
			pages = nil
			err = errors.New("PDF 版式不支持")
		}
	}()
	reader, err := pdf.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, errors.New("PDF 无法读取")
	}
	n := reader.NumPage()
	if n < 1 || n > 600 {
		return nil, errors.New("公告页数不支持")
	}
	pages = make([]string, n)
	total := 0
	for i := range pages {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var b strings.Builder
		var prev pdf.Text
		for _, g := range reader.Page(i + 1).Content().Text {
			if g.S == "" || strings.TrimSpace(g.S) == "" {
				continue
			}
			if b.Len() > 0 {
				switch {
				case math.Abs(g.Y-prev.Y) > 2 || g.X < prev.X-2:
					b.WriteByte('\n')
				case g.X-prev.X-math.Max(prev.W, prev.FontSize) > math.Max(3, prev.FontSize*.6):
					b.WriteByte('\t')
				}
			}
			b.WriteString(g.S)
			prev = g
		}
		pages[i] = strings.TrimSpace(b.String())
		total += b.Len()
		if total > 12<<20 {
			return nil, errors.New("公告文本过大")
		}
	}
	if total == 0 || !strings.ContainsFunc(strings.Join(pages, ""), func(r rune) bool { return unicode.Is(unicode.Han, r) }) {
		return nil, errors.New("未识别中文文本层，需核对原件")
	}
	return pages, nil
}
