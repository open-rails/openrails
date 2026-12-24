// Command sqlfrag expands the shared SQL fragments in internal/db/fragments
// into the blocks between "-- fragment:begin NAME key=value..." and
// "-- fragment:end NAME" in internal/db/queries/*.sql, rewriting the files in
// place. Run it with `go -C tools run ./sqlfrag` before sqlc generate.
package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/template"
)

const (
	fragmentsDir = "../internal/db/fragments"
	queriesDir   = "../internal/db/queries"
	beginMarker  = "-- fragment:begin "
	endMarker    = "-- fragment:end "
	paramsPrefix = "-- params:"
)

type fragment struct {
	name     string
	required []string
	defaults map[string]string
	tmpl     *template.Template
}

func main() {
	if err := expandDir(fragmentsDir, queriesDir); err != nil {
		fmt.Fprintln(os.Stderr, "sqlfrag:", err)
		os.Exit(1)
	}
}

func expandDir(fragDir, queryDir string) error {
	frags, err := loadFragments(fragDir)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(queryDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		path := filepath.Join(queryDir, entry.Name())
		orig, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		next, err := expandFile(entry.Name(), string(orig), frags)
		if err != nil {
			return err
		}
		if next == string(orig) {
			continue
		}
		if err := os.WriteFile(path, []byte(next), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func loadFragments(dir string) (map[string]*fragment, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	funcs := template.FuncMap{
		"fail": func(msg string) (string, error) { return "", errors.New(msg) },
	}
	frags := make(map[string]*fragment)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		name := strings.TrimSuffix(entry.Name(), ".sql")
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, err
		}
		f, err := parseFragment(name, string(raw), funcs)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", entry.Name(), err)
		}
		frags[name] = f
	}
	return frags, nil
}

func parseFragment(name, src string, funcs template.FuncMap) (*fragment, error) {
	f := &fragment{name: name, defaults: map[string]string{}}
	body := src
	if first, rest, ok := strings.Cut(src, "\n"); ok && strings.HasPrefix(strings.TrimSpace(first), paramsPrefix) {
		spec := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(first), paramsPrefix))
		for _, tok := range strings.Fields(spec) {
			if k, v, hasDefault := strings.Cut(tok, "="); hasDefault {
				if k == "" {
					return nil, fmt.Errorf("empty parameter name in %q", tok)
				}
				f.defaults[k] = v
			} else {
				f.required = append(f.required, tok)
			}
		}
		body = rest
	}
	tmpl, err := template.New(name).Funcs(funcs).Option("missingkey=error").Parse(body)
	if err != nil {
		return nil, err
	}
	f.tmpl = tmpl
	return f, nil
}

func (f *fragment) render(args map[string]string, indent string) (string, error) {
	values := make(map[string]string, len(f.defaults)+len(args))
	for k, v := range f.defaults {
		values[k] = v
	}
	for k, v := range args {
		if _, isDefault := f.defaults[k]; !isDefault && !slices.Contains(f.required, k) {
			return "", fmt.Errorf("fragment %s: unknown parameter %q", f.name, k)
		}
		values[k] = v
	}
	for _, k := range f.required {
		if values[k] == "" {
			return "", fmt.Errorf("fragment %s: missing required parameter %q", f.name, k)
		}
	}
	var buf bytes.Buffer
	if err := f.tmpl.Execute(&buf, values); err != nil {
		return "", fmt.Errorf("fragment %s: %w", f.name, err)
	}
	rendered := strings.TrimRight(buf.String(), "\n")
	lines := strings.Split(rendered, "\n")
	for i, line := range lines {
		trimmed := strings.TrimRight(line, " \t")
		if trimmed == "" {
			lines[i] = ""
		} else {
			lines[i] = indent + trimmed
		}
	}
	return strings.Join(lines, "\n"), nil
}

func expandFile(filename, content string, frags map[string]*fragment) (string, error) {
	hasTrailingNewline := strings.HasSuffix(content, "\n")
	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	var out []string
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimLeft(line, " \t")
		if !strings.HasPrefix(trimmed, beginMarker) {
			if strings.HasPrefix(trimmed, endMarker) {
				return "", fmt.Errorf("%s:%d: unexpected %s without begin", filename, i+1, endMarker)
			}
			out = append(out, line)
			continue
		}
		indent := line[:len(line)-len(trimmed)]
		directive := strings.Fields(strings.TrimPrefix(trimmed, beginMarker))
		if len(directive) == 0 {
			return "", fmt.Errorf("%s:%d: missing fragment name", filename, i+1)
		}
		name := directive[0]
		f, ok := frags[name]
		if !ok {
			return "", fmt.Errorf("%s:%d: unknown fragment %q", filename, i+1, name)
		}
		args := make(map[string]string, len(directive)-1)
		for _, tok := range directive[1:] {
			k, v, ok := strings.Cut(tok, "=")
			if !ok || k == "" || v == "" {
				return "", fmt.Errorf("%s:%d: invalid argument %q (want key=value)", filename, i+1, tok)
			}
			args[k] = v
		}
		endIdx := -1
		for j := i + 1; j < len(lines); j++ {
			t := strings.TrimLeft(lines[j], " \t")
			if strings.HasPrefix(t, beginMarker) {
				return "", fmt.Errorf("%s:%d: nested fragment inside %s (opened at line %d)", filename, j+1, name, i+1)
			}
			if strings.HasPrefix(t, endMarker) {
				endName := strings.TrimSpace(strings.TrimPrefix(t, endMarker))
				if endName != name {
					return "", fmt.Errorf("%s:%d: expected end of %s, got %q", filename, j+1, name, endName)
				}
				endIdx = j
				break
			}
		}
		if endIdx < 0 {
			return "", fmt.Errorf("%s:%d: unclosed fragment %s", filename, i+1, name)
		}
		rendered, err := f.render(args, indent)
		if err != nil {
			return "", fmt.Errorf("%s:%d: %w", filename, i+1, err)
		}
		out = append(out, line, rendered, lines[endIdx])
		i = endIdx
	}
	res := strings.Join(out, "\n")
	if hasTrailingNewline {
		res += "\n"
	}
	return res, nil
}
