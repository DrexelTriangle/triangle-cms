// Command cmsmodel builds a static behavioural inventory of the triangle-cms
// Go server (server/): every HTTP route with its middleware, auth and handler,
// and, transitively, the database operations and side effects each route,
// middleware, startup task and background job can reach.
//
// It lives in its own module so it never touches the server's go.mod or the
// production build. Run it from the repo root:
//
//	go -C tools/cmsmodel run . -repo ../..
//
// and it rewrites docs/model/inventory.json and docs/model/inventory.md.
// The output is deterministic: no timestamps, no absolute paths, sorted keys.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
)

func main() {
	repo := flag.String("repo", "../..", "path to the triangle-cms repo root")
	out := flag.String("out", "docs/model", "output directory, relative to -repo")
	check := flag.Bool("check", false, "do not write; exit 1 if the committed files differ from a fresh run")
	flag.Parse()

	root, err := filepath.Abs(*repo)
	if err != nil {
		fatal(err)
	}
	m, err := Analyze(root)
	if err != nil {
		fatal(err)
	}
	files := map[string][]byte{
		"inventory.json": RenderJSON(m),
		"inventory.md":   RenderMarkdown(m),
	}
	dir := filepath.Join(root, *out)
	stale := false
	for name, data := range files {
		path := filepath.Join(dir, name)
		if *check {
			old, err := os.ReadFile(path)
			if err != nil || string(old) != string(data) {
				fmt.Fprintf(os.Stderr, "cmsmodel: %s is stale; regenerate it\n", filepath.Join(*out, name))
				stale = true
			}
			continue
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			fatal(err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			fatal(err)
		}
	}
	if stale {
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "cmsmodel: %d routes, %d middleware, %d background roots, %d startup tasks, %d query sites\n",
		len(m.Routes), len(m.Middleware), len(m.Background), len(m.Startup), len(m.Queries))
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "cmsmodel:", err)
	os.Exit(1)
}
