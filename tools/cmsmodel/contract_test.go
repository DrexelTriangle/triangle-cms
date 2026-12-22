package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestContract(t *testing.T) {
	root, err := filepath.Abs("testdata/repo")
	if err != nil {
		t.Fatal(err)
	}
	m, err := Analyze(root)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := strings.CutPrefix(string(RenderContract(m)), contractHeader)
	if !ok {
		t.Fatal("the contract does not start with its header")
	}
	const want = `## Routes

GET /read | public | - | - | -
POST /in-tx | admin | articles, authors | - | cdn-purge
POST /mixed | public | articles | authors | -
POST /no-tx | public | - | articles, authors | -
POST /ddl | public | - | articles (DDL) | -

## Middleware (what a route behind it may also do)

middleware.RequireAdmin | - | - | sessions | -

## Background jobs

database.Sweep | - | - | sessions | -

## Functions only tests use, or nothing does

database.Unused
`
	if got != want {
		t.Errorf("contract:\n%s\nwant:\n%s", got, want)
	}
}

func TestChangedLines(t *testing.T) {
	got := changedLines("a\nb\nc\n", "a\nB\nc\n")
	if want := "- b\n+ B\n"; got != want {
		t.Errorf("changedLines = %q, want %q", got, want)
	}
	if got := changedLines("a\nb\n", "b\na\n"); !strings.Contains(got, "different order") {
		t.Errorf("reordered lines reported as %q", got)
	}
}
