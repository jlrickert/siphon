package mcp

import (
	"fmt"
	"reflect"
	"slices"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/jlrickert/siphon/ops"
)

// typeSchemas are the types whose JSON is not what their Go kind says.
var typeSchemas = map[reflect.Type]*jsonschema.Schema{
	// A Duration is written as Go writes one: "1.25s".
	reflect.TypeFor[ops.Duration](): {Type: "string"},
}

// inputSchema is the schema of a tool's input In, derived from it (the
// descriptions are the fields' jsonschema tags, as for the flags), less
// the keys excluded. The schema allows no other key, so an excluded one
// is refused before the tool runs.
func inputSchema[In any](excluded map[string]string) *jsonschema.Schema {
	s, err := jsonschema.For[In](&jsonschema.ForOptions{TypeSchemas: typeSchemas})
	if err != nil {
		panic(fmt.Sprintf("mcp: the schema of %s: %v", reflect.TypeFor[In](), err))
	}
	for key := range excluded {
		if _, ok := s.Properties[key]; !ok {
			panic(fmt.Sprintf("mcp: %s has no key %s to exclude", reflect.TypeFor[In](), key))
		}
		delete(s.Properties, key)
		s.Required = slices.DeleteFunc(s.Required, func(k string) bool { return k == key })
		s.PropertyOrder = slices.DeleteFunc(s.PropertyOrder, func(k string) bool { return k == key })
	}
	if s.Properties == nil {
		// An input with no keys is still an object, and takes none.
		s.Properties = map[string]*jsonschema.Schema{}
	}
	return s
}

// outputSchema is the schema of a tool's result Out.
func outputSchema[Out any]() *jsonschema.Schema {
	s, err := jsonschema.For[Out](&jsonschema.ForOptions{TypeSchemas: typeSchemas})
	if err != nil {
		panic(fmt.Sprintf("mcp: the schema of %s: %v", reflect.TypeFor[Out](), err))
	}
	return s
}
