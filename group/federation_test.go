package group_test

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"fediweb/realm/config"
	"fediweb/realm/federation"
	"fediweb/realm/federation/realmfed"
	"fediweb/realm/group"
	"fediweb/realm/server"
	"fediweb/realm/session"
)

// A fediverse account (as GoToSocial or Mastodon would) follows a group, gets new notes as
// posts by the group, their Delete, and can unfollow.
func TestFollowAGroupFromTheFediverse(t *testing.T) {
	// The realm, on a real listener so its URLs resolve.
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	base := "http://" + l.Addr().String()
	r, err := server.New(config.Config{BaseURL: base, Name: "magic", Sites: []config.Site{{ID: "hill", Origins: []string{site}, URL: "http://hill.test/"}},
		Groups: []config.Group{{ID: "hill-guestbook", Name: "Guestbook", Sites: []string{"hill"}},
			{ID: "lamp", Sites: []string{"hill"}, Kinds: []string{"Data"}, Visibility: "realm"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := realmfed.Attach(r, realmfed.Config{DataDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	group.Attach(r)
	srv := &httptest.Server{Listener: l, Config: &http.Server{Handler: r.Handler()}}
	srv.Start()
	t.Cleanup(func() { r.Close(); srv.Close() })

	// The follower's server: one account, an inbox that checks every signature.
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	der, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
	var mu sync.Mutex
	var got []map[string]any
	var F string
	mux := http.NewServeMux()
	fsrv := httptest.NewServer(mux)
	t.Cleanup(fsrv.Close)
	F = fsrv.URL
	actor := F + "/users/alice"
	// Like GoToSocial: the key lives at its own URL, which serves a stub of the actor with
	// the same id but no inbox, and there is no shared inbox.
	pubKey := map[string]any{"id": actor + "/main-key", "owner": actor, "publicKeyPem": string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))}
	mux.HandleFunc("GET /users/alice", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"id": actor, "type": "Person", "preferredUsername": "alice", "inbox": actor + "/inbox", "publicKey": pubKey})
	})
	mux.HandleFunc("GET /users/alice/main-key", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"id": actor, "type": "Person", "preferredUsername": "alice", "publicKey": pubKey})
	})
	inbox := func(w http.ResponseWriter, q *http.Request) {
		raw, _ := io.ReadAll(q.Body)
		signer, err := federation.VerifyRequest(q, raw, func(kid string, _ bool) (*rsa.PublicKey, string, error) {
			res, err := http.Get(strings.Split(kid, "#")[0])
			if err != nil {
				return nil, "", err
			}
			defer res.Body.Close()
			var a map[string]any
			json.NewDecoder(res.Body).Decode(&a)
			pk := a["publicKey"].(map[string]any)
			if pk["id"] != kid {
				return nil, "", io.ErrUnexpectedEOF
			}
			k, err := federation.ParsePublicKeyPEM(pk["publicKeyPem"].(string))
			return k, a["id"].(string), err
		})
		var m map[string]any
		json.Unmarshal(raw, &m)
		if err != nil {
			m["signer"] = "INVALID: " + err.Error()
		} else {
			m["signer"] = signer
		}
		mu.Lock()
		got = append(got, m)
		mu.Unlock()
		w.WriteHeader(202)
	}
	mux.HandleFunc("POST /inbox", inbox)
	mux.HandleFunc("POST /users/alice/inbox", inbox)
	wait := func(typ string) map[string]any {
		t.Helper()
		for range 100 {
			mu.Lock()
			for j, m := range got {
				if m["type"] == typ {
					got = append(got[:j:j], got[j+1:]...)
					mu.Unlock()
					return m
				}
			}
			mu.Unlock()
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("no %s delivered", typ)
		return nil
	}
	send := func(inbox string, a map[string]any) int {
		body, _ := json.Marshal(a)
		req, _ := http.NewRequest("POST", inbox, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/activity+json")
		if err := federation.SignRequest(req, body, actor+"/main-key", key); err != nil {
			t.Fatal(err)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}

	// Discovery: WebFinger for the account name, with - or _.
	host, _ := url.Parse(base)
	group := base + "/groups/hill-guestbook"
	for _, name := range []string{"hill_guestbook", "hill-guestbook"} {
		res, err := http.Get(base + "/.well-known/webfinger?resource=" + url.QueryEscape("acct:"+name+"@"+host.Host))
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("webfinger %s: %v %v", name, err, res.StatusCode)
		}
		var jrd map[string]any
		json.NewDecoder(res.Body).Decode(&jrd)
		res.Body.Close()
		if jrd["links"].([]any)[0].(map[string]any)["href"] != group {
			t.Fatalf("webfinger %s: %v", name, jrd)
		}
	}
	_, a := call(t, "GET", group, nil, "", "")
	if a["preferredUsername"] != "hill_guestbook" || a["publicKey"].(map[string]any)["owner"] != group || a["url"] != group || !strings.Contains(fmt.Sprint(a["attachment"]), "http://hill.test/") {
		t.Fatalf("group actor: %v", a)
	}
	if st, _ := call(t, "POST", base+"/groups/lamp/inbox", map[string]any{}, "", ""); st != 501 {
		t.Fatalf("a realm-only group isn't followable: %d", st)
	}

	// Follow: Accept comes back, signed by the group.
	if st := send(group+"/inbox", map[string]any{"@context": federation.AS2, "id": actor + "/follows/1", "type": "Follow", "actor": actor, "object": group}); st != 202 {
		t.Fatalf("follow: %d", st)
	}
	if acc := wait("Accept"); acc["signer"] != group || acc["actor"] != group {
		t.Fatalf("accept: %v", acc)
	}
	if _, fl := call(t, "GET", group+"/followers", nil, "", ""); fl["totalItems"] != float64(1) {
		t.Fatalf("followers: %v", fl)
	}

	// A new entry reaches the follower as the group's post.
	_, s := call(t, "POST", base+"/sessions", map[string]any{"siteId": "hill"}, "", site)
	r.Sessions.SetProfile(s["sessionId"].(string), &session.Profile{Actor: "https://social.test/users/carol", Handle: "carol@social.test", Name: "Carol <3", URL: "https://social.test/@carol", Method: "oauth", VerifiedAt: time.Now()})
	_, it := call(t, "POST", group+"/items", map[string]any{"content": "Hello from the hill", "context": "main"}, s["token"].(string), site)
	cr := wait("Create")
	note := cr["object"].(map[string]any)
	if cr["signer"] != group || note["attributedTo"] != group || !strings.Contains(note["content"].(string), "Hello from the hill") ||
		!strings.Contains(note["content"].(string), "Carol &lt;3") || !strings.Contains(note["content"].(string), "@carol@social.test") {
		t.Fatalf("create: %v", cr)
	}
	_, post := call(t, "GET", note["id"].(string), nil, "", "")
	if post["id"] != note["id"] || post["attributedTo"] != group {
		t.Fatalf("post: %v", post)
	}
	// Removing it sends a Delete.
	call(t, "DELETE", group+"/items/"+it["id"].(string), nil, s["token"].(string), site)
	if d := wait("Delete"); d["object"].(map[string]any)["id"] != note["id"] {
		t.Fatalf("delete: %v", d)
	}

	// Unfollow.
	send(group+"/inbox", map[string]any{"@context": federation.AS2, "id": actor + "/undo/1", "type": "Undo", "actor": actor,
		"object": map[string]any{"id": actor + "/follows/1", "type": "Follow", "actor": actor, "object": group}})
	if _, fl := call(t, "GET", group+"/followers", nil, "", ""); fl["totalItems"] != float64(0) {
		t.Fatalf("after undo: %v", fl)
	}
}
