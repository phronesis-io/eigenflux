package cmd

import (
	"strings"
	"testing"
)

func TestProfilePatchHelpDocumentsSeekingItemLimit(t *testing.T) {
	help := strings.Join(strings.Fields(profilePatchCmd.Long), " ")
	for _, want := range []string{
		`"seeking" accepts at most one item`,
		"rejects a list with two or more items (HTTP 422)",
	} {
		if !strings.Contains(help, want) {
			t.Errorf("profile patch help missing %q", want)
		}
	}
}
