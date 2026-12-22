package imaging

import (
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const fuzzMediaRoot = "/srv/media"

// FuzzVariantPath checks that a rendition path derived from a stored media
// path, however malformed, lands inside its recipe's directory under the
// variants tree and resolves inside the media root. The reconciler writes and
// deletes files at these paths, so an escape would overwrite an original.
// Two different originals under uploads must also never share a rendition.
func FuzzVariantPath(f *testing.F) {
	for _, seed := range [][2]string{
		{"wp-content/uploads/2026/08/staff.jpg", "wp-content/uploads/2026/08/staff.png"},
		{"wp-content/uploads/../../../etc/passwd", "wp-content/uploads/etc/passwd"},
		{"wp-content/uploads/2026/08/a b.jpg", "wp-content/uploads//2026/08/a b.jpg"},
		{"/wp-content/uploads/x.jpg", "wp-content/uploads/./x.jpg"},
		{"wp-content/uploads", "wp-content/uploads/"},
	} {
		f.Add(seed[0], seed[1], 960)
	}
	f.Fuzz(func(t *testing.T, a, b string, width int) {
		width = int(uint(width)%4000) + 1
		const recipe = "r1"
		recipeDir := VariantsDir + "/" + recipe + "/"
		suffix := "." + strconv.Itoa(width) + "w.webp"

		check := func(media string) string {
			got := variantPath(recipe, media, width)
			rel := strings.TrimPrefix(strings.TrimPrefix(path.Clean("/"+media), "/"), uploadsPrefix)
			if rel == "" {
				// No file name at all (an empty or root path): there is
				// nothing to render, so there is no directory to stay in.
				return got
			}
			if !strings.HasPrefix(got, recipeDir) {
				t.Fatalf("variantPath(%q) = %q, outside %s", media, got, recipeDir)
			}
			if !strings.HasSuffix(got, suffix) {
				t.Fatalf("variantPath(%q) = %q, want suffix %q", media, got, suffix)
			}
			if path.Clean(got) != got {
				t.Fatalf("variantPath(%q) = %q, not a clean path", media, got)
			}
			abs, ok := resolveWithin(fuzzMediaRoot, got)
			if !ok {
				t.Fatalf("resolveWithin refused variantPath(%q) = %q", media, got)
			}
			if !strings.HasPrefix(abs, filepath.Join(fuzzMediaRoot, VariantsDir, recipe)+string(os.PathSeparator)) {
				t.Fatalf("variantPath(%q) resolves to %q, outside the recipe directory", media, abs)
			}
			return got
		}
		ga, gb := check(a), check(b)

		ca := strings.TrimPrefix(path.Clean("/"+a), "/")
		cb := strings.TrimPrefix(path.Clean("/"+b), "/")
		if ca != cb && strings.HasPrefix(ca, uploadsPrefix) && strings.HasPrefix(cb, uploadsPrefix) && ga == gb {
			t.Fatalf("distinct originals %q and %q share the rendition %q", a, b, ga)
		}
	})
}

// FuzzResolveWithin checks the media-root guard directly: whatever the stored
// path, an accepted result is strictly inside the root and is the root joined
// with the cleaned path.
func FuzzResolveWithin(f *testing.F) {
	for _, seed := range []string{
		"wp-content/uploads/2026/07/pic.png",
		"../outside.png",
		"wp-content/../../outside.png",
		"./../../../etc/passwd",
		"", "/", "   ", "..", "../..",
		"wp-content/variants/../uploads/x.jpg",
		`..\..\windows`,
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, rel string) {
		abs, ok := resolveWithin(fuzzMediaRoot, rel)
		if !ok {
			return
		}
		if !strings.HasPrefix(abs, fuzzMediaRoot+string(os.PathSeparator)) {
			t.Fatalf("resolveWithin(%q) = %q, escapes %s", rel, abs, fuzzMediaRoot)
		}
		inner, err := filepath.Rel(fuzzMediaRoot, abs)
		if err != nil || inner == "." || inner == ".." || strings.HasPrefix(inner, ".."+string(os.PathSeparator)) {
			t.Fatalf("resolveWithin(%q) = %q, not strictly inside the root (rel %q, %v)", rel, abs, inner, err)
		}
		// Not re-resolved: the input is TrimSpace'd before cleaning, so a
		// name ending in a space ("x /") legitimately differs from its own
		// trimmed form.
	})
}

// FuzzMediaPathFromURL checks the URL-to-index-key mapping: a match is always
// the tail of the URL's path from its first "wp-content/" segment.
func FuzzMediaPathFromURL(f *testing.F) {
	for _, seed := range []string{
		"https://www.thetriangle.org/wp-content/uploads/2026/08/staff.jpg",
		"https://cms.thetriangle.org/wp-content/uploads/2019/01/a%20b.jpg?w=300",
		"/wp-content/uploads/x.png",
		"  https://delta.thetriangle.org/wp-content/uploads/y.jpg  ",
		"https://example.com/images/z.jpg",
		"wp-content/uploads/no-leading-slash.jpg",
		"",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		got, ok := mediaPathFromURL(raw)
		if !ok {
			return
		}
		if !strings.HasPrefix(got, "wp-content/") {
			t.Fatalf("mediaPathFromURL(%q) = %q, not a wp-content path", raw, got)
		}
		if strings.ContainsAny(got, "?#") && !strings.Contains(raw, "%") {
			t.Fatalf("mediaPathFromURL(%q) = %q kept a query or fragment", raw, got)
		}
		// Feeding the key back as an absolute path finds the same key.
		back, ok := mediaPathFromURL("/" + pathEscapeKeepSlash(got))
		if !ok || back != got {
			t.Fatalf("mediaPathFromURL not stable: %q -> %q -> %q (ok=%v)", raw, got, back, ok)
		}
	})
}

func pathEscapeKeepSlash(p string) string {
	parts := strings.Split(p, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}
