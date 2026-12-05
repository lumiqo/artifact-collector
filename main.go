package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	const (
		dirEnv = "LUMIQO_ARTIFACT_DIR"
		defEnv = "LUMIQO_ARTIFACT_DEFINITION"
		usage  = "Usage: artifact-collector scan [<directory>] [--definition <file>] [--json] [--verbose] [--max-errors N]\n" +
			"       artifact-collector [--json] [--verbose] [--max-errors N]\n" +
			"Omitted directory and definition paths use " + dirEnv + " and " + defEnv + ", respectively."
	)
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Fprintln(stdout, usage)
		return 0
	}
	if len(args) > 0 {
		if args[0] == "scan" {
			args = args[1:]
		} else if !strings.HasPrefix(args[0], "-") {
			fmt.Fprintln(stderr, usage)
			return 2
		}
	}

	flags := flag.NewFlagSet("scan", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprintln(stderr, usage); flags.PrintDefaults() }
	var definitionPath, directory string
	var hasDirectory bool
	flags.StringVar(&definitionPath, "definition", "", "Artifact Set definition")
	flags.StringVar(&definitionPath, "d", "", "Alias for --definition")
	asJSON := flags.Bool("json", false, "Print a JSON manifest")
	verbose := flags.Bool("verbose", false, "Show details for valid files")
	limit := flags.Int("max-errors", 20, "Maximum detailed errors across the scan")
	// flag stops at the first positional argument. Parse again after each
	// positional so options can appear on either side of the directory.
	for len(args) > 0 {
		endOptions := false
		if args[0] == "--" {
			args = args[1:]
			endOptions = true
		} else if strings.HasPrefix(args[0], "-") && args[0] != "-" {
			// Preserve the end-of-options marker for this loop instead of
			// letting flag silently consume it after a run of options.
			token := args[0]
			name := strings.TrimLeft(token, "-")
			name, _, inline := strings.Cut(name, "=")
			width := 1
			if !inline && (name == "definition" || name == "d" || name == "max-errors") && len(args) > 1 {
				width = 2
			}
			if err := flags.Parse(args[:width]); err != nil {
				if err == flag.ErrHelp {
					return 0
				}
				return 2
			}
			args = args[width:]
			continue
		}
		if hasDirectory || len(args) == 0 || (endOptions && len(args) != 1) {
			fmt.Fprintln(stderr, usage)
			return 2
		}
		directory, hasDirectory = args[0], true
		args = args[1:]
	}
	if *limit < 0 {
		fmt.Fprintln(stderr, "--max-errors must be non-negative")
		return 2
	}
	if !hasDirectory {
		directory = os.Getenv(dirEnv)
	}
	var hasDefinition bool
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "definition" || f.Name == "d" {
			hasDefinition = true
		}
	})
	if !hasDefinition {
		definitionPath = os.Getenv(defEnv)
	}
	if directory == "" {
		fmt.Fprintf(stderr, "Missing scan directory. Pass a non-empty directory argument or set %s.\n", dirEnv)
	}
	if definitionPath == "" {
		fmt.Fprintf(stderr, "Missing Artifact Set definition. Pass a non-empty --definition (or -d) or set %s.\n", defEnv)
	}
	if directory == "" || definitionPath == "" {
		return 2
	}
	def, err := loadDefinition(definitionPath)
	if err != nil {
		fmt.Fprintf(stderr, "Definition %q: %v\n", definitionPath, err)
		return 2
	}
	result := scan(directory, def, *limit)
	if *asJSON {
		err = json.NewEncoder(stdout).Encode(result)
		if result.ioFailed {
			fmt.Fprintln(stderr, "Scan encountered a filesystem error")
		}
	} else {
		output := bufio.NewWriter(stdout)
		printReport(output, result, *verbose)
		err = output.Flush()
	}
	if err != nil {
		fmt.Fprintf(stderr, "Writing result: %v\n", err)
		return 2
	}
	if result.ioFailed {
		return 2
	}
	if !result.Valid {
		return 1
	}
	return 0
}

func printReport(out io.Writer, result report, verbose bool) {
	lines := make(map[string]LineCounts)
	for _, f := range result.Files {
		if f.LineCounts != nil {
			counts := lines[f.Type]
			counts.Parsed += f.Parsed
			counts.Validated += f.Validated
			counts.Failed += f.Failed
			lines[f.Type] = counts
		}
	}
	for _, t := range result.Types {
		fmt.Fprintf(out, "%q: %d files (%d valid, %d invalid)", t.Type, t.Count, t.ValidFiles, t.InvalidFiles)
		if counts, ok := lines[t.Type]; ok {
			fmt.Fprintf(out, ", %d parsed, %d validated, %d failed lines", counts.Parsed, counts.Validated, counts.Failed)
		}
		fmt.Fprintln(out)
	}
	for _, f := range result.Files {
		if f.Valid && !verbose {
			continue
		}
		status := "OK"
		if !f.Valid {
			status = "FAIL"
		}
		fmt.Fprintf(out, "%s %q (%s)", status, f.Path, f.Type)
		if f.LineCounts != nil {
			fmt.Fprintf(out, ", %d parsed, %d validated, %d failed lines", f.Parsed, f.Validated, f.Failed)
		}
		fmt.Fprintln(out)
		for _, diagnostic := range f.Errors {
			if diagnostic.Line > 0 {
				fmt.Fprintf(out, "  Line %d: %s\n", diagnostic.Line, diagnostic.Message)
			} else {
				fmt.Fprintf(out, "  %s\n", diagnostic.Message)
			}
		}
	}
	for _, diagnostic := range result.Errors {
		if diagnostic.Path != "" {
			fmt.Fprintf(out, "%q: ", diagnostic.Path)
		}
		fmt.Fprintln(out, diagnostic.Message)
	}
	status := "PASS"
	if !result.Valid {
		status = "FAIL"
	}
	fmt.Fprintf(out, "%s: %d matched, %d ignored, %d errors", status, len(result.Files), result.Ignored, result.ErrorCount)
	if result.OmittedErrors > 0 {
		fmt.Fprintf(out, " (%d details omitted)", result.OmittedErrors)
	}
	fmt.Fprintln(out)
}
