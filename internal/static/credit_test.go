package static

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/andybalholm/brotli"
)

const (
	doc      = "<!doctype html><html><body><div id=\"root\">hi</div></body></html>"
	credited = "<!doctype html><html><body><div id=\"root\">hi</div>" + creditLine + "</body></html>"
)

func ask(h http.Handler, method, path string, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func creditedSite(t *testing.T, on *bool, files map[string]string) http.Handler {
	t.Helper()
	return Credit(Handler(siteWith(t, files), true, CacheOpts{}), func() bool { return *on })
}

func gunzip(t *testing.T, b []byte) string {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func packed(t *testing.T, br bool, body string) string {
	t.Helper()
	var out bytes.Buffer
	var w io.WriteCloser = gzip.NewWriter(&out)
	if br {
		w = brotli.NewWriter(&out)
	}
	if _, err := io.WriteString(w, body); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// Every way a page is served carries the line, with a length that matches what is sent.
func TestEveryWayAPageIsServedCarriesTheLine(t *testing.T) {
	on := true
	h := creditedSite(t, &on, map[string]string{
		"index.html": doc, "about.html": doc, "docs/index.html": doc, "old.htm": doc, "404.html": doc,
		"both.html": doc, "both.html.br": "not served", "both.html.gz": "not served",
		"onlybr.html.br": packed(t, true, doc), "onlygz.html.gz": packed(t, false, doc),
	})
	for path, status := range map[string]int{
		"/": 200, "/index.html": 200, "/about": 200, "/about.html": 200, "/docs/": 200, "/old.htm": 200,
		"/a/client/route": 200, "/assets/missing.js": 404, "/both": 200, "/both.html": 200,
		"/onlybr": 200, "/onlybr.html": 200, "/onlygz": 200, "/404.html": 200,
	} {
		for _, accept := range []string{"", "br, gzip"} {
			if strings.HasPrefix(path, "/only") && accept == "" {
				continue
			}
			rec := ask(h, http.MethodGet, path, "Accept-Encoding", accept)
			body := rec.Body.String()
			if rec.Header().Get("Content-Encoding") == "gzip" {
				body = gunzip(t, rec.Body.Bytes())
			}
			if rec.Code != status || body != credited {
				t.Errorf("%s (%q): %d %q", path, accept, rec.Code, body)
			}
			if got := rec.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
				t.Errorf("%s: Content-Type = %q", path, got)
			}
			if n := rec.Header().Get("Content-Length"); n != "" && n != strconv.Itoa(rec.Body.Len()) {
				t.Errorf("%s (%q): Content-Length %s, sent %d", path, accept, n, rec.Body.Len())
			}
			head := ask(h, http.MethodHead, path, "Accept-Encoding", accept)
			if head.Code != status || head.Body.Len() != 0 || head.Header().Get("Content-Length") != rec.Header().Get("Content-Length") {
				t.Errorf("HEAD %s (%q): %d, %d bytes, length %q, GET had %q", path, accept, head.Code, head.Body.Len(),
					head.Header().Get("Content-Length"), rec.Header().Get("Content-Length"))
			}
		}
	}
}

// A browser must not be kept on the old copy when the line is turned on or off.
func TestTurningTheLineOnOrOffReachesACachedPage(t *testing.T) {
	on := false
	h := creditedSite(t, &on, map[string]string{"index.html": doc})

	plain := ask(h, http.MethodGet, "/")
	since := plain.Header().Get("Last-Modified")
	on = true
	now := ask(h, http.MethodGet, "/", "If-Modified-Since", since)
	tag := now.Header().Get("ETag")
	if now.Code != http.StatusOK || now.Body.String() != credited || tag == "" {
		t.Fatalf("turned on: %d, ETag %q, %q", now.Code, tag, now.Body)
	}
	if got := now.Header().Get("Last-Modified"); got != "" {
		t.Errorf("Last-Modified = %q, want none", got)
	}
	if rec := ask(h, http.MethodGet, "/", "If-None-Match", tag); rec.Code != http.StatusNotModified || rec.Body.Len() != 0 {
		t.Errorf("unchanged page: %d", rec.Code)
	}
	zipped := ask(h, http.MethodGet, "/", "Accept-Encoding", "gzip").Header().Get("ETag")
	if zipped == tag || zipped == "" {
		t.Errorf("compressed ETag = %q, plain = %q", zipped, tag)
	}
	on = false
	if rec := ask(h, http.MethodGet, "/", "If-None-Match", tag); rec.Code != http.StatusOK || rec.Body.String() != doc {
		t.Errorf("turned off: %d %q", rec.Code, rec.Body)
	}
}

func TestRangesCountTheLine(t *testing.T) {
	on := true
	h := creditedSite(t, &on, map[string]string{"index.html": doc})
	at := strings.Index(credited, creditLine)
	from, to := at-5, at+len(creditLine)+4
	rec := ask(h, http.MethodGet, "/", "Range", "bytes="+strconv.Itoa(from)+"-"+strconv.Itoa(to), "Accept-Encoding", "gzip")
	if rec.Code != http.StatusPartialContent || rec.Body.String() != credited[from:to+1] {
		t.Errorf("%d %q", rec.Code, rec.Body)
	}
	if got, want := rec.Header().Get("Content-Range"), "bytes "+strconv.Itoa(from)+"-"+strconv.Itoa(to)+"/"+strconv.Itoa(len(credited)); got != want {
		t.Errorf("Content-Range = %q, want %q", got, want)
	}
}

func TestALargePageCarriesTheLine(t *testing.T) {
	on := true
	filler := strings.Repeat("é<p>x</p>\n", (maxOnTheFlyGzip/10)+1)
	big := "<html><body>" + filler + "</body></html>"
	h := creditedSite(t, &on, map[string]string{"index.html": big})
	rec := ask(h, http.MethodGet, "/", "Accept-Encoding", "gzip")
	want := "<html><body>" + filler + creditLine + "</body></html>"
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "" || rec.Body.String() != want {
		t.Errorf("%d %q, %d bytes, want %d", rec.Code, rec.Header().Get("Content-Encoding"), rec.Body.Len(), len(want))
	}
}

// What is not a whole page is sent exactly as it is without Credit, headers included.
func TestWhatIsNotAPageIsLeftAlone(t *testing.T) {
	files := map[string]string{
		"index.html": doc, "part.html": "<div>a fragment</div>", "assets/app.js": "document.write('</body>')",
		"logo.svg": "<svg></body></svg>", "data.json": `{"a":"</body>"}`, "assets/app.js.br": "br bytes",
	}
	dir := siteWith(t, files)
	plain := Handler(dir, true, CacheOpts{})
	on := Credit(plain, func() bool { return true })
	for _, path := range []string{"/part.html", "/assets/app.js", "/logo.svg", "/data.json", "/rest/v1/x", "/assets"} {
		for _, accept := range []string{"", "br, gzip"} {
			sameAnswer(t, path, ask(plain, http.MethodGet, path, "Accept-Encoding", accept), ask(on, http.MethodGet, path, "Accept-Encoding", accept))
		}
	}
}

// With the line off, answers are those of a handler Credit never wrapped.
func TestTheLineOffChangesNothing(t *testing.T) {
	dir := siteWith(t, map[string]string{"index.html": doc, "about.html": doc, "about.html.br": "br bytes", "404.html": doc})
	plain := Handler(dir, true, CacheOpts{})
	off := Credit(plain, func() bool { return false })
	for _, path := range []string{"/", "/about", "/route", "/assets/none.js"} {
		for _, headers := range [][]string{nil, {"Accept-Encoding", "br, gzip"}, {"Range", "bytes=0-3"}} {
			got := ask(off, http.MethodGet, path, headers...)
			sameAnswer(t, path, ask(plain, http.MethodGet, path, headers...), got)
			body := got.Body.Bytes()
			if got.Header().Get("Content-Encoding") == "gzip" {
				body = []byte(gunzip(t, body))
			}
			if bytes.Contains(body, []byte("supatype")) {
				t.Errorf("%s carries the line", path)
			}
		}
	}
}

func sameAnswer(t *testing.T, name string, want, got *httptest.ResponseRecorder) {
	t.Helper()
	if want.Code != got.Code || !bytes.Equal(want.Body.Bytes(), got.Body.Bytes()) || !reflect.DeepEqual(want.Header(), got.Header()) {
		t.Errorf("%s: %d %v %q, want %d %v %q", name, got.Code, got.Header(), got.Body, want.Code, want.Header(), want.Body)
	}
}

func TestWhereTheLineGoes(t *testing.T) {
	pad := func(n int) string { return strings.Repeat("x", n) }
	for name, tc := range map[string]struct{ page, before string }{
		"the end of the body":        {"<body>a</body></html>", "</body></html>"},
		"any case":                   {"<BODY>a</BoDy ></HTML>", "</BoDy ></HTML>"},
		"the last one":               {"<script>'</body>'</script></body>", "</body>"},
		"no body tag":                {"<html>a</html>\n", "</html>\n"},
		"a script's text, then html": {"<html><script>'</body>'</script></html>", "</html>"},
		"only a script's text":       {"<p><script>w('</body></html>')</script>", ""},
		"a script after the end":     {"<body></body><script>a()</script>", "</body><script>a()</script>"},
		"a longer name":              {"<p></bodyguard>", ""},
		"a fragment":                 {"<div>a</div>", ""},
		"nothing":                    {"", ""},
		"split across two reads":     {pad(10) + "</body>" + pad(scanChunk-3), "</body>" + pad(scanChunk-3)},
		"at a read's edge":           {pad(10) + "</body>" + pad(scanChunk-7), "</body>" + pad(scanChunk-7)},
		"far from the end":           {"</body>" + pad(3*scanChunk), "</body>" + pad(3*scanChunk)},
	} {
		want := tc.page
		if tc.before != "" {
			want = strings.TrimSuffix(tc.page, tc.before) + creditLine + tc.before
		}
		if got := string(withCredit([]byte(tc.page))); got != want {
			t.Errorf("%s: put at %d, want before %d bytes of tail", name, strings.Index(got, creditLine), len(tc.before))
		}
	}
}

// A page that exists only compressed and unpacks past the cap is served as it is.
func TestAnUnreadablePageIsServedAsItIs(t *testing.T) {
	on := true
	h := creditedSite(t, &on, map[string]string{"bad.html.gz": "not gzip"})
	if rec := ask(h, http.MethodGet, "/bad", "Accept-Encoding", "gzip"); rec.Body.String() != "not gzip" {
		t.Errorf("%d %q", rec.Code, rec.Body)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "big.html.gz"), []byte(packed(t, false, strings.Repeat("a", maxUnpacked+1))), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openPage(dir, "big.html"); err == nil {
		t.Error("a page over the cap was unpacked")
	}
}

func TestWhatIsNotAReadableFileIsNotAPage(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "folder.html"), 0o750); err != nil {
		t.Fatal(err)
	}
	for name, at := range map[string][2]string{
		"a folder named as a page": {dir, "folder.html"},
		"a site that is not there": {filepath.Join(dir, "gone"), "index.html"},
	} {
		if p, err := openPage(at[0], at[1]); err == nil {
			p.close()
			t.Errorf("%s was opened", name)
		}
	}
}

// failsAfter is a page whose disk stops answering once ok reads have been made.
type failsAfter struct {
	io.ReaderAt
	ok int
}

func (f *failsAfter) ReadAt(p []byte, off int64) (int, error) {
	if f.ok--; f.ok < 0 {
		return 0, errors.New("the disk went away")
	}
	return f.ReaderAt.ReadAt(p, off)
}

// A page that cannot be read to its end is not given the line, since nothing says where its end is.
func TestAPageThatStopsReadingIsNotGivenTheLine(t *testing.T) {
	for reads := range 2 {
		src := &failsAfter{ReaderAt: strings.NewReader("<html><body>hi</body>"), ok: reads}
		if at, ok := lineOffset(src, 21); ok {
			t.Errorf("after %d reads the line went at %d", reads, at)
		}
	}
}

func TestAPageThatWillNotPackIsSentPlain(t *testing.T) {
	src := page{ReaderAt: &failsAfter{ReaderAt: strings.NewReader(doc)}, size: int64(len(doc)), close: func() {}}
	req := httptest.NewRequest(http.MethodHead, "/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	writeCredited(rec, req, src, int64(strings.Index(doc, "</body>")))
	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Errorf("Content-Encoding = %q, want none", got)
	}
	if got, want := rec.Header().Get("Content-Length"), strconv.Itoa(len(credited)); got != want {
		t.Errorf("Content-Length = %q, want %q", got, want)
	}
}

// The answer that nothing has changed carries the packed copy's own tag and no body.
func TestAPackedPageABrowserHoldsIsNotSentAgain(t *testing.T) {
	on := true
	h := creditedSite(t, &on, map[string]string{"index.html": doc})
	first := ask(h, http.MethodGet, "/", "Accept-Encoding", "gzip")
	tag := first.Header().Get("ETag")
	if first.Header().Get("Content-Encoding") != "gzip" || tag == "" {
		t.Fatalf("the first answer was not packed: %v", first.Header())
	}
	again := ask(h, http.MethodGet, "/", "Accept-Encoding", "gzip", "If-None-Match", tag)
	if again.Code != http.StatusNotModified || again.Body.Len() != 0 || again.Header().Get("ETag") != tag {
		t.Errorf("%d %q ETag %q, want 304 with no body and %q", again.Code, again.Body, again.Header().Get("ETag"), tag)
	}
}

func TestAPageThatIsNowhereIsNotFound(t *testing.T) {
	if _, err := openPage(t.TempDir(), "none.html"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("err = %v, want fs.ErrNotExist", err)
	}
}
