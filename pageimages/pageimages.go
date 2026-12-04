// Package pageimages is an optional helper for sites, not part of the realm protocol:
// GET /api/page-images?url=<page>, the first image URLs of a public web page (for example
// for a memory game built from another site's pictures). realmd mounts it only when the realm config says "pageImages": true.
//
// Sites are static and a browser cannot read another site's HTML (CORS), so a site that
// wants "the pictures on that page" asks its realm. The realm fetches the page once, reads
// the <img> tags and returns absolute URLs; the browser then loads the images itself
// (<img> needs no CORS). Only pages, never images, pass through the realm.
//
// Guard rails, since this makes the realm fetch URLs a visitor typed:
//   - only browsers on a registered site origin may ask (Origin header)
//   - http(s) only, and every connection (redirects too) must go to a
//     public IP: loopback, private, link-local, CGNAT and similar ranges are refused at
//     dial time, so DNS tricks don't get around it
//   - 8 s timeout, 3 redirects, 2 MiB of HTML, HTML content types only
//   - 12 requests per minute per client IP, results cached for 10 minutes
package pageimages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"fediweb/realm/server"
)

const (
	pageImagesMax      = 60 // candidates: sites keep the suitable ones (size, shape, no icons)
	pageImagesBodyMax  = 2 << 20
	pageImagesPerMin   = 12
	pageImagesCacheTTL = 10 * time.Minute
)

// PageImages fetches pages for GET /api/page-images. AllowPrivate is for tests only.
type PageImages struct {
	AllowPrivate bool
	client       *http.Client

	mu    sync.Mutex
	cache map[string]pageImagesEntry
	ipWin map[string]*window
}

type pageImagesEntry struct {
	at     time.Time
	images []string
	final  string
}

func NewPageImages(allowPrivate bool) *PageImages {
	p := &PageImages{AllowPrivate: allowPrivate, cache: map[string]pageImagesEntry{}, ipWin: map[string]*window{}}
	dialer := &net.Dialer{Timeout: 5 * time.Second, Control: p.checkDial}
	p.client = &http.Client{
		Timeout: 8 * time.Second,
		Transport: &http.Transport{
			Proxy:                 nil, // dial the target itself, so checkDial sees its address
			DialContext:           dialer.DialContext,
			TLSHandshakeTimeout:   5 * time.Second,
			ResponseHeaderTimeout: 6 * time.Second,
			MaxIdleConns:          10,
			IdleConnTimeout:       30 * time.Second,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return errors.New("too many redirects")
			}
			return checkPageURL(req.URL)
		},
	}
	return p
}

var errPrivateAddr = errors.New("address is not public")

func (p *PageImages) checkDial(_, address string, _ syscall.RawConn) error {
	if p.AllowPrivate {
		return nil
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return err
	}
	if !server.PublicAddr(ip.Unmap()) {
		return errPrivateAddr
	}
	return nil
}

func checkPageURL(u *url.URL) error {
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("only http and https pages")
	}
	if u.User != nil {
		return errors.New("no credentials in the URL")
	}
	if u.Hostname() == "" {
		return errors.New("missing host")
	}
	return nil
}

func (p *PageImages) allowed(ip string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	w := p.ipWin[ip]
	if w == nil || now.Sub(w.start) > time.Minute {
		if len(p.ipWin) > 10_000 {
			p.ipWin = map[string]*window{}
		}
		p.ipWin[ip] = &window{start: now, count: 1}
		return true
	}
	w.count++
	return w.count <= pageImagesPerMin
}

func (p *PageImages) cached(key string) (pageImagesEntry, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.cache[key]
	return e, ok && time.Since(e.at) < pageImagesCacheTTL
}

func (p *PageImages) store(key string, e pageImagesEntry) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.cache) > 200 {
		for k, v := range p.cache {
			if time.Since(v.at) >= pageImagesCacheTTL {
				delete(p.cache, k)
			}
		}
		if len(p.cache) > 200 {
			p.cache = map[string]pageImagesEntry{}
		}
	}
	p.cache[key] = e
}

// Fetch returns up to pageImagesMax absolute image URLs from the page, in document order.
func (p *PageImages) Fetch(ctx context.Context, raw string) (images []string, final string, err error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, "", errors.New("not a URL")
	}
	if err := checkPageURL(u); err != nil {
		return nil, "", err
	}
	u.Fragment = ""
	key := u.String()
	if e, ok := p.cached(key); ok {
		return e.images, e.final, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, key, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	req.Header.Set("User-Agent", "fediweb-realm/0.1 (+page-images)")
	res, err := p.client.Do(req)
	if err != nil {
		if errors.Is(err, errPrivateAddr) {
			return nil, "", errPrivateAddr
		}
		return nil, "", fmt.Errorf("could not fetch the page: %v", unwrapURLError(err))
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("the page answered HTTP %d", res.StatusCode)
	}
	if mt, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type")); mt != "" && mt != "text/html" && mt != "application/xhtml+xml" {
		return nil, "", fmt.Errorf("not an HTML page (%s)", mt)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, pageImagesBodyMax))
	if err != nil {
		return nil, "", errors.New("could not read the page")
	}
	images = ExtractImages(string(body), res.Request.URL, pageImagesMax)
	final = res.Request.URL.String()
	p.store(key, pageImagesEntry{at: time.Now(), images: images, final: final})
	return images, final, nil
}

func unwrapURLError(err error) error {
	if ue, ok := errors.AsType[*url.Error](err); ok {
		return ue.Err
	}
	return err
}

var (
	reImgTag  = regexp.MustCompile(`(?is)<img\b[^>]*>`)
	reBaseTag = regexp.MustCompile(`(?is)<base\b[^>]*>`)
	reAttr    = regexp.MustCompile(`(?is)([a-z][a-z0-9_:-]*)\s*=\s*("[^"]*"|'[^']*'|[^\s"'>]+)`)
	reComment = regexp.MustCompile(`(?s)<!--.*?-->`)
)

func attrs(tag string) map[string]string {
	out := map[string]string{}
	for _, m := range reAttr.FindAllStringSubmatch(tag, -1) {
		name := strings.ToLower(m[1])
		if _, seen := out[name]; seen {
			continue
		}
		out[name] = html.UnescapeString(strings.Trim(m[2], `"'`))
	}
	return out
}

// ExtractImages reads <img> tags (src, else data-src / srcset, for lazy loaders) and returns
// up to max absolute http(s) URLs, without duplicates, data: URLs or 1×1 tracking pixels.
func ExtractImages(doc string, page *url.URL, max int) []string {
	doc = reComment.ReplaceAllString(doc, "")
	base := page
	if b := reBaseTag.FindString(doc); b != "" {
		if href := attrs(b)["href"]; href != "" {
			if bu, err := page.Parse(href); err == nil {
				base = bu
			}
		}
	}
	seen := map[string]bool{}
	out := []string{}
	for _, tag := range reImgTag.FindAllString(doc, -1) {
		a := attrs(tag)
		if tiny(a["width"]) || tiny(a["height"]) {
			continue
		}
		src := a["src"]
		if src == "" || strings.HasPrefix(src, "data:") {
			src = firstNonEmpty(a["data-src"], a["data-lazy-src"], a["data-original"], firstSrcset(a["srcset"]), firstSrcset(a["data-srcset"]))
		}
		if src == "" || strings.HasPrefix(src, "data:") {
			continue
		}
		u, err := base.Parse(strings.TrimSpace(src))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			continue
		}
		u.Fragment = ""
		s := u.String()
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
		if len(out) == max {
			break
		}
	}
	return out
}

// tiny: a declared size under 32px (tracking pixels, icons). Sites filter on the real size.
func tiny(v string) bool {
	n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(v), "px"))
	return err == nil && n < 32
}

func firstSrcset(s string) string {
	first, _, _ := strings.Cut(strings.TrimSpace(s), ",")
	u, _, _ := strings.Cut(strings.TrimSpace(first), " ")
	return u
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

// Attach mounts GET /api/page-images on the realm. realmd does so only when the realm config
// says "pageImages": true.
func Attach(r *server.Realm) *PageImages {
	p := NewPageImages(false)
	origins := map[string]bool{}
	for _, s := range r.Config.Sites {
		for _, o := range s.Origins {
			origins[o] = true
		}
	}
	r.Mux.HandleFunc("GET /api/page-images", func(w http.ResponseWriter, req *http.Request) {
		if !origins[req.Header.Get("Origin")] {
			fail(w, 403, "only pages of this realm's sites may ask")
			return
		}
		if !p.allowed(server.ClientIP(req)) {
			fail(w, 429, "slow down")
			return
		}
		raw := req.URL.Query().Get("url")
		if raw == "" {
			fail(w, 400, "url is required")
			return
		}
		limit := pageImagesMax
		if n, err := strconv.Atoi(req.URL.Query().Get("limit")); err == nil && n > 0 && n < limit {
			limit = n
		}
		images, final, err := p.Fetch(req.Context(), raw)
		if err != nil {
			fail(w, 422, err.Error())
			return
		}
		if len(images) > limit {
			images = images[:limit]
		}
		w.Header().Set("Cache-Control", "public, max-age=600")
		writeJSON(w, 200, map[string]any{"url": final, "images": images})
	})
	return p
}

type window struct {
	start time.Time
	count int
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
