// Command cmsmodel works out, from the source alone, what each HTTP route and
// background job of the triangle-cms Go server may do: who may call it, which
// tables it writes and whether in a transaction, and what it sets off outside
// the database (cache purges, mail, sidecars, the activity log).
//
// It lives in its own module so it never touches the server's go.mod or the
// production build. Run it from the repo root:
//
//	go -C tools/cmsmodel run . -repo ../..          # rewrite docs/model/contract.txt
//	go -C tools/cmsmodel run . -repo ../.. -check   # exit 1 and print the lines that differ
//	go -C tools/cmsmodel run . -repo ../.. -json    # print everything, with SQL and line numbers
//
// The output is deterministic: no timestamps, no absolute paths, sorted keys.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	repo := flag.String("repo", "../..", "path to the triangle-cms repo root")
	out := flag.String("out", "docs/model/contract.txt", "contract file, relative to -repo")
	check := flag.Bool("check", false, "do not write; exit 1 if the committed contract differs from the code")
	asJSON := flag.Bool("json", false, "print the full analysis to stdout and write nothing")
	flag.Parse()

	root, err := filepath.Abs(*repo)
	if err != nil {
		fatal(err)
	}
	m, err := Analyze(root)
	if err != nil {
		fatal(err)
	}
	if *asJSON {
		if _, err := os.Stdout.Write(RenderJSON(m)); err != nil {
			fatal(err)
		}
		return
	}
	path, data := filepath.Join(root, *out), RenderContract(m)
	if *check {
		old, err := os.ReadFile(path)
		if err != nil {
			fatal(err)
		}
		if !bytes.Equal(old, data) {
			fmt.Printf("%s does not match the server code.\n"+
				"If the change below is intended, run `go -C tools/cmsmodel run . -repo ../..` and commit the file.\n\n%s",
				*out, changedLines(string(old), string(data)))
			os.Exit(1)
		}
	} else if err := os.WriteFile(path, data, 0o644); err != nil {
		fatal(err)
	}
	fmt.Fprintf(os.Stderr, "cmsmodel: %d routes, %d background jobs, %d query sites\n",
		len(m.Routes), len(m.Background), len(m.Queries))
}

// changedLines lists the lines only one side has. Each line starts with its
// route, so that says enough without a real diff.
func changedLines(old, now string) string {
	var b strings.Builder
	only := func(mark, a, other string) {
		have := map[string]bool{}
		for _, l := range strings.Split(other, "\n") {
			have[l] = true
		}
		for _, l := range strings.Split(a, "\n") {
			if !have[l] {
				fmt.Fprintf(&b, "%s %s\n", mark, l)
			}
		}
	}
	only("-", old, now)
	only("+", now, old)
	if b.Len() == 0 {
		return "(same lines, in a different order)\n"
	}
	return b.String()
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "cmsmodel:", err)
	os.Exit(1)
}
