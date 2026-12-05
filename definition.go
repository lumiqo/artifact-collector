package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v3"
)

type definition struct {
	name  string
	hash  string
	types []artifactType
}

type artifactType struct {
	name     string
	suffixes []string
	min      int
	max      *int
	schema   *jsonschema.Schema
}

func loadDefinition(filename string) (definition, error) {
	var def definition
	data, err := os.ReadFile(filename)
	if err != nil {
		return def, err
	}
	def.hash = fmt.Sprintf("%x", sha256.Sum256(data))
	value, err := readYAML(bytes.NewReader(data))
	if err != nil {
		return def, err
	}
	obj, err := fields(value, "version", "name", "description", "artifacts")
	if err != nil {
		return def, err
	}
	if obj["version"] != json.Number("1") {
		return def, fmt.Errorf("version must be 1")
	}
	def.name, _ = obj["name"].(string)
	if strings.TrimSpace(def.name) == "" {
		return def, fmt.Errorf("name must be a non-empty string")
	}
	if description, exists := obj["description"]; exists {
		if _, ok := description.(string); !ok {
			return def, fmt.Errorf("description must be a string")
		}
	}
	artifacts, ok := obj["artifacts"].(map[string]any)
	if !ok {
		return def, fmt.Errorf("artifacts must be a mapping")
	}
	for _, name := range sortedKeys(artifacts) {
		kind, err := parseType(name, artifacts[name])
		if err != nil {
			return def, fmt.Errorf("artifact type %q: %w", name, err)
		}
		for _, previous := range def.types {
			for _, suffix := range kind.suffixes {
				for _, other := range previous.suffixes {
					if strings.HasSuffix(suffix, other) || strings.HasSuffix(other, suffix) {
						return def, fmt.Errorf("ambiguous suffixes %q (%s) and %q (%s)", suffix, name, other, previous.name)
					}
				}
			}
		}
		def.types = append(def.types, kind)
	}
	return def, nil
}

func parseType(name string, value any) (artifactType, error) {
	kind := artifactType{name: name}
	if strings.TrimSpace(name) == "" {
		return kind, fmt.Errorf("name must be non-empty")
	}
	obj, err := fields(value, "suffixes", "min_count", "max_count", "schema")
	if err != nil {
		return kind, err
	}
	suffixes, ok := obj["suffixes"].([]any)
	if !ok || len(suffixes) == 0 {
		return kind, fmt.Errorf("suffixes must be a non-empty list")
	}
	schema, hasSchema := obj["schema"]
	for _, entry := range suffixes {
		suffix, ok := entry.(string)
		if !ok || strings.TrimSpace(suffix) == "" || strings.ContainsAny(suffix, "/\\\x00") {
			return kind, fmt.Errorf("suffixes must be non-empty filename endings")
		}
		if hasSchema && !slices.Contains([]string{"json", "jsonl", "ndjson", "yaml", "yml"}, fileFormat(suffix)) {
			// A schema requires a suffix that identifies the entire extension.
			return kind, fmt.Errorf("schema is unsupported for suffix %q", suffix)
		}
		kind.suffixes = append(kind.suffixes, suffix)
	}
	if _, exists := obj["min_count"]; exists {
		kind.min, err = count(obj["min_count"])
		if err != nil {
			return kind, fmt.Errorf("min_count: %w", err)
		}
	}
	if _, exists := obj["max_count"]; exists {
		maximum, err := count(obj["max_count"])
		if err != nil {
			return kind, fmt.Errorf("max_count: %w", err)
		}
		if maximum < kind.min {
			return kind, fmt.Errorf("max_count is less than min_count")
		}
		kind.max = &maximum
	}
	if hasSchema {
		kind.schema, err = compileSchema(schema)
	}
	return kind, err
}

func count(value any) (int, error) {
	number, ok := value.(json.Number)
	n, err := strconv.Atoi(string(number))
	if !ok || err != nil || n < 0 {
		return 0, fmt.Errorf("expected a non-negative integer")
	}
	return n, nil
}

type offlineLoader struct{}

func (offlineLoader) Load(url string) (any, error) {
	return nil, fmt.Errorf("external schema loading is disabled (%s)", url)
}

func compileSchema(value any) (*jsonschema.Schema, error) {
	switch schema := value.(type) {
	case bool:
	case map[string]any:
		if dialect, exists := schema["$schema"]; exists &&
			dialect != "https://json-schema.org/draft/2020-12/schema" &&
			dialect != "https://json-schema.org/draft/2020-12/schema#" {
			return nil, fmt.Errorf("schema dialect must be Draft 2020-12")
		}
	default:
		return nil, fmt.Errorf("schema must be an object or boolean")
	}
	const location = "https://artifact-collector.invalid/schema"
	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft2020)
	compiler.UseLoader(offlineLoader{})
	if err := compiler.AddResource(location, value); err != nil {
		return nil, err
	}
	return compiler.Compile(location)
}

func fields(value any, allowed ...string) (map[string]any, error) {
	obj, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("expected a mapping")
	}
	for _, key := range sortedKeys(obj) {
		if !slices.Contains(allowed, key) {
			return nil, fmt.Errorf("unknown field %q", key)
		}
	}
	return obj, nil
}

func sortedKeys[V any](obj map[string]V) []string {
	keys := make([]string, 0, len(obj))
	for key := range obj {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func fileFormat(name string) string {
	ext := strings.ToLower(strings.TrimPrefix(path.Ext(name), "."))
	if ext == "" {
		return "unknown"
	}
	return ext
}

func readYAML(reader io.Reader) (any, error) {
	decoder := yaml.NewDecoder(reader)
	var document yaml.Node
	if err := decoder.Decode(&document); err != nil {
		return nil, err
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); err != io.EOF {
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("expected a single YAML document")
	}
	converter := yamlConverter{active: make(map[*yaml.Node]bool), remaining: 1_000_000}
	return converter.convert(document.Content[0], 0)
}

type yamlConverter struct {
	active    map[*yaml.Node]bool
	remaining int
}

func (c *yamlConverter) convert(node *yaml.Node, depth int) (any, error) {
	c.remaining--
	if c.remaining < 0 || depth > 512 {
		return nil, fmt.Errorf("YAML exceeds 1,000,000 expanded nodes or 512 levels")
	}
	switch node.Kind {
	case yaml.AliasNode:
		if c.active[node.Alias] {
			return nil, fmt.Errorf("cyclic YAML alias at line %d", node.Line)
		}
		c.active[node.Alias] = true
		value, err := c.convert(node.Alias, depth+1)
		delete(c.active, node.Alias)
		return value, err
	case yaml.MappingNode:
		if node.ShortTag() == "!!map" {
			return c.mapping(node, depth)
		}
	case yaml.SequenceNode:
		if node.ShortTag() == "!!seq" {
			list := make([]any, 0, len(node.Content))
			for _, child := range node.Content {
				value, err := c.convert(child, depth+1)
				if err != nil {
					return nil, err
				}
				list = append(list, value)
			}
			return list, nil
		}
	case yaml.ScalarNode:
		return yamlScalar(node)
	}
	return nil, fmt.Errorf("unsupported YAML tag %s at line %d", node.ShortTag(), node.Line)
}

func (c *yamlConverter) mapping(node *yaml.Node, depth int) (any, error) {
	obj := make(map[string]any, len(node.Content)/2)
	for i := 0; i < len(node.Content); i += 2 {
		key := node.Content[i]
		if key.Kind != yaml.ScalarNode || key.ShortTag() != "!!str" {
			return nil, fmt.Errorf("expected a string mapping key at line %d", key.Line)
		}
		if _, exists := obj[key.Value]; exists {
			return nil, fmt.Errorf("duplicate key %q at line %d", key.Value, key.Line)
		}
		value, err := c.convert(node.Content[i+1], depth+1)
		if err != nil {
			return nil, err
		}
		obj[key.Value] = value
	}
	return obj, nil
}

func yamlScalar(node *yaml.Node) (any, error) {
	switch node.ShortTag() {
	case "!!str":
		return node.Value, nil
	case "!!null":
		var value any
		return nil, node.Decode(&value)
	case "!!bool":
		var value bool
		err := node.Decode(&value)
		return value, err
	case "!!int":
		// YAML supports integer bases and separators outside JSON's syntax.
		if n, ok := new(big.Int).SetString(strings.ReplaceAll(node.Value, "_", ""), 0); ok {
			return json.Number(n.String()), nil
		}
	case "!!float":
		if n, ok := yamlDecimal(node.Value); ok {
			return n, nil
		}
	}
	return nil, fmt.Errorf("unsupported YAML scalar %s at line %d", node.ShortTag(), node.Line)
}

// yamlDecimal converts YAML decimal spelling to JSON spelling without rounding.
func yamlDecimal(value string) (json.Number, bool) {
	value = strings.ReplaceAll(value, "_", "")
	sign := ""
	if strings.HasPrefix(value, "-") {
		sign, value = "-", value[1:]
	} else {
		value = strings.TrimPrefix(value, "+")
	}
	exponent := ""
	if i := strings.IndexAny(value, "eE"); i >= 0 {
		value, exponent = value[:i], value[i:]
	}
	integer, fraction, dot := strings.Cut(value, ".")
	if integer == "" && fraction == "" {
		return "", false
	}
	integer = strings.TrimLeft(integer, "0")
	if integer == "" {
		integer = "0"
	}
	if dot {
		if fraction == "" {
			fraction = "0"
		}
		integer += "." + fraction
	}
	number := sign + integer + exponent
	return json.Number(number), json.Valid([]byte(number))
}
