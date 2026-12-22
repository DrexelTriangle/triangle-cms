package handlers

import (
	"slices"
	"testing"
)

// Scalene caches articles for 30 days and author pages for a week, so a footer
// or site-title change must evict them all; each travels as a prefix.
func TestPurgeSiteChrome_EvictsEveryArticleAndAuthorPage(t *testing.T) {
	rec, waitFlush := installTestPurger(t)

	purgeSiteChrome(nil)
	waitFlush()

	want := []string{
		"https://www.thetriangle.org/",
		"https://www.thetriangle.org/article/",
		"https://www.thetriangle.org/author/",
	}
	if got := rec.got(); !slices.Equal(got, want) {
		t.Fatalf("purged %v, want %v", got, want)
	}
}
