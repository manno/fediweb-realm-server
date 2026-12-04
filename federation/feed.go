package federation

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"time"
)

// FeedItem is what the <recently-here> widget renders.
type FeedItem struct {
	Activity   Activity `json:"activity"`
	Source     string   `json:"source"` // "local" | "peer"
	SourceName string   `json:"sourceName"`
}

func (f *Federation) feedItem(e Entry) FeedItem {
	a := e.Activity
	if _, ok := a["summary"]; !ok { // e.g. the realm server's own Arrive/Interact
		a = make(Activity, len(e.Activity)+1)
		maps.Copy(a, e.Activity)
		a["summary"] = Describe(a)
	}
	if e.Source == "" {
		return FeedItem{a, "local", f.o.Name}
	}
	return FeedItem{a, "peer", f.PeerName(e.Source)}
}

func (f *Federation) handleRecent(w http.ResponseWriter, r *http.Request) {
	n, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if n <= 0 || n > 100 {
		n = 20
	}
	items := []FeedItem{}
	for _, e := range f.o.Store.Recent(n) {
		items = append(items, f.feedItem(e))
	}
	writeJSON(w, 200, map[string]any{"realm": f.o.Name, "items": items})
}

func (f *Federation) handleRecentStream(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, 500, "streaming unsupported")
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)
	fmt.Fprint(w, ": hello\n\n")
	fl.Flush()

	ch := make(chan Entry, 32)
	off := f.o.Store.OnAppend(func(e Entry) {
		if !e.Federated {
			return
		}
		select {
		case ch <- e:
		default: // slow client: drop
		}
	})
	defer off()
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
		case e := <-ch:
			b, _ := json.Marshal(f.feedItem(e))
			fmt.Fprintf(w, "id: %d\ndata: %s\n\n", e.Seq, b)
		}
		fl.Flush()
	}
}
