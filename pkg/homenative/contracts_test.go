package homenative

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/edwinzhancn/lumen-sdk/contracts"
)

// Each result type decodes every field of its contract's response schema, so
// a field that a node sends is never dropped or renamed on the way in.
func TestResultTypesCoverTheContractSchemas(t *testing.T) {
	results := map[string]reflect.Type{
		ContractEmbedText:     reflect.TypeFor[Embedding](),
		ContractEmbedImage:    reflect.TypeFor[Embedding](),
		ContractClassifyImage: reflect.TypeFor[Classification](),
		ContractFaceRecognize: reflect.TypeFor[Faces](),
		ContractOCR:           reflect.TypeFor[TextRegions](),
	}
	all, err := contracts.All()
	if err != nil {
		t.Fatal(err)
	}
	for _, contract := range all {
		result, ok := results[contract.ID]
		if !ok {
			t.Errorf("%s has a contract file but no result type", contract.ID)
			continue
		}
		delete(results, contract.ID)
		var schema map[string]any
		if err := json.Unmarshal(contract.Response.Schema, &schema); err != nil {
			t.Fatal(err)
		}
		for _, problem := range coverage(schema, result, contract.ID) {
			t.Error(problem)
		}
	}
	for id := range results {
		t.Errorf("%s has a result type but no contract file", id)
	}
}

// coverage lists the ways in which Go type typ fails to decode every value
// that schema allows.
func coverage(schema map[string]any, typ reflect.Type, path string) []string {
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	fail := func(format string) []string { return []string{path + ": " + format + ", Go has " + typ.String()} }
	switch schema["type"] {
	case "object":
		if properties, ok := schema["properties"].(map[string]any); ok {
			if typ.Kind() != reflect.Struct {
				return fail("schema has an object")
			}
			fields := map[string]reflect.Type{}
			for index := range typ.NumField() {
				field := typ.Field(index)
				name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
				if name == "" {
					name = field.Name
				}
				if name != "-" {
					fields[name] = field.Type
				}
			}
			var problems []string
			for name, property := range properties {
				field, ok := fields[name]
				if !ok {
					problems = append(problems, path+": "+typ.String()+" has no field for "+name)
					continue
				}
				problems = append(problems, coverage(property.(map[string]any), field, path+"."+name)...)
			}
			return problems
		}
		values, ok := schema["additionalProperties"].(map[string]any)
		if !ok {
			return []string{path + ": object schema without properties or additionalProperties"}
		}
		if typ.Kind() != reflect.Map || typ.Key().Kind() != reflect.String {
			return fail("schema has a map")
		}
		return coverage(values, typ.Elem(), path+"[]")
	case "array":
		switch typ.Kind() {
		case reflect.Slice:
		case reflect.Array:
			if schema["maxItems"] != float64(typ.Len()) || schema["minItems"] != float64(typ.Len()) {
				return fail("schema allows arrays of another length")
			}
		default:
			return fail("schema has an array")
		}
		return coverage(schema["items"].(map[string]any), typ.Elem(), path+"[]")
	case "number":
		if typ.Kind() != reflect.Float32 && typ.Kind() != reflect.Float64 {
			return fail("schema has a number")
		}
	case "integer":
		if !typ.ConvertibleTo(reflect.TypeFor[float64]()) || typ.Kind() == reflect.String {
			return fail("schema has an integer")
		}
	case "string":
		if typ.Kind() != reflect.String {
			return fail("schema has a string")
		}
	case "boolean":
		if typ.Kind() != reflect.Bool {
			return fail("schema has a boolean")
		}
	default:
		return []string{path + ": unsupported schema type"}
	}
	return nil
}

func TestCoverageFindsDrift(t *testing.T) {
	var schema map[string]any
	if err := json.Unmarshal([]byte(`{"type": "object", "properties": {
		"regions": {"type": "array", "items": {"type": "object", "properties": {
			"polygon": {"type": "array", "items": {"type": "array", "minItems": 2, "maxItems": 2, "items": {"type": "number"}}}
		}}}
	}}`), &schema); err != nil {
		t.Fatal(err)
	}
	type renamed struct {
		Regions []struct {
			Points [][2]float32 `json:"points"`
		} `json:"regions"`
	}
	type narrowed struct {
		Regions []struct {
			Polygon [][3]float32 `json:"polygon"`
		} `json:"regions"`
	}
	for _, typ := range []reflect.Type{reflect.TypeFor[renamed](), reflect.TypeFor[narrowed]()} {
		if len(coverage(schema, typ, "test")) == 0 {
			t.Errorf("%s was accepted", typ)
		}
	}
	if problems := coverage(schema, reflect.TypeFor[TextRegions](), "test"); len(problems) != 0 {
		t.Error(problems)
	}
}
