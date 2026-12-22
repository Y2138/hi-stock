package datasource

import (
	"os"
	"strings"
	"testing"
)

func TestPDFOriginAndInvalidFile(t *testing.T) {
	if _, _, err := FetchDisclosurePDF(t.Context(), Disclosure{ID: "1", Day: "2026-12-04", URL: "http://localhost/1.PDF"}); err == nil {
		t.Fatal("untrusted origin")
	}
	if _, err := extractDisclosure(t.Context(), []byte("%PDF-broken")); err == nil {
		t.Fatal("broken PDF")
	}
}
func TestPDFOperatingLive(t *testing.T) {
	if os.Getenv("CNINFO_PDF_TEST") != "1" {
		t.Skip("optional online test")
	}
	for _, id := range []string{"1225706188", "1225705057", "1225706703"} {
		_, pages, err := FetchDisclosurePDF(t.Context(), Disclosure{ID: id, Day: "2026-12-04", URL: "https://static.cninfo.com.cn/finalpage/2026-12-04/" + id + ".PDF"})
		if err != nil {
			t.Error(id, err)
			continue
		}
		r := []rune(pages[0])
		t.Log(id, len(pages), string(r[:min(len(r), 520)]))
		if !strings.Contains(pages[0], "2026") {
			t.Error("missing year")
		}
	}
}
