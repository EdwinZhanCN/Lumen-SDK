// Package contracts is the machine-readable form of the Home Native contract
// registry in docs/home-native/contracts.md.
//
// Each registered hn contract has one file, <id>.json, in this directory. It
// states the request body kind, the parameters and the response item as JSON
// Schema (draft 2020-12), and the offering attributes that the contract
// defines. Nodes and clients test against these files, and
// pkg/homenative/conformance checks a running node against them, so that no
// implementation drifts from the registry. common.json lists the attributes
// that an offering of any contract may carry. Vendor mirrors such as
// openai.embeddings/1 follow the vendor's API reference and have no file.
package contracts

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

//go:embed hn.*/*.json
var files embed.FS

//go:embed common.json
var commonFile []byte

// Request body kinds.
const (
	// BodyText is UTF-8 text with the content type TextContentType.
	BodyText = "text"
	// BodyImage is one encoded image whose content type is in the offering's
	// accepts, each of which is an image/* type.
	BodyImage = "image"
)

// TextContentType is the content type of a BodyText request.
const TextContentType = "text/plain; charset=utf-8"

// ItemsOne is the response of a contract that answers with exactly one item.
const ItemsOne = "one"

// ErrUnknown reports a contract ID that has no contract file.
var ErrUnknown = errors.New("contracts: unknown contract")

// Contract is one registered contract.
type Contract struct {
	ID      string `json:"id"`
	Summary string `json:"summary"`
	Request struct {
		Body string `json:"body"`
		// Params is the JSON Schema of the params object.
		Params json.RawMessage `json:"params"`
	} `json:"request"`
	// Attributes are the offering attributes the contract defines, by key.
	Attributes map[string]Attribute `json:"attributes"`
	Response   struct {
		Items       string `json:"items"`
		ContentType string `json:"content_type"`
		// Schema is the JSON Schema of each response item.
		Schema json.RawMessage `json:"schema"`
	} `json:"response"`

	params   *jsonschema.Schema
	item     *jsonschema.Schema
	patterns map[string]*regexp.Regexp
}

// Attribute is one offering attribute of a contract.
type Attribute struct {
	Required bool `json:"required"`
	// Pattern, when set, is a regular expression that the whole value matches.
	Pattern string `json:"pattern,omitempty"`
}

var load = sync.OnceValues(func() (map[string]*Contract, error) {
	paths, err := fs.Glob(files, "hn.*/*.json")
	if err != nil {
		return nil, err
	}
	registry := make(map[string]*Contract, len(paths))
	for _, path := range paths {
		contract, err := parse(path)
		if err != nil {
			return nil, fmt.Errorf("contracts: %s: %w", path, err)
		}
		registry[contract.ID] = contract
	}
	return registry, nil
})

func parse(path string) (*Contract, error) {
	raw, err := files.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var contract Contract
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&contract); err != nil {
		return nil, err
	}
	if contract.ID+".json" != path {
		return nil, fmt.Errorf("id %q does not match the file name", contract.ID)
	}
	if contract.Summary == "" {
		return nil, errors.New("summary is empty")
	}
	if body := contract.Request.Body; body != BodyText && body != BodyImage {
		return nil, fmt.Errorf("unknown request body %q", body)
	}
	if contract.Response.Items != ItemsOne {
		return nil, fmt.Errorf("unknown response items %q", contract.Response.Items)
	}
	if contract.Response.ContentType != "application/json" {
		return nil, fmt.Errorf("unsupported response content type %q", contract.Response.ContentType)
	}
	if contract.params, err = compile(contract.ID+"/params", contract.Request.Params); err != nil {
		return nil, fmt.Errorf("params schema: %w", err)
	}
	if contract.item, err = compile(contract.ID+"/response", contract.Response.Schema); err != nil {
		return nil, fmt.Errorf("response schema: %w", err)
	}
	contract.patterns = map[string]*regexp.Regexp{}
	for key, attribute := range contract.Attributes {
		if _, ok := Common[key]; ok {
			return nil, fmt.Errorf("attribute %s is a common attribute", key)
		}
		if attribute.Pattern == "" {
			continue
		}
		pattern, err := regexp.Compile("^(?:" + attribute.Pattern + ")$")
		if err != nil {
			return nil, fmt.Errorf("attribute %s: %w", key, err)
		}
		contract.patterns[key] = pattern
	}
	return &contract, nil
}

func compile(name string, raw json.RawMessage) (*jsonschema.Schema, error) {
	if len(raw) == 0 {
		return nil, errors.New("missing")
	}
	document, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	url := "https://homenative.invalid/contracts/" + name + ".json"
	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft2020)
	if err := compiler.AddResource(url, document); err != nil {
		return nil, err
	}
	return compiler.Compile(url)
}

// All returns every registered contract, ordered by ID.
func All() ([]*Contract, error) {
	registry, err := load()
	if err != nil {
		return nil, err
	}
	all := make([]*Contract, 0, len(registry))
	for _, contract := range registry {
		all = append(all, contract)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].ID < all[j].ID })
	return all, nil
}

// Lookup returns the contract with the given ID, or an error wrapping
// ErrUnknown.
func Lookup(id string) (*Contract, error) {
	registry, err := load()
	if err != nil {
		return nil, err
	}
	contract, ok := registry[id]
	if !ok {
		return nil, fmt.Errorf("%w %q", ErrUnknown, id)
	}
	return contract, nil
}

// ValidateParams checks a request's params string, where empty means {}.
func (c *Contract) ValidateParams(params string) error {
	if strings.TrimSpace(params) == "" {
		params = "{}"
	}
	return validate(c.params, []byte(params))
}

// ValidateItem checks one response item.
func (c *Contract) ValidateItem(item []byte) error {
	return validate(c.item, item)
}

// Common holds the attributes that an offering of any contract may carry,
// from common.json. The protocol describes them in
// docs/home-native/protocol.md, and no contract file redefines them.
var Common, commonPatterns = loadCommon()

func loadCommon() (map[string]Attribute, map[string]*regexp.Regexp) {
	var file struct {
		Summary    string               `json:"summary"`
		Attributes map[string]Attribute `json:"attributes"`
	}
	decoder := json.NewDecoder(bytes.NewReader(commonFile))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&file); err != nil {
		panic(fmt.Sprintf("contracts: common.json: %v", err))
	}
	patterns := make(map[string]*regexp.Regexp, len(file.Attributes))
	for key, attribute := range file.Attributes {
		if attribute.Required {
			panic(fmt.Sprintf("contracts: common.json: %s cannot be required", key))
		}
		if attribute.Pattern != "" {
			patterns[key] = regexp.MustCompile("^(?:" + attribute.Pattern + ")$")
		}
	}
	return file.Attributes, patterns
}

// ValidateAttributes checks an offering's attributes: each required one is
// present and not empty, each value matches its pattern, and every key is
// one that the contract or the protocol's [Common] set defines.
func (c *Contract) ValidateAttributes(attributes map[string]string) error {
	var problems []string
	for _, key := range sortedKeys(attributes) {
		if pattern := commonPatterns[key]; pattern != nil && !pattern.MatchString(attributes[key]) {
			problems = append(problems, fmt.Sprintf("attribute %s=%q does not match %s", key, attributes[key], pattern))
		}
	}
	for _, key := range sortedKeys(c.Attributes) {
		value, ok := attributes[key]
		if c.Attributes[key].Required && (!ok || value == "") {
			problems = append(problems, fmt.Sprintf("required attribute %s is missing", key))
			continue
		}
		if pattern := c.patterns[key]; ok && pattern != nil && !pattern.MatchString(value) {
			problems = append(problems, fmt.Sprintf("attribute %s=%q does not match %s", key, value, pattern))
		}
	}
	for _, key := range sortedKeys(attributes) {
		_, defined := c.Attributes[key]
		if _, common := Common[key]; !defined && !common {
			problems = append(problems, fmt.Sprintf("attribute %s is not defined by %s", key, c.ID))
		}
	}
	if len(problems) != 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

func validate(schema *jsonschema.Schema, raw []byte) error {
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("not JSON: %w", err)
	}
	return schema.Validate(value)
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
