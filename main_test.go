package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

const exampleDefinition = `version: 1
name: test artifacts
artifacts:
  record:
    suffixes: [.record.json, .json, .record.yaml, .record.jsonl, .record.ndjson]
    min_count: 1
    schema:
      type: object
      required: [name]
      properties:
        name: {$ref: "#/$defs/name"}
      $defs:
        name: {type: string}
  opaque:
    suffixes: [.blob, .raw]
    min_count: 2
    max_count: 2
`

func writeFixture(t *testing.T, root, name, data string) string {
	t.Helper()
	filename := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(filename), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, []byte(data), 0644); err != nil {
		t.Fatal(err)
	}
	return filename
}

func invoke(args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	exit := run(args, &stdout, &stderr)
	return exit, stdout.String(), stderr.String()
}

func scanJSON(t *testing.T, expected int, dir, def string, options ...string) (report, string) {
	t.Helper()
	exit, stdout, stderr := invoke(append([]string{"scan", dir, "-d", def, "--json"}, options...)...)
	if exit != expected {
		t.Fatalf("exit %d, want %d\nstdout: %s\nstderr: %s", exit, expected, stdout, stderr)
	}
	if expected != 2 && stderr != "" {
		t.Fatalf("unexpected stderr: %s", stderr)
	}
	var result report
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("stdout %q: %v", stdout, err)
	}
	return result, stdout
}

func TestScanSuccess(t *testing.T) {
	root := t.TempDir()
	def := writeFixture(t, t.TempDir(), "def.yaml", exampleDefinition)
	inputs := map[string]string{
		"a/nested.record.json": `{"name":"A","additional":true}`,
		"a-.record.yaml":       "name: Bee\nvalue: [1, true, null]\n",
		"empty.record.ndjson":  "",
		"data.record.jsonl":    "{\"name\":\"A\"}\r\n \t\r\n{\"name\":\"B\"}",
		"b.blob":               "\x00\xff\xfe",
		"z.raw":                "\x00\xf0\x9f",
		"ignored.txt":          "unmatched",
	}
	for name, data := range inputs {
		writeFixture(t, root, name, data)
	}
	if err := os.Symlink(filepath.Join(root, "b.blob"), filepath.Join(root, "link.blob")); err != nil {
		t.Fatal(err)
	}
	external := t.TempDir()
	writeFixture(t, external, "extra.blob", "outside")
	if err := os.Symlink(external, filepath.Join(root, "linked-dir")); err != nil {
		t.Fatal(err)
	}
	r, initial := scanJSON(t, 0, root, def)
	if !r.Valid || r.Ignored != 1 || r.DefinitionHash != fmt.Sprintf("%x", sha256.Sum256([]byte(exampleDefinition))) ||
		len(r.Types) != 2 || r.Types[0].Count != 2 || r.Types[1].Count != 4 {
		t.Fatalf("bad summary: %+v", r)
	}
	var paths []string
	for _, f := range r.Files {
		paths = append(paths, f.Path)
		if !f.Valid || f.ErrorCount != 0 || f.Size == nil || *f.Size != int64(len(inputs[f.Path])) {
			t.Fatalf("bad file result: %+v", f)
		}
		switch f.Path {
		case "data.record.jsonl":
			if f.LineCounts == nil || *f.LineCounts != (LineCounts{Parsed: 2, Validated: 2}) {
				t.Fatalf("line counts: %+v", f.LineCounts)
			}
		case "empty.record.ndjson":
			if f.LineCounts == nil || *f.LineCounts != (LineCounts{}) {
				t.Fatalf("empty file counts: %+v", f.LineCounts)
			}
		}
	}
	want := []string{"a-.record.yaml", "a/nested.record.json", "b.blob", "data.record.jsonl", "empty.record.ndjson", "z.raw"}
	if !reflect.DeepEqual(paths, want) {
		t.Fatalf("paths: got %v, want %v", paths, want)
	}

	_, repeat := scanJSON(t, 0, root, def)
	if repeat != initial {
		t.Fatal("manifest changed across scans")
	}
	for name, data := range inputs {
		actual, err := os.ReadFile(filepath.Join(root, name))
		if err != nil || string(actual) != data {
			t.Fatalf("%s changed: %v", name, err)
		}
	}
	actualDefinition, err := os.ReadFile(def)
	if err != nil || string(actualDefinition) != exampleDefinition {
		t.Fatalf("definition changed: %v", err)
	}
	directory, err := os.ReadDir(root)
	if err != nil || len(directory) != 9 {
		t.Fatalf("scan directory changed: %v %v", directory, err)
	}
	exit, detailed, _ := invoke("scan", "--verbose", root, "--definition", def)
	if exit != 0 || !strings.Contains(detailed, `OK "data.record.jsonl" (record), 2 parsed, 2 validated, 0 failed lines`) {
		t.Fatalf("verbose output, exit %d: %s", exit, detailed)
	}
	exit, normal, _ := invoke("scan", root, "--definition="+def)
	if exit != 0 || strings.Contains(normal, "data.record.jsonl") || !strings.Contains(normal, "PASS") {
		t.Fatalf("normal output, exit %d: %s", exit, normal)
	}
}

func TestInvalidArtifacts(t *testing.T) {
	root := t.TempDir()
	def := writeFixture(t, t.TempDir(), "def.yaml", exampleDefinition)
	writeFixture(t, root, "a.record.jsonl", "{\"name\":\"A\"}\nnope\n\t\n{\"name\":4}\n{\"name\":\"B\"}\n")
	writeFixture(t, root, "b.record.json", `{"name":}`)
	writeFixture(t, root, "c.record.yaml", "name: [\n")
	writeFixture(t, root, "d.record.yaml", "name: first\n---\nname: second\n")
	writeFixture(t, root, "e.record.yaml", "name: first\nname: second\n")
	writeFixture(t, root, "f.record.yaml", "1: value\n")
	r, _ := scanJSON(t, 1, root, def, "--max-errors", "2")
	if r.Valid || r.ErrorCount != 8 || r.OmittedErrors != 6 || len(r.Files) != 6 ||
		r.Types[0].CountViolation == "" || r.Types[1].InvalidFiles != 6 {
		t.Fatalf("bad summary: %+v", r)
	}
	f := r.Files[0]
	if f.ErrorCount != 2 || f.Parsed != 3 || f.Validated != 2 || f.Failed != 2 ||
		len(f.Errors) != 2 || f.Errors[0].Line != 2 || f.Errors[0].Kind != "parse" ||
		f.Errors[1].Line != 4 || f.Errors[1].Kind != "schema" {
		t.Fatalf("bad line counts or diagnostics: %+v %+v", f, f.LineCounts)
	}
	for _, f := range r.Files[1:] {
		if f.Valid || f.ErrorCount != 1 || len(f.Errors) != 0 {
			t.Fatalf("bad file result: %+v", f)
		}
	}
	if len(r.Errors) != 0 {
		t.Fatalf("global limit exceeded: %v", r.Errors)
	}
}

func TestOversizedLineContinues(t *testing.T) {
	root := t.TempDir()
	def := writeFixture(t, t.TempDir(), "def.yaml", exampleDefinition)
	writeFixture(t, root, "large.record.jsonl", "{\"name\":\""+strings.Repeat("x", 100*1024)+"\"}\n"+
		strings.Repeat(" ", maxLineBytes+1)+"\n{\"name\":\"last\"}")
	r, _ := scanJSON(t, 1, root, def, "--max-errors=1")
	f := r.Files[0]
	if f.Parsed != 2 || f.Validated != 2 || f.Failed != 1 || len(f.Errors) != 1 ||
		f.Errors[0].Line != 2 || f.Errors[0].Kind != "limit" {
		t.Fatalf("oversize handling: %+v %+v", f, f.LineCounts)
	}
}

func TestCountMaximumAndAdditionalProperties(t *testing.T) {
	root := t.TempDir()
	def := writeFixture(t, t.TempDir(), "def.yaml", `version: 1
name: maximum
artifacts:
  record:
    suffixes: [.json]
    max_count: 0
    schema:
      additionalProperties: false
`)
	writeFixture(t, root, "bad.json", `{"z":1,"a":2,"y":3,"b":4}`)
	r, baseline := scanJSON(t, 1, root, def)
	if r.ErrorCount != 2 || len(r.Errors) != 1 || r.Errors[0].Kind != "count" ||
		r.Types[0].CountViolation == "" || r.Files[0].Errors[0].Kind != "schema" {
		t.Fatalf("wrong diagnostics: %+v", r)
	}
	for i := 0; i < 20; i++ {
		_, actual := scanJSON(t, 1, root, def)
		if actual != baseline {
			t.Fatalf("manifest is nondeterministic:\n%s\n%s", baseline, actual)
		}
	}
}

func TestDefinitionErrors(t *testing.T) {
	const header = "version: 1\nname: tests\n"
	tests := map[string]string{
		"unsupported version":     strings.Replace(header, "1", "2", 1) + "artifacts: {}\n",
		"unknown field":           header + "artifacts: {}\nraw_dir: raw\n",
		"unknown type field":      header + "artifacts: {t: {suffixes: [.json], extra: true}}\n",
		"duplicate fields":        header + "name: duplicate\nartifacts: {}\n",
		"duplicate nested fields": header + "artifacts: {t: {suffixes: [.json], schema: {type: string, type: object}}}\n",
		"suffixed ambiguity":      header + "artifacts: {a: {suffixes: [.result.json]}, b: {suffixes: [.json]}}\n",
		"exact ambiguity":         header + "artifacts: {a: {suffixes: [.json]}, b: {suffixes: [.json]}}\n",
		"empty suffix":            header + "artifacts: {t: {suffixes: ['']}}\n",
		"empty suffix list":       header + "artifacts: {t: {suffixes: []}}\n",
		"negative count":          header + "artifacts: {t: {suffixes: [.bin], min_count: -1}}\n",
		"inconsistent counts":     header + "artifacts: {t: {suffixes: [.bin], min_count: 2, max_count: 1}}\n",
		"unsupported format":      header + "artifacts: {t: {suffixes: [.csv], schema: true}}\n",
		"invalid schema":          header + "artifacts: {t: {suffixes: [.json], schema: {type: nonexistent}}}\n",
		"null schema":             header + "artifacts: {t: {suffixes: [.json], schema: null}}\n",
		"multiple YAML docs":      header + "artifacts: {}\n---\n{}\n",
	}
	for name, definition := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			def := writeFixture(t, t.TempDir(), "def.yaml", definition)
			code, out, stderr := invoke("scan", dir, "-d", def, "--json")
			if code != 2 || out != "" || !strings.Contains(stderr, "Definition") {
				t.Fatalf("exit %d stdout=%q stderr=%q", code, out, stderr)
			}
		})
	}
}

func TestNoExternalSchemaFetch(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, "true")
	}))
	defer server.Close()
	root := t.TempDir()
	def := writeFixture(t, t.TempDir(), "def.yaml", fmt.Sprintf(`version: 1
name: offline
artifacts:
  record:
    suffixes: [.json]
    schema:
      $ref: %q
`, server.URL+"/schema"))
	exit, stdout, stderr := invoke("scan", root, "-d", def, "--json")
	if exit != 2 || stdout != "" || !strings.Contains(stderr, "external schema loading is disabled") || calls.Load() != 0 {
		t.Fatalf("unexpected result: exit=%d, calls=%d, stdout=%q, stderr=%q", exit, calls.Load(), stdout, stderr)
	}
}

func TestIOAndCLIExitCodes(t *testing.T) {
	t.Setenv("LUMIQO_ARTIFACT_DEFINITION", "")
	dir := t.TempDir()
	def := writeFixture(t, t.TempDir(), "def.yaml", exampleDefinition)
	link := filepath.Join(t.TempDir(), "dir-link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{filepath.Join(dir, "missing"), link + string(os.PathSeparator)} {
		result, _ := scanJSON(t, 2, root, def)
		if result.Valid || result.ErrorCount != 1 || len(result.Errors) != 1 || result.Errors[0].Kind != "io" {
			t.Fatalf("unexpected I/O result: %+v", result)
		}
	}
	for _, args := range [][]string{
		{"collect", dir}, {"scan", dir}, {"scan", dir, "-d", def, "--max-errors", "-1"},
		{"scan", dir, "-d", def, "--unknown"}, {"scan", dir, "-d", def, "extra"},
	} {
		if code, out, _ := invoke(args...); code != 2 || out != "" {
			t.Fatalf("bad flags %v produced exit %d and stdout %q", args, code, out)
		}
	}
}

func TestScanEnvironment(t *testing.T) {
	repo := t.TempDir()
	dir := filepath.Join(repo, "results", "42")
	def := writeFixture(t, repo, ".lumiqo/artifacts/research-v2.yaml", exampleDefinition)
	other := writeFixture(t, repo, ".lumiqo/artifacts/other.yaml", strings.Replace(exampleDefinition, "name: test artifacts", "name: other", 1))
	t.Setenv("LUMIQO_ISSUE_NUMBER", "42")
	t.Setenv("LUMIQO_REPOSITORY", "test/research")
	writeFixture(t, dir, "a.record.json", `{"name":"A"}`)
	writeFixture(t, dir, "b.blob", "")
	writeFixture(t, dir, "c.raw", "")
	missing := filepath.Join(repo, "missing")
	dirEnv, defEnv := "LUMIQO_ARTIFACT_DIR", "LUMIQO_ARTIFACT_DEFINITION"
	t.Setenv(dirEnv, "")
	t.Setenv(defEnv, "")
	t.Setenv("LUMIQO_ARTIFACT_TYPE", "")
	_, wantJSON := scanJSON(t, 0, dir, def)
	_, otherJSON := scanJSON(t, 0, dir, other)
	t.Setenv("LUMIQO_ARTIFACT_TYPE", "research-v2")

	for _, tc := range []struct {
		name, envDir, envDef string
		args                 []string
	}{
		{"environment only", dir, def, []string{"scan", "--json"}},
		{"implicit scan JSON", dir, def, []string{"--json"}},
		{"explicit paths override both", missing, missing, []string{"scan", "--definition", def, dir, "--json"}},
		{"directory supplied", missing, def, []string{"scan", dir, "--json"}},
		{"definition supplied", dir, missing, []string{"scan", "-d", def, "--json"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(dirEnv, tc.envDir)
			t.Setenv(defEnv, tc.envDef)
			if code, out, err := invoke(tc.args...); code != 0 || out != wantJSON || err != "" {
				t.Fatalf("exit %d, stdout %q, stderr %q", code, out, err)
			}
		})
	}

	t.Setenv(dirEnv, dir)
	t.Setenv(defEnv, def)
	if code, out, err := invoke("scan", "--definition", other, "--json"); code != 0 || out != otherJSON || out == wantJSON || err != "" {
		t.Fatalf("override with worker environment: exit %d, stdout %q, stderr %q", code, out, err)
	}
	for _, args := range [][]string{nil, {"scan"}} {
		if code, out, err := invoke(args...); code != 0 || !strings.Contains(out, "PASS") || err != "" {
			t.Fatalf("invocation %q: exit %d, stdout %q, stderr %q", args, code, out, err)
		}
	}
	if code, out, err := invoke("--verbose", "--max-errors", "0"); code != 0 || !strings.Contains(out, "OK") || err != "" {
		t.Fatalf("implicit scan with options: exit %d, stdout %q, stderr %q", code, out, err)
	}

	writeFixture(t, dir, "a.record.json", `{}`)
	if code, out, err := invoke("--json"); code != 1 || !json.Valid([]byte(out)) || err != "" {
		t.Fatalf("invalid artifact: exit %d, stdout %q, stderr %q", code, out, err)
	}
	for _, args := range [][]string{{"scan", ""}, {"scan", "--definition="}, {"scan", "-d", ""}} {
		if code, out, err := invoke(args...); code != 2 || out != "" || err == "" {
			t.Fatalf("explicit empty path %q: exit %d, stdout %q, stderr %q", args, code, out, err)
		}
	}

	if err := os.Unsetenv(dirEnv); err != nil {
		t.Fatal(err)
	}
	if code, out, err := invoke("scan"); code != 2 || out != "" || !strings.Contains(err, dirEnv) || strings.Contains(err, defEnv) {
		t.Fatalf("missing directory: exit %d, stdout %q, stderr %q", code, out, err)
	}
	if err := os.Unsetenv(defEnv); err != nil {
		t.Fatal(err)
	}
	if code, out, err := invoke("scan", dir); code != 2 || out != "" || !strings.Contains(err, defEnv) || strings.Contains(err, dirEnv) {
		t.Fatalf("missing definition: exit %d, stdout %q, stderr %q", code, out, err)
	}
	if code, out, err := invoke("--json"); code != 2 || out != "" || !strings.Contains(err, dirEnv) || !strings.Contains(err, defEnv) {
		t.Fatalf("both paths missing: exit %d, stdout %q, stderr %q", code, out, err)
	}
	for _, args := range [][]string{{"-h"}, {"--help"}, {"scan", "--help"}} {
		if code, out, err := invoke(args...); code != 0 || !strings.Contains(out+err, "Usage:") || !strings.Contains(out+err, defEnv) {
			t.Fatalf("help %q: exit %d, stdout %q, stderr %q", args, code, out, err)
		}
	}
}

func TestDraft2020AndYAMLNumbers(t *testing.T) {
	root := t.TempDir()
	def := writeFixture(t, t.TempDir(), "def.yaml", `version: 1
name: draft
artifacts:
  list:
    suffixes: [.yaml, .json]
    schema:
      $schema: "https://json-schema.org/draft/2020-12/schema"
      type: array
      prefixItems:
        - const: 9007199254740993
        - const: 16
      items: false
`)
	writeFixture(t, root, "good.yaml", "[+9007199254740993.0, 0x10]\n")
	scanJSON(t, 0, root, def)
	writeFixture(t, root, "too-many.json", "[9007199254740993,16,0]\n")
	r, _ := scanJSON(t, 1, root, def)
	if len(r.Files) != 2 || !r.Files[0].Valid || r.Files[1].Valid || r.Files[1].Errors[0].Kind != "schema" {
		t.Fatalf("wrong validation results: %+v", r)
	}
}

func TestUnreadableContentAndOpaqueFile(t *testing.T) {
	root := t.TempDir()
	def := writeFixture(t, t.TempDir(), "def.yaml", exampleDefinition)
	unreadable := writeFixture(t, root, "locked.record.json", `{"name":"valid"}`)
	for _, name := range []string{unreadable, writeFixture(t, root, "locked.blob", "\x00\xff")} {
		if err := os.Chmod(name, 0); err != nil {
			t.Fatal(err)
		}
	}
	if file, err := os.Open(unreadable); err == nil {
		file.Close()
		t.Skip("test process can read files with mode 000")
	}
	r, _ := scanJSON(t, 2, root, def)
	if len(r.Files) != 2 || !r.Files[0].Valid || r.Files[1].Valid ||
		r.Files[1].Errors[0].Kind != "io" || r.Files[1].Size == nil {
		t.Fatalf("wrong validation results: %+v", r)
	}
}
