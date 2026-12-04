package as2

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"fediweb/realm/as2/eventschema"
)

// The schema and ParseEvent must agree on every client event: what one accepts, the other
// accepts too.
func TestParseEventAgreesWithSchema(t *testing.T) {
	cases := []string{
		`{"type":"arrive","place":"/library"}`,
		`{"type":"arrive","place":"/library","name":"Library"}`,
		`{"type":"interact","object":"reading-lamp","action":"toggle","name":"Reading lamp"}`,
		`{"type":"interact","object":"guestbook","place":"/garden"}`,
		`{"type":"private","object":"diary","action":"read"}`,
		`{"type":"interact","object":"beacon","action":"toggle","result":{"on":true}}`,
		`{"type":"interact","object":"beacon","result":{"on":false}}`,
		`{"type":"interact","object":"beacon","result":{"on":"yes"}}`,
		`{"type":"interact","object":"beacon","result":{"on":true,"x":1}}`,
		`{"type":"interact","object":"beacon","result":{"count":3}}`,
		`{"type":"interact","object":"beacon","result":true}`,
		`{"type":"arrive"}`,
		`{"type":"arrive","place":""}`,
		`{"type":"arrive","place":"/a b"}`,
		`{"type":"arrive","place":"/library","object":"lamp"}`,
		`{"type":"arrive","place":"/library","x":3,"y":4}`,
		`{"type":"arrive","place":"/library","rect":[0,0,1,1]}`,
		`{"type":"interact"}`,
		`{"type":"interact","object":"lamp","action":"Toggle"}`,
		`{"type":"interact","object":"lamp","action":"sign the book"}`,
		`{"type":"interact","object":"lamp","position":{}}`,
		`{"type":"interact","object":"lamp","name":""}`,
		`{"type":"interact","object":"lamp","name":"tab\there"}`,
		`{"type":"leave","place":"/library"}`,
		`{"type":"Arrive","place":"/library"}`,
		`{"place":"/library"}`,
	}
	for _, c := range cases {
		var body map[string]any
		if err := json.Unmarshal([]byte(c), &body); err != nil {
			t.Fatal(err)
		}
		_, parseErr := ParseEvent(body)
		schemaErr := eventschema.Validate("ClientEvent", []byte(c))
		if (parseErr == nil) != (schemaErr == nil) {
			t.Errorf("%s\n  ParseEvent: %v\n  schema:     %v", c, parseErr, schemaErr)
		}
	}
}

// Build's output for every client event type is a valid RealmActivity.
func TestBuildMatchesSchema(t *testing.T) {
	u := URIs{Base: "http://realm.test"}
	who := Author{VisitorID: "v1", SiteID: "garden", CurrentPlace: "/pond"}
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	on := true
	for _, ev := range []Event{
		{Type: "arrive", Place: "/library", Name: "Library"},
		{Type: "arrive", Place: "/library"},
		{Type: "interact", Object: "lamp", Action: "toggle", Name: "Lamp"},
		{Type: "interact", Object: "lamp"},
		{Type: "interact", Object: "beacon", Action: "toggle", On: &on},
		{Type: "private", Object: "diary", Place: "/quiet-corner"},
	} {
		a := Build(u, "https://fediweb.test/ns#", ev, who, "id1", now)
		if err := eventschema.Validate("RealmActivity", a); err != nil {
			t.Errorf("%+v: %v", ev, err)
		}
		if err := eventschema.Validate("RealmActivity", a.WithoutContext()); err != nil {
			t.Errorf("%+v without @context: %v", ev, err)
		}
	}
}

// The vendored schema must equal the canonical one in fediweb-realm-sdk when the sibling
// checkout is there (the fediweb-dev layout). Skipped in a lone checkout.
func TestVendoredCopyMatchesSDK(t *testing.T) {
	canonical := os.Getenv("FEDIWEB_EVENTS_SCHEMA")
	if canonical == "" {
		canonical = filepath.Join("..", "..", "fediweb-realm-sdk", "events.schema.json")
	}
	b, err := os.ReadFile(canonical)
	if os.IsNotExist(err) {
		t.Skipf("no canonical schema at %s", canonical)
	}
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b, eventschema.Schema) {
		t.Fatalf("as2/eventschema/events.schema.json differs from %s; run `make schema-sync` in fediweb-dev", canonical)
	}
}
