package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestExpandDir(t *testing.T) {
	dir := t.TempDir()
	fragDir := filepath.Join(dir, "fragments")
	queryDir := filepath.Join(dir, "queries")
	if err := os.MkdirAll(fragDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(queryDir, 0o755); err != nil {
		t.Fatal(err)
	}
	frag := "-- params: as_of mode=point\nSELECT {{ .as_of }}\n{{- if eq .mode \"interval\" }}\n  , 'interval'\n{{- end }}\n"
	if err := os.WriteFile(filepath.Join(fragDir, "sample.sql"), []byte(frag), 0o644); err != nil {
		t.Fatal(err)
	}
	query := "SELECT *\nFROM (\n    -- fragment:begin sample as_of=sqlc.arg(at)::timestamptz mode=interval\n    stale\n    -- fragment:end sample\n) t;\n"
	qPath := filepath.Join(queryDir, "q.sql")
	if err := os.WriteFile(qPath, []byte(query), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := expandDir(fragDir, queryDir); err != nil {
		t.Fatalf("expandDir: %v", err)
	}
	got, err := os.ReadFile(qPath)
	if err != nil {
		t.Fatal(err)
	}
	want := "SELECT *\nFROM (\n    -- fragment:begin sample as_of=sqlc.arg(at)::timestamptz mode=interval\n    SELECT sqlc.arg(at)::timestamptz\n      , 'interval'\n    -- fragment:end sample\n) t;\n"
	if string(got) != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestExpandErrors(t *testing.T) {
	frags, err := func() (map[string]*fragment, error) {
		f, err := parseFragment("sample", "-- params: as_of mode=point\nSELECT {{ .as_of }}", nil)
		if err != nil {
			return nil, err
		}
		return map[string]*fragment{"sample": f}, nil
	}()
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		src  string
	}{
		{"missing required", "-- fragment:begin sample\n-- fragment:end sample\n"},
		{"unknown param", "-- fragment:begin sample as_of=now() bogus=1\n-- fragment:end sample\n"},
		{"unknown fragment", "-- fragment:begin nope as_of=now()\n-- fragment:end nope\n"},
		{"unclosed", "-- fragment:begin sample as_of=now()\nSELECT 1\n"},
		{"mismatched end", "-- fragment:begin sample as_of=now()\n-- fragment:end other\n"},
		{"orphan end", "-- fragment:end sample\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := expandFile("test.sql", tc.src, frags); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}
