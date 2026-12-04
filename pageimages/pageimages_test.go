package pageimages

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"fediweb/realm/config"
	"fediweb/realm/server"
)

func TestExtractImages(t *testing.T) {
	page, _ := url.Parse("https://example.org/blog/post.html")
	doc := `<html><head><base href="/static/"></head><body>
	<img src="a.png"><IMG SRC='https://cdn.example.org/b.jpg' alt="b">
	<!-- <img src="commented.png"> -->
	<img src="data:image/gif;base64,R0lGOD" data-src="lazy.webp">
	<img srcset="small.jpg 480w, big.jpg 1080w">
	<img src="pixel.gif" width="1" height="1"><img src="icon.png" width="16px">
	<img src="a.png#again"><img src="javascript:alert(1)"><img src="/c&amp;d.png">
	</body></html>`
	got := ExtractImages(doc, page, 20)
	want := []string{
		"https://example.org/static/a.png",
		"https://cdn.example.org/b.jpg",
		"https://example.org/static/lazy.webp",
		"https://example.org/static/small.jpg",
		"https://example.org/c&d.png",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	if n := len(ExtractImages(strings.Repeat(`<img src="x.png?`, 1)+`">`+manyImgs(30), page, 20)); n != 20 {
		t.Fatalf("limit: got %d", n)
	}
}

func manyImgs(n int) string {
	var b strings.Builder
	for i := range n {
		b.WriteString(`<img src="/i` + string(rune('a'+i%26)) + string(rune('a'+i/26)) + `.png">`)
	}
	return b.String()
}

func TestPageImagesEndpoint(t *testing.T) {
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<img src="/one.png"><img src="two.png">`))
	}))
	defer page.Close()

	const siteOrigin = "http://hill.test"
	r, err := server.New(config.Config{BaseURL: "http://realm.test", Sites: []config.Site{{ID: "hill", Origins: []string{siteOrigin}}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	p := Attach(r)
	srv := httptest.NewServer(r.Handler())
	t.Cleanup(func() { r.Close(); srv.Close() })
	get := func(origin, target string) (int, map[string]any) {
		req, _ := http.NewRequest("GET", srv.URL+"/api/page-images?url="+url.QueryEscape(target), nil)
		req.Header.Set("Origin", origin)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var b map[string]any
		_ = json.NewDecoder(res.Body).Decode(&b)
		return res.StatusCode, b
	}

	// The realm refuses loopback and private addresses: the test server is on 127.0.0.1.
	if c, b := get(siteOrigin, page.URL+"/"); c != 422 || !strings.Contains(b["error"].(string), "not public") {
		t.Fatalf("loopback: %d %v", c, b)
	}
	if c, _ := get("http://elsewhere.test", page.URL+"/"); c != 403 {
		t.Fatalf("foreign origin: %d", c)
	}
	if c, _ := get(siteOrigin, "file:///etc/passwd"); c != 422 {
		t.Fatalf("file URL: %d", c)
	}

	p.AllowPrivate = true
	c, b := get(siteOrigin, page.URL+"/dir/")
	if c != 200 {
		t.Fatalf("fetch: %d %v", c, b)
	}
	var imgs []string
	for _, v := range b["images"].([]any) {
		imgs = append(imgs, v.(string))
	}
	if want := []string{page.URL + "/one.png", page.URL + "/dir/two.png"}; !reflect.DeepEqual(imgs, want) {
		t.Fatalf("got %q want %q", imgs, want)
	}
}

func TestPublicAddr(t *testing.T) {
	p := NewPageImages(false)
	for addr, want := range map[string]bool{
		"93.184.215.14:443": true, "[2606:4700::1111]:443": true,
		"127.0.0.1:80": false, "10.1.2.3:80": false, "192.168.1.1:80": false, "169.254.169.254:80": false,
		"[::1]:80": false, "[fd00::1]:80": false, "[::ffff:127.0.0.1]:80": false, "100.64.0.1:80": false,
	} {
		if got := p.checkDial("tcp", addr, nil) == nil; got != want {
			t.Errorf("%s: public=%v, want %v", addr, got, want)
		}
	}
}
