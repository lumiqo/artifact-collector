package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
)

const maxLineBytes = 16 * 1024 * 1024

type diagnostic struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
	Path    string `json:"path,omitempty"`
	Line    int    `json:"line,omitempty"`
}

type problems struct {
	Errors     []diagnostic `json:"errors"`
	ErrorCount int          `json:"error_count"`
}

func (p *problems) add(r *report, err diagnostic) {
	p.ErrorCount++
	r.ErrorCount++
	if r.ErrorCount <= r.limit {
		p.Errors = append(p.Errors, err)
	}
}

type fileResult struct {
	Path        string `json:"path"`
	Type        string `json:"type"`
	Format      string `json:"format"`
	Size        *int64 `json:"size_bytes"`
	Valid       bool   `json:"valid"`
	*LineCounts `json:",omitempty"`
	problems
}

type LineCounts struct {
	Parsed    int `json:"parsed_lines"`
	Validated int `json:"validated_lines"`
	Failed    int `json:"failed_lines"`
}

type typeResult struct {
	Type           string `json:"type"`
	Count          int    `json:"count"`
	ValidFiles     int    `json:"valid_files"`
	InvalidFiles   int    `json:"invalid_files"`
	Min            int    `json:"min_count"`
	Max            *int   `json:"max_count"`
	CountViolation string `json:"count_violation,omitempty"`
}

type report struct {
	Valid          bool         `json:"valid"`
	Name           string       `json:"name"`
	DefinitionHash string       `json:"definition_sha256"`
	Types          []typeResult `json:"types"`
	Files          []fileResult `json:"files"`
	Ignored        int          `json:"ignored_files"`
	ErrorCount     int          `json:"error_count"`
	Errors         []diagnostic `json:"errors"`
	OmittedErrors  int          `json:"omitted_errors"`
	limit          int
	ioFailed       bool
}

type candidate struct {
	name  string
	index int
	err   error
}

func scan(directory string, def definition, limit int) report {
	r := report{
		Name: def.name, DefinitionHash: def.hash, limit: limit,
		Types: make([]typeResult, len(def.types)), Files: []fileResult{}, Errors: []diagnostic{},
	}
	for i, kind := range def.types {
		r.Types[i] = typeResult{Type: kind.name, Min: kind.min, Max: kind.max}
	}
	treeProblems := problems{Errors: []diagnostic{}}
	recordIO := func(name string, err error) {
		treeProblems.add(&r, diagnostic{Kind: "io", Path: name, Message: err.Error()})
		r.ioFailed = true
	}
	directory = filepath.Clean(directory)
	root, err := openDirectory(directory)
	if err != nil {
		recordIO(".", err)
	} else {
		r.scanTree(root, def, recordIO)
		if err := root.Close(); err != nil {
			recordIO(".", err)
		}

		for i := range r.Types {
			t := &r.Types[i]
			switch {
			case t.Count < t.Min:
				t.CountViolation = fmt.Sprintf("found %d files, minimum is %d", t.Count, t.Min)
			case t.Max != nil && t.Count > *t.Max:
				t.CountViolation = fmt.Sprintf("found %d files, maximum is %d", t.Count, *t.Max)
			}
			if t.CountViolation != "" {
				treeProblems.add(&r, diagnostic{Kind: "count", Message: fmt.Sprintf("%s: %s", t.Type, t.CountViolation)})
			}
		}
	}
	r.Errors = treeProblems.Errors
	r.Valid = r.ErrorCount == 0
	r.OmittedErrors = max(0, r.ErrorCount-limit)
	return r
}

func openDirectory(name string) (*os.Root, error) {
	info, err := os.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%q is not a directory", name)
	}
	root, err := os.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	actual, err := root.Stat(".")
	if err != nil || !os.SameFile(info, actual) {
		root.Close()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("scan directory changed while opening")
	}
	return root, nil
}

func (r *report) scanTree(root *os.Root, def definition, recordIO func(string, error)) {
	var items []candidate
	err := fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			items = append(items, candidate{name: name, index: -1, err: err})
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		index := matchType(entry.Name(), def.types)
		if index < 0 {
			r.Ignored++
		} else {
			items = append(items, candidate{name: name, index: index})
		}
		return nil
	})
	if err != nil {
		recordIO(".", err)
	}
	slices.SortStableFunc(items, func(a, b candidate) int {
		return strings.Compare(a.name, b.name)
	})

	for _, item := range items {
		if item.err != nil {
			recordIO(item.name, item.err)
			continue
		}
		kind := def.types[item.index]
		f := fileResult{
			Path: item.name, Type: kind.name, Format: fileFormat(path.Base(item.name)),
			problems: problems{Errors: []diagnostic{}},
		}
		if kind.schema != nil && (f.Format == "jsonl" || f.Format == "ndjson") {
			f.LineCounts = &LineCounts{}
		}
		if err := r.inspect(root, &f, kind.schema); err != nil {
			f.add(r, diagnostic{Kind: "io", Message: err.Error()})
			r.ioFailed = true
		}
		f.Valid = f.ErrorCount == 0
		t := &r.Types[item.index]
		t.Count++
		if f.Valid {
			t.ValidFiles++
		} else {
			t.InvalidFiles++
		}
		r.Files = append(r.Files, f)
	}
}

func matchType(name string, kinds []artifactType) int {
	for i, kind := range kinds {
		for _, suffix := range kind.suffixes {
			if strings.HasSuffix(name, suffix) {
				return i
			}
		}
	}
	return -1
}

func (r *report) inspect(root *os.Root, result *fileResult, schema *jsonschema.Schema) (err error) {
	info, err := root.Lstat(result.Path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("file changed during scan")
	}
	size := info.Size()
	result.Size = &size
	if schema == nil {
		return nil
	}
	file, err := root.Open(result.Path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	actual, err := file.Stat()
	if err != nil {
		return err
	}
	if !actual.Mode().IsRegular() || !os.SameFile(info, actual) {
		return fmt.Errorf("file changed while opening")
	}
	if result.LineCounts != nil {
		return r.validateLines(result, file, schema)
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return err
	}
	var value any
	if result.Format == "json" {
		value, err = readJSON(data)
	} else {
		value, err = readYAML(bytes.NewReader(data))
	}
	r.validate(result, schema, value, err, 0)
	return nil
}

func readJSON(data []byte) (any, error) {
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("invalid UTF-8")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("expected exactly one JSON value")
	}
	return value, nil
}

func (r *report) validate(result *fileResult, schema *jsonschema.Schema, value any, parseErr error, line int) bool {
	if parseErr != nil {
		result.add(r, diagnostic{Kind: "parse", Line: line, Message: parseErr.Error()})
		return false
	}
	if err := schema.Validate(value); err != nil {
		detail := diagnostic{Kind: "schema", Line: line}
		if r.ErrorCount < r.limit {
			detail.Message = schemaMessage(err)
		}
		result.add(r, detail)
		return false
	}
	return true
}

func schemaMessage(err error) string {
	var validation *jsonschema.ValidationError
	if !errors.As(err, &validation) {
		return err.Error()
	}
	var details []string
	var visit func(*jsonschema.ValidationError)
	visit = func(e *jsonschema.ValidationError) {
		if len(e.Causes) == 0 {
			// The validator collects unexpected keys from a Go map.
			if extra, ok := e.ErrorKind.(*kind.AdditionalProperties); ok {
				slices.Sort(extra.Properties)
			}
			details = append(details, e.Error())
			return
		}
		for _, cause := range e.Causes {
			visit(cause)
		}
	}
	visit(validation)
	slices.Sort(details)
	return strings.Join(details, "\n")
}

func (r *report) validateLines(result *fileResult, file io.Reader, schema *jsonschema.Schema) error {
	reader := bufio.NewReaderSize(file, 64*1024)
	var data []byte
	for line := 1; ; line++ {
		var tooLong bool
		var err error
		data, tooLong, err = readLine(reader, data)
		if err != nil && err != io.EOF {
			return err
		}
		if tooLong {
			result.Failed++
			result.add(r, diagnostic{
				Kind: "limit", Line: line, Message: fmt.Sprintf("line exceeds %d bytes", maxLineBytes),
			})
		} else if len(bytes.Trim(data, " \t\r")) != 0 {
			value, parseErr := readJSON(data)
			if parseErr == nil {
				result.Parsed++
			}
			if r.validate(result, schema, value, parseErr, line) {
				result.Validated++
			} else {
				result.Failed++
			}
		}
		if err == io.EOF {
			return nil
		}
	}
}

// readLine drains an oversized line in fixed-size chunks and keeps its line number.
func readLine(reader *bufio.Reader, reuse []byte) ([]byte, bool, error) {
	line := reuse[:0]
	tooLong := false
	for {
		chunk, err := reader.ReadSlice('\n')
		chunk = bytes.TrimSuffix(chunk, []byte{'\n'})
		if len(chunk) > maxLineBytes-len(line) {
			tooLong = true
		}
		if !tooLong {
			line = append(line, chunk...)
		}
		if err != bufio.ErrBufferFull {
			return line, tooLong, err
		}
	}
}
