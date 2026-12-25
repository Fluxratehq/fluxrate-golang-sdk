package billing

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// The pushed tag is the release: the Go module proxy can cache it for good before any
// workflow runs. So the version and the changelog are compared here, in the pull request.
func TestVersionMatchesNewestChangelogEntry(t *testing.T) {
	changelog, err := os.ReadFile("../CHANGELOG.md")
	if err != nil {
		t.Fatal(err)
	}
	newest := ""
	for _, line := range strings.Split(string(changelog), "\n") {
		if strings.HasPrefix(line, "## ") {
			newest = strings.TrimSpace(line)
			break
		}
	}
	want := regexp.MustCompile(`^## \[` + regexp.QuoteMeta(Version) + `\] - (Unreleased|\d{4}-\d{2}-\d{2})$`)
	if !want.MatchString(newest) {
		t.Errorf("the newest CHANGELOG.md entry is %q; want \"## [%s] - \" and a date or Unreleased, to match billing.Version", newest, Version)
	}
}
