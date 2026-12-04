// Package eventschema validates realm JSON against the shared fediweb event schema.
//
// events.schema.json here is a vendored copy. The canonical file is
// fediweb-realm-sdk/events.schema.json; refresh this copy with `make schema-sync` in
// fediweb-dev. TestVendoredCopyMatchesSDK fails when the two drift.
package eventschema

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

//go:embed events.schema.json
var Schema []byte

// ID is the schema's $id; definitions are addressed as ID + "#/$defs/<Name>".
const ID = "https://schema.fediweb.invalid/events.schema.json"

var (
	mu       sync.Mutex
	compiler *jsonschema.Compiler
	compiled = map[string]*jsonschema.Schema{}
)

func def(name string) (*jsonschema.Schema, error) {
	mu.Lock()
	defer mu.Unlock()
	if s, ok := compiled[name]; ok {
		return s, nil
	}
	if compiler == nil {
		doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(Schema))
		if err != nil {
			return nil, err
		}
		c := jsonschema.NewCompiler()
		c.AssertFormat()
		if err := c.AddResource(ID, doc); err != nil {
			return nil, err
		}
		compiler = c
	}
	s, err := compiler.Compile(ID + "#/$defs/" + name)
	if err != nil {
		return nil, err
	}
	compiled[name] = s
	return s, nil
}

// Validate checks v against the named definition, e.g. "RealmActivity" or "ClientEvent".
// v may be raw JSON ([]byte, json.RawMessage) or any value that marshals to JSON.
func Validate(name string, v any) error {
	s, err := def(name)
	if err != nil {
		return fmt.Errorf("schema %s: %w", name, err)
	}
	var raw []byte
	switch t := v.(type) {
	case []byte:
		raw = t
	case json.RawMessage:
		raw = t
	default:
		if raw, err = json.Marshal(v); err != nil {
			return err
		}
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	return s.Validate(inst)
}
