package static

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/andybalholm/brotli"
)

// creditLine is the line a hosted site's pages carry. It is plain markup with inline styles and no
// script: under a Content-Security-Policy that refuses inline styles it is still a plain link. It is
// ASCII, so it reads the same whatever ASCII-compatible charset the page declares.
//
// On a page shorter than the window it sits at the window's bottom, not in the middle: the page's body
// is made as tall as the window, with its first margin kept inside it, and the line, 37px high, sticks
// to the end of it. The rule for the body weighs nothing (:where), so any height or layout the site
// sets itself wins.
const creditLine = `<div data-supatype-credit style="all:initial;display:block;position:sticky;top:calc(100vh - 37px);box-sizing:border-box;width:100%;clear:both;grid-column:1/-1;flex-shrink:0;padding:8px 12px;background:#111113;border-top:1px solid #2e2e33;color:#f4f4f5;text-align:center;font:400 13px/20px system-ui,-apple-system,'Segoe UI',Roboto,sans-serif">` +
	`<style>:where(body){display:flow-root;min-height:100vh;box-sizing:border-box}</style>` +
	`<a href="https://supatype.com" style="color:#f4f4f5;font:inherit;text-decoration:none">Proudly built with ` +
	`<svg aria-hidden="true" focusable="false" width="15" height="13" viewBox="0 0 143 126" fill="#b44cf0" style="display:inline-block;vertical-align:-2px">` +
	`<path d="M40.52 97.86H116.29L100.06 107.17V125.5H12.66ZM104.21 85.2H142.77L102.48 125.5H64.48ZM104.13 85.2 64.48 42.36 66.49 40.3H100.66L142.77 85.2ZM102.37 27.87H68.06L39.15 28.78 43.09 18.48V0H130.1ZM38.55 40.3H0L40.29 0H78.29ZM38.64 40.3 78.29 83.14 76.28 85.2H42.11L0 40.3Z"/>` +
	`</svg> <span style="font:inherit;font-weight:600">Supatype</span></a></div>`

const (
	// scanChunk is how much of a page is read at a time while looking for its end.
	scanChunk = 64 << 10
	// maxUnpacked caps a page that exists only precompressed, which has to be unpacked in memory.
	maxUnpacked = 16 << 20
)

// creditVersion goes into a credited page's ETag, so a new design of the line reaches browsers.
var creditVersion = func() uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(creditLine))
	return h.Sum32()
}()

type creditKey struct{}

// Credit makes Handler, run by next, add the "Proudly built with Supatype" line to the pages it
// serves, for the requests on says so. on is read on each request. A request it says no to is left
// exactly as it was.
func Credit(next http.Handler, on func() bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if on() {
			r = r.WithContext(context.WithValue(r.Context(), creditKey{}, true))
		}
		next.ServeHTTP(w, r)
	})
}

func creditOn(r *http.Request) bool {
	on, _ := r.Context().Value(creditKey{}).(bool)
	return on
}

// page is an HTML document as it lies on disk, before the line goes in.
type page struct {
	io.ReaderAt
	size    int64
	modTime time.Time
	close   func()
}

// serveCredited answers with the page at rel and the line in it. It reports false, having written
// nothing, when the line is off for this request, rel is not an HTML page, or the page has no end to
// put the line before.
//
// The answer is validated by an ETag alone, with no Last-Modified: the file's date does not change
// when the line is turned on or off, so If-Modified-Since would keep a browser on the old copy.
func serveCredited(w http.ResponseWriter, r *http.Request, dir, rel string) bool {
	if !creditOn(r) || !isPagePath(rel) {
		return false
	}
	p, err := openPage(dir, rel)
	if err != nil {
		return false
	}
	defer p.close()
	at, ok := lineOffset(p, p.size)
	if !ok {
		return false
	}
	writeCredited(w, r, p, at)
	return true
}

// writeCredited sends p with the line put in at offset at.
func writeCredited(w http.ResponseWriter, r *http.Request, p page, at int64) {
	total := p.size + int64(len(creditLine))
	content := io.ReadSeeker(io.NewSectionReader(spliced{page: p, at: at}, 0, total))
	tag := fmt.Sprintf("st-%x-%x-%x", creditVersion, p.size, p.modTime.UnixNano())
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Vary", "Accept-Encoding")
	if wantsGzip(r, total) {
		// A browser that holds this copy is told so before the page is packed for nothing.
		if packedTag := `"` + tag + `-gz"`; r.Header.Get("If-None-Match") == packedTag {
			w.Header().Del("Content-Type")
			w.Header().Set("ETag", packedTag)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		packed, err := gzipped(io.NewSectionReader(spliced{page: p, at: at}, 0, total))
		// A page that will not compress is sent as it is.
		if err == nil {
			content, tag = packed, tag+"-gz"
			w.Header().Set("Content-Encoding", "gzip")
		}
	}
	w.Header().Set("ETag", `"`+tag+`"`)
	http.ServeContent(w, r, "", time.Time{}, content)
}

func isPagePath(rel string) bool {
	ext := strings.ToLower(filepath.Ext(rel))
	return ext == ".html" || ext == ".htm"
}

// wantsGzip is the rule the handler compresses on the fly by: a small page, asked for whole.
func wantsGzip(r *http.Request, size int64) bool {
	return size <= maxOnTheFlyGzip && r.Header.Get("Range") == "" &&
		headerHasToken(r.Header.Get("Accept-Encoding"), "gzip")
}

func gzipped(src io.Reader) (*bytes.Reader, error) {
	var out bytes.Buffer
	zw := gzip.NewWriter(&out)
	if _, err := io.Copy(zw, src); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return bytes.NewReader(out.Bytes()), nil
}

// openPage opens the page at rel, or unpacks its .br or .gz copy when the build ships only that.
func openPage(dir, rel string) (page, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return page{}, err
	}
	defer func() {
		_ = root.Close()
	}()
	f, st, err := openRegular(root, rel)
	if errors.Is(err, fs.ErrNotExist) {
		return unpackPage(root, rel)
	}
	if err != nil {
		return page{}, err
	}
	return page{ReaderAt: f, size: st.Size(), modTime: st.ModTime(), close: func() { _ = f.Close() }}, nil
}

func openRegular(root *os.Root, rel string) (*os.File, fs.FileInfo, error) {
	f, err := root.Open(rel)
	if err != nil {
		return nil, nil, err
	}
	st, err := f.Stat()
	if err == nil && !st.Mode().IsRegular() {
		err = fmt.Errorf("static: %q is not a file", rel)
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, st, nil
}

func unpackPage(root *os.Root, rel string) (page, error) {
	suffix := ".br"
	f, st, err := openRegular(root, rel+suffix)
	if errors.Is(err, fs.ErrNotExist) {
		suffix = ".gz"
		f, st, err = openRegular(root, rel+suffix)
	}
	if err != nil {
		return page{}, err
	}
	defer func() {
		_ = f.Close()
	}()
	body, err := unpack(f, suffix)
	if err != nil {
		return page{}, err
	}
	return page{ReaderAt: bytes.NewReader(body), size: int64(len(body)), modTime: st.ModTime(), close: func() {}}, nil
}

func unpack(src io.Reader, suffix string) ([]byte, error) {
	var plain io.Reader = brotli.NewReader(src)
	if suffix == ".gz" {
		zr, err := gzip.NewReader(src)
		if err != nil {
			return nil, err
		}
		plain = zr
	}
	body, err := io.ReadAll(io.LimitReader(plain, maxUnpacked+1))
	if err == nil && len(body) > maxUnpacked {
		err = errors.New("static: page is too large to unpack")
	}
	return body, err
}

// withCredit is body with the line in it, or body itself when it has no end to put the line before.
func withCredit(body []byte) []byte {
	at, ok := lineOffset(bytes.NewReader(body), int64(len(body)))
	if !ok {
		return body
	}
	return slices.Concat(body[:at], []byte(creditLine), body[at:])
}

// lineOffset is where the line goes: before the last </body>, or before the last </html> in a page
// that leaves </body> out. A page with neither is a fragment, and is not touched. A tag that is only
// text inside a script does not count, since markup put there would break the script.
func lineOffset(doc io.ReaderAt, size int64) (int64, bool) {
	for _, tag := range []string{"</body", "</html"} {
		at, ok := lastTag(doc, size, tag)
		if ok && !insideScript(doc, size, at) {
			return at, true
		}
	}
	return 0, false
}

// lastTag finds the last tag, in any case, reading doc from its end.
func lastTag(doc io.ReaderAt, size int64, tag string) (int64, bool) {
	// Each read runs past its chunk by the tag and the byte after it, so one split in two is seen.
	buf := make([]byte, min(size, scanChunk+int64(len(tag))+1))
	for end := size; end > 0; end -= scanChunk {
		start := max(end-scanChunk, 0)
		chunk := buf[:min(end+int64(len(tag))+1, size)-start]
		if _, err := doc.ReadAt(chunk, start); err != nil && !errors.Is(err, io.EOF) {
			return 0, false
		}
		asciiLower(chunk)
		if i, ok := lastInChunk(chunk, tag, int(end-start)); ok {
			return start + int64(i), true
		}
	}
	return 0, false
}

// lastInChunk is the last place before limit where chunk holds tag as a whole name.
func lastInChunk(chunk []byte, tag string, limit int) (int, bool) {
	for i := bytes.LastIndex(chunk, []byte(tag)); i >= 0; i = bytes.LastIndex(chunk[:i+len(tag)-1], []byte(tag)) {
		after := i + len(tag)
		if i < limit && after < len(chunk) && strings.IndexByte(" \t\r\n\f/>", chunk[after]) >= 0 {
			return i, true
		}
	}
	return 0, false
}

// insideScript reports whether a script closes after at without one having opened.
func insideScript(doc io.ReaderAt, size, at int64) bool {
	rest := make([]byte, min(size-at, scanChunk))
	if _, err := doc.ReadAt(rest, at); err != nil && !errors.Is(err, io.EOF) {
		return true
	}
	asciiLower(rest)
	closes := bytes.Index(rest, []byte("</script"))
	opens := bytes.Index(rest, []byte("<script"))
	return closes >= 0 && (opens < 0 || closes < opens)
}

// asciiLower lowers b in place. bytes.ToLower would move offsets in a page that is not ASCII.
func asciiLower(b []byte) {
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
}

// spliced reads as page with creditLine put in at offset at, without holding the page in memory.
type spliced struct {
	page io.ReaderAt
	at   int64
}

func (s spliced) ReadAt(p []byte, off int64) (n int, err error) {
	for n < len(p) && err == nil {
		var m int
		switch pos := off + int64(n); {
		case pos < s.at:
			m, err = s.page.ReadAt(p[n:n+int(min(int64(len(p)-n), s.at-pos))], pos)
		case pos < s.at+int64(len(creditLine)):
			m = copy(p[n:], creditLine[pos-s.at:])
		default:
			m, err = s.page.ReadAt(p[n:], pos-int64(len(creditLine)))
		}
		n += m
	}
	return n, err
}
